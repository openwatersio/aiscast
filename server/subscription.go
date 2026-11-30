package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type subscriptionCustomer struct {
	ID      string `json:"customer"`
	Name    string `json:"customer_name,omitempty"`
	Segment string `json:"segment"`
	Plan    string `json:"plan"`
}

type subscriptionFilters struct {
	boxes     []bbox
	mmsis     map[uint32]bool
	imos      []uint32
	worldwide bool
}

type subscriptionEvent struct {
	subscriptionCustomer
	T            time.Time `json:"t"`
	UnixMS       int64     `json:"unix_ms"`
	ConnectionID string    `json:"connection_id"`
	Sub          string    `json:"sub"`
	Role         string    `json:"role"`
	Protocol     string    `json:"protocol"`
	Action       string    `json:"action"`
	DurationMS   int64     `json:"duration_ms"`
	sessionStart bool
	heartbeat    bool
	id           string
	filters      subscriptionFilters
}

type subscriptionTelemetry struct {
	queue        chan subscriptionEvent
	drained      chan struct{}
	finishing    chan struct{}
	customers    map[string]subscriptionCustomer
	dropped      atomic.Int64
	pendingFinal atomic.Int64
	failedFinal  atomic.Int64
	cancelWrite  context.CancelFunc
	mu           sync.Mutex
	stopped      bool
	closing      bool
	sessions     map[*subscriptionSession]struct{}
	final        []subscriptionEvent
	shutdown     sync.Once
}

var subscriptionCustomerID = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)
var subscriptionRequestID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

func loadSubscriptionCustomers(path string) (map[string]subscriptionCustomer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("cannot read customer mapping")
	}
	var rows []struct {
		subscriptionCustomer
		Subjects []string `json:"subjects"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&rows) != nil || !json.Valid(data) || rows == nil {
		return nil, errors.New("invalid customer mapping JSON")
	}
	customers := make(map[string]subscriptionCustomer)
	ids := make(map[string]bool)
	for i, row := range rows {
		c := row.subscriptionCustomer
		switch c.Segment {
		case "paid":
			switch c.Plan {
			case "fleet", "region", "world", "negotiated":
			default:
				return nil, fmt.Errorf("customer mapping row %d needs a paid plan", i+1)
			}
		case "trial", "free", "contributor", "internal":
			if c.Plan != "none" {
				return nil, fmt.Errorf("customer mapping row %d needs plan none", i+1)
			}
		default:
			return nil, fmt.Errorf("customer mapping row %d has an invalid segment", i+1)
		}
		if !subscriptionCustomerID.MatchString(c.ID) || tokenPattern.MatchString(c.ID) || ids[c.ID] ||
			len(c.Name) > 160 || strings.TrimSpace(c.Name) == "" || tokenPattern.MatchString(c.Name) ||
			strings.Contains(c.Name, "://") || len(row.Subjects) == 0 {
			return nil, fmt.Errorf("customer mapping row %d has invalid customer details", i+1)
		}
		ids[c.ID] = true
		for _, sub := range row.Subjects {
			if !reportableSubscriptionSubject(sub) || customers[sub].ID != "" {
				return nil, fmt.Errorf("customer mapping row %d has an invalid or duplicate subject", i+1)
			}
			customers[sub] = c
		}
	}
	return customers, nil
}

func startSubscriptionTelemetry(path string) *subscriptionTelemetry {
	if path == "" {
		return nil
	}
	customers, err := loadSubscriptionCustomers(path)
	if err != nil {
		log.Printf("subscription telemetry disabled: %v", err)
		return nil
	}
	s := &subscriptionTelemetry{
		queue:     make(chan subscriptionEvent, 256),
		drained:   make(chan struct{}),
		finishing: make(chan struct{}),
		customers: customers,
		sessions:  make(map[*subscriptionSession]struct{}),
	}
	loki := &subscriptionLoki{
		client: &http.Client{
			Timeout:       time.Second,
			Transport:     &http.Transport{IdleConnTimeout: 90 * time.Second},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		url: "http://127.0.0.1:3100/loki/api/v1/push",
	}
	live, cancel := context.WithCancel(context.Background())
	s.cancelWrite = cancel
	go s.writeEvents(live, loki.write)
	return s
}

func (s *subscriptionTelemetry) writeEvents(live context.Context, write func(context.Context, ...subscriptionEvent) error) {
	defer close(s.drained)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	heartbeat := func(t time.Time) {
		_ = write(live, subscriptionEvent{T: t.UTC().Truncate(time.Minute), heartbeat: true})
	}
	persist := func(ctx context.Context, events ...subscriptionEvent) bool {
		if write(ctx, events...) != nil {
			s.dropped.Add(int64(len(events)))
			return false
		}
		return true
	}
	finish := func(retry ...subscriptionEvent) {
		// Prioritize disconnects so a request backlog cannot consume their shutdown budget.
		ctx := context.Background()
		for batch := range slices.Chunk(s.final, subscriptionRowsPerPush) {
			if !persist(ctx, batch...) {
				s.failedFinal.Add(int64(len(batch)))
			}
			s.pendingFinal.Add(-int64(len(batch)))
		}
		if len(retry) != 0 {
			persist(ctx, retry...)
		}
		for e := range s.queue {
			persist(ctx, e)
		}
	}
	select {
	case <-s.finishing:
		finish()
		return
	default:
		heartbeat(time.Now())
	}
	for {
		select {
		case <-s.finishing:
			finish()
			return
		default:
		}
		select {
		case <-s.finishing:
			finish()
			return
		case now := <-ticker.C:
			heartbeat(now)
		case e, ok := <-s.queue:
			if !ok {
				finish()
				return
			}
			e.id = rand.Text()
			if write(live, e) != nil {
				if live.Err() != nil {
					finish(e)
					return
				}
				s.dropped.Add(1)
			}
		}
	}
}

func (s *subscriptionTelemetry) stop(timeout time.Duration) bool {
	if s == nil {
		return true
	}
	s.shutdown.Do(func() {
		s.mu.Lock()
		s.closing = true
		sessions := slices.Collect(maps.Keys(s.sessions))
		s.mu.Unlock()
		for _, session := range sessions {
			session.close()
		}
		s.mu.Lock()
		s.stopped = true
		s.pendingFinal.Store(int64(len(s.final)))
		close(s.finishing)
		close(s.queue)
		if s.cancelWrite != nil {
			s.cancelWrite()
		}
		s.mu.Unlock()
	})
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-s.drained:
		return true
	case <-timer.C:
		return false
	}
}

func (s *subscriptionTelemetry) customer(c *Claims) subscriptionCustomer {
	if entry, ok := s.customers[c.Sub]; ok {
		return entry
	}
	entry := subscriptionCustomer{ID: "subject/" + c.Sub, Segment: "unclassified", Plan: "none"}
	switch {
	case c.Role == "personal" && c.Kid != "" && c.Kid == personalKid():
		entry.Segment = "free"
		if c.Feeder {
			entry.Segment = "contributor"
		}
	case c.Role == "admin" || c.Role == "peer":
		entry.Segment = "internal"
	}
	return entry
}

func (s *subscriptionTelemetry) offer(id, protocol, action string, cl *Claims, filters subscriptionFilters, start, now time.Time, sessionStart bool) {
	role := cl.Role
	switch role {
	case "admin", "partner", "peer", "personal", "feeder":
	default:
		role = "other"
	}
	e := subscriptionEvent{
		subscriptionCustomer: s.customer(cl),
		T:                    now.UTC(), UnixMS: now.UnixMilli(), ConnectionID: id, Sub: cl.Sub, Role: role,
		Protocol: protocol, Action: action, filters: filters, sessionStart: sessionStart,
	}
	if !start.IsZero() {
		e.DurationMS = now.Sub(start).Milliseconds()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	if s.closing && action == "disconnect" {
		// Planned shutdown closes many streams at once, after their earlier events are queued.
		s.final = append(s.final, e)
		return
	}
	// Preserve queue space for stream lifecycle events during bursts of map tiles and other REST requests.
	if protocol == "rest" && len(s.queue) >= cap(s.queue)-cap(s.queue)/4 {
		s.dropped.Add(1)
		return
	}
	select {
	case s.queue <- e:
	default:
		s.dropped.Add(1)
	}
}

func subscriptionID(r *http.Request) string {
	if id := r.Header.Get("X-Request-Id"); viaProxy(r) && subscriptionRequestID.MatchString(id) {
		return id
	}
	return rand.Text()
}

func reportableSubscriptionSubject(sub string) bool {
	return validSub(sub) && !strings.Contains(sub, "://") && !tokenPattern.MatchString(sub)
}

func authenticatedSubscription(cl *Claims) bool {
	return cl != nil && cl.Role != "anonymous" && !(allowAnon && cl.Sub == "anon" && cl.Role == "admin") &&
		reportableSubscriptionSubject(cl.Sub)
}

func (p *Pipeline) noteRESTSubscription(r *http.Request, cl *Claims, filters subscriptionFilters) {
	if p.subscriptions == nil || !authenticatedSubscription(cl) {
		return
	}
	note, _ := r.Context().Value(accessNoteKey{}).(*accessNote)
	if note != nil {
		note.id = subscriptionID(r)
		p.subscriptions.offer(note.id, "rest", "subscribe", cl, filters, note.start, time.Now(), false)
	}
}

func (p *Pipeline) noteSearchSubscription(r *http.Request, cl *Claims, filters subscriptionFilters, text string, imo uint32) {
	if p.subscriptions == nil || !authenticatedSubscription(cl) {
		return
	}
	filters.worldwide = false
	if imo != 0 {
		filters.imos = slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(filters.imos), imo))))
	} else if mmsi, err := strconv.ParseUint(text, 10, 32); len(text) == 9 && err == nil {
		if filters.mmsis == nil {
			filters.mmsis = map[uint32]bool{}
		}
		filters.mmsis[uint32(mmsi)] = true
	}
	p.noteRESTSubscription(r, cl, filters)
}

func (p *Pipeline) noteVesselSubscription(r *http.Request, cl *Claims) {
	if p.subscriptions == nil {
		return
	}
	mmsi, imo, msg := parseVesselPath(r.PathValue("mmsi"))
	if msg != "" {
		return
	}
	if imo != 0 {
		p.noteRESTSubscription(r, cl, subscriptionFilters{imos: []uint32{imo}})
	} else {
		p.noteRESTSubscription(r, cl, subscriptionFilters{mmsis: map[uint32]bool{mmsi: true}})
	}
}

type subscriptionSession struct {
	s        *subscriptionTelemetry
	id       string
	protocol string
	mu       sync.Mutex
	closed   bool
	active   bool
	owner    *Claims
	start    time.Time
}

func (p *Pipeline) newSubscriptionSession(r *http.Request, protocol string) *subscriptionSession {
	note, _ := r.Context().Value(accessNoteKey{}).(*accessNote)
	if p.subscriptions == nil || note == nil {
		return nil
	}
	note.id = subscriptionID(r)
	return &subscriptionSession{s: p.subscriptions, id: note.id, protocol: protocol}
}

func (s *subscriptionSession) subscribe(cl *Claims, filters subscriptionFilters) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	now := time.Now()
	if s.owner != nil && s.owner.Sub != cl.Sub {
		s.disconnect(now)
	}
	if !authenticatedSubscription(cl) {
		return
	}
	starting := s.owner == nil
	action := "subscribe"
	if starting {
		s.s.mu.Lock()
		if s.s.closing {
			s.s.mu.Unlock()
			return
		}
		if s.s.sessions == nil {
			s.s.sessions = make(map[*subscriptionSession]struct{})
		}
		s.s.sessions[s] = struct{}{}
		s.s.mu.Unlock()
		s.owner, s.start = cl, now
	} else if s.active {
		action = "replace"
	}
	s.active = true
	s.s.offer(s.id, s.protocol, action, cl, filters, time.Time{}, now, starting)
}

func (s *subscriptionSession) unsubscribe() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active {
		s.s.offer(s.id, s.protocol, "unsubscribe", s.owner, subscriptionFilters{}, time.Time{}, time.Now(), false)
		s.active = false
	}
}

func (s *subscriptionSession) disconnect(now time.Time) {
	if s.owner != nil {
		s.s.offer(s.id, s.protocol, "disconnect", s.owner, subscriptionFilters{}, s.start, now, false)
		s.owner, s.active = nil, false
	}
}

func (s *subscriptionSession) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.disconnect(time.Now())
	s.s.mu.Lock()
	delete(s.s.sessions, s)
	s.s.mu.Unlock()
}

type subscriptionRow struct {
	subscriptionEvent
	Event        string `json:"event"`
	EventID      string `json:"event_id"`
	Kind         string `json:"kind"`
	Target       string `json:"target,omitempty"`
	SessionStart bool   `json:"session_start"`
}

func (e subscriptionEvent) writeRows(send func(subscriptionRow) error) error {
	// Loki cannot group individual members of an array, so each unique box, vessel, or cluster has a row.
	if e.heartbeat {
		return send(subscriptionRow{subscriptionEvent: e, Event: "subscription", Kind: "heartbeat"})
	}
	eventID := e.id
	if eventID == "" {
		eventID = rand.Text()
	}
	row := subscriptionRow{
		subscriptionEvent: e, Event: "subscription", EventID: eventID, Kind: "activity", SessionStart: e.sessionStart,
	}
	if err := send(row); err != nil {
		return err
	}
	write := func(kind, target string) error {
		row.Kind, row.Target = kind, target
		return send(row)
	}
	for _, mmsi := range slices.Sorted(maps.Keys(e.filters.mmsis)) {
		if err := write("mmsi", fmt.Sprintf("%09d", mmsi)); err != nil {
			return err
		}
	}
	for _, imo := range e.filters.imos {
		if err := write("imo", fmt.Sprintf("%07d", imo)); err != nil {
			return err
		}
	}
	if e.filters.worldwide {
		return write("cluster", "worldwide")
	}
	boxes, clusters := map[bbox]bool{}, map[string]bool{}
	for _, box := range e.filters.boxes {
		valid := true
		for i, v := range box {
			valid = valid && !math.IsNaN(v) && !math.IsInf(v, 0) && math.Abs(v) <= 180
			box[i] = math.Round(v*10)/10 + 0 // merge negative zero into the same reported box
		}
		if !valid || boxes[box] {
			continue
		}
		boxes[box] = true
		if err := write("bbox", fmt.Sprintf("%.1f,%.1f,%.1f,%.1f", box[0], box[1], box[2], box[3])); err != nil {
			return err
		}
		cluster := "wide area"
		if box[2]-box[0] <= 30 && box[3]-box[1] <= 30 {
			cluster = fmt.Sprintf("%.0f,%.0f", min(85, 5*math.Floor((box[0]+box[2])/10)), min(175, 5*math.Floor((box[1]+box[3])/10)))
		}
		if !clusters[cluster] {
			if err := write("cluster", cluster); err != nil {
				return err
			}
			clusters[cluster] = true
		}
	}
	return nil
}
