package main

import (
	"cmp"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"sync"
	"time"
)

// Usage/growth summary for dashboards and status pages; everything here is already tracked for /metrics
// and /v1/stations, just rolled up. Public, CORS open.

const stationActive = 5 * time.Minute // a station heard within this is "active"

type rateSample struct {
	mu     sync.Mutex
	at     time.Time
	events int64
	perSec float64
}

// sampleRate is called on the logStats tick; perSec is the event rate over the interval since the last call.
func (p *Pipeline) sampleRate(now time.Time) {
	p.rate.mu.Lock()
	defer p.rate.mu.Unlock()
	n := p.stats.events.Load()
	if dt := now.Sub(p.rate.at).Seconds(); !p.rate.at.IsZero() && dt > 0 {
		p.rate.perSec = float64(n-p.rate.events) / dt
	}
	p.rate.at, p.rate.events = now, n
}

// ringState is the persisted part of an hourRing: per-hour counts over the last 7 days.
type ringState struct {
	At int64         // unix hour of B[At%len(B)]
	B  [7 * 24]int64 // per-hour counts
}

// minuteRingState is the persisted part of a minuteRing: per-minute counts over the last 10 minutes.
type minuteRingState struct {
	At int64
	B  [12]int64 // two extra clock minutes keep a threshold crossing visible through the next one-minute scrape
}

type minuteRing struct {
	mu sync.Mutex
	minuteRingState
}

func (r *minuteRing) add(now time.Time) {
	m := now.Unix() / 60
	r.mu.Lock()
	defer r.mu.Unlock()
	n := int64(len(r.B))
	if m > r.At {
		for i := r.At + 1; i <= m && i-r.At <= n; i++ {
			r.B[i%n] = 0
		}
		r.At = m
	}
	if r.At-m < n {
		r.B[m%n]++
	}
}

func (r *minuteRing) sum(now time.Time, minutes int) (total int64) {
	m := now.Unix() / 60
	n := int64(len(r.B))
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := 0; i < minutes && int64(i) < n; i++ {
		if mm := m - int64(i); mm <= r.At && r.At-mm < n {
			total += r.B[mm%n]
		}
	}
	return total
}

func (r *minuteRing) state() minuteRingState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.minuteRingState
}

func (r *minuteRing) restore(s minuteRingState) {
	r.mu.Lock()
	r.minuteRingState = s
	r.mu.Unlock()
}

// hourRing counts per clock hour over the last 7 days.
type hourRing struct {
	mu sync.Mutex
	ringState
}

func (r *hourRing) add(now time.Time) {
	h := now.Unix() / 3600
	r.mu.Lock()
	defer r.mu.Unlock()
	n := int64(len(r.B))
	if h > r.At {
		for i := r.At + 1; i <= h && i-r.At <= n; i++ {
			r.B[i%n] = 0
		}
		r.At = h
	}
	if r.At-h < n {
		r.B[h%n]++
	}
}

// sum returns the count over the `hours` clock hours ending now (the current partial hour included).
func (r *hourRing) sum(now time.Time, hours int) (total int64) {
	h := now.Unix() / 3600
	n := int64(len(r.B))
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := 0; i < hours && int64(i) < n; i++ {
		if hh := h - int64(i); hh <= r.At && r.At-hh < n {
			total += r.B[hh%n]
		}
	}
	return total
}

// windows is the JSON shape of one rolling counter.
func (r *hourRing) windows(now time.Time) map[string]int64 {
	return map[string]int64{"last_24h": r.sum(now, 24), "last_7d": r.sum(now, 7*24)}
}

func (r *hourRing) state() ringState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ringState
}

func (r *hourRing) restore(s ringState) {
	r.mu.Lock()
	r.ringState = s
	r.mu.Unlock()
}

// usageCounters are the rolling counters behind /v1/stats. Totals since start are not kept: deploys restart the
// server, so they would measure time since the last deploy. The rings persist in a JSON file, saved every minute and on shutdown.
type usageCounters struct {
	saveMu sync.Mutex // periodic and shutdown snapshots share one temporary path

	events   hourRing // deduplicated events
	dups     hourRing // duplicates dropped
	streams  hourRing // WebSocket streams opened (/v0/stream, /v1/stream, /v1/nmea)
	requests hourRing // HTTP API requests (everything but streams, /health, /metrics)
	// Track 500-class responses, including 503 when ClickHouse is configured and expected. This short ring makes a
	// first burst visible before Prometheus has two samples of a new counter series and survives normal deploy restarts.
	trackErrors minuteRing

	smu     sync.Mutex
	sources map[string]*hourRing // events per source kind (see sourceKind)
}

func (u *usageCounters) source(name string) *hourRing {
	u.smu.Lock()
	defer u.smu.Unlock()
	if u.sources == nil {
		u.sources = map[string]*hourRing{}
	}
	r := u.sources[name]
	if r == nil {
		r = &hourRing{}
		u.sources[name] = r
	}
	return r
}

// sourceNames lists sources with a ring, dropping ones silent for the whole window so UDP station churn (ids
// change per boot without STATION_SALT) cannot grow the map, the usage file, or the /v1/stats response forever.
func (u *usageCounters) sourceNames(now time.Time) []string {
	h := now.Unix() / 3600
	u.smu.Lock()
	defer u.smu.Unlock()
	names := make([]string, 0, len(u.sources))
	for k, r := range u.sources {
		r.mu.Lock()
		stale := h-r.At >= int64(len(r.B))
		r.mu.Unlock()
		if stale {
			delete(u.sources, k)
			continue
		}
		names = append(names, k)
	}
	return names
}

// usageFile is the on-disk form: plain state, no locks.
type usageFile struct {
	Events, Dups, Streams, Requests ringState
	Sources, Stations               map[string]ringState
	TrackErrors                     minuteRingState
}

func (p *Pipeline) saveUsage(path string) error {
	u := &p.usage
	u.saveMu.Lock()
	defer u.saveMu.Unlock()
	out := usageFile{Events: u.events.state(), Dups: u.dups.state(), Streams: u.streams.state(), Requests: u.requests.state(), Sources: map[string]ringState{}, TrackErrors: u.trackErrors.state()}
	now := time.Now()
	for _, k := range u.sourceNames(now) {
		out.Sources[k] = u.source(k).state()
	}
	out.Stations = p.stations.rings(now)
	b, err := json.Marshal(&out)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (p *Pipeline) loadUsage(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var in usageFile
	if err := json.Unmarshal(b, &in); err != nil {
		return err
	}
	u := &p.usage
	u.events.restore(in.Events)
	u.dups.restore(in.Dups)
	u.streams.restore(in.Streams)
	u.requests.restore(in.Requests)
	u.trackErrors.restore(in.TrackErrors)
	for k, s := range in.Sources {
		u.source(k).restore(s)
	}
	p.stations.restoreRings(in.Stations)
	return nil
}

// recordWindows are the windows /v1/stats counts the vessel record over.
var recordWindows = []struct {
	key string
	age time.Duration
}{{"last_24h", 24 * time.Hour}, {"last_7d", 7 * 24 * time.Hour}, {"last_30d", 30 * 24 * time.Hour}}

// recordCounts are the vessel record's counts: every vessel it holds, and per window those heard (by seen)
// and first heard (by first_seen). The record reaches back through the import from ClickHouse, so these cover every
// vessel any archive holds.
type recordCounts struct {
	Total      int
	Heard, New map[string]int // keyed as recordWindows
}

// runRecordCounts refreshes the record's counts once a minute, so /v1/stats and get_coverage read them
// without a query: counting the whole record walks an index of every vessel ever heard.
func (p *Pipeline) runRecordCounts() {
	p.refreshRecordCounts(time.Now())
	for now := range time.Tick(time.Minute) {
		p.refreshRecordCounts(now)
	}
}

func (p *Pipeline) refreshRecordCounts(now time.Time) {
	c, err := p.store.counts(now)
	if err != nil {
		log.Printf("store: counts: %v", err)
		return
	}
	p.recordCounts.Store(c)
}

// vesselTotal is every vessel the network has heard: the record's count, or the cache's without a record.
// The cache can briefly hold a vessel the record has yet to count, so the larger wins.
func (p *Pipeline) vesselTotal(active int) int {
	if c := p.recordCounts.Load(); c != nil {
		return max(c.Total, active)
	}
	return active
}

// countRequests wraps the mux so every request is counted once, whatever handler serves it: API requests in
// the /v1/stats usage rings, all of them by route and status in /metrics, and each in the access log.
func (p *Pipeline) countRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/stream", "/v1/stream", "/v1/nmea", "/health", "/metrics":
		default:
			if r.Method != http.MethodOptions { // a browser's preflight, not a use of the API
				p.usage.requests.add(time.Now())
			}
		}
		start, sw := time.Now(), &statusWriter{ResponseWriter: w}
		r, note := withAccessNote(r)
		h.ServeHTTP(sw, r)
		end := time.Now()
		route := r.Pattern // set by the mux as it routes; empty for a path no route matched
		if route == "" {
			route = "other"
		}
		status := cmp.Or(sw.status, http.StatusOK)
		p.requests.observe(route, status, end.Sub(start))
		if route == trackRoute && status >= 500 && status < 600 && (status != http.StatusServiceUnavailable || p.chExpected) {
			p.usage.trackErrors.add(end)
		}
		p.logAccess(r, note, route, status, sw.bytes, start, end)
	})
}

func (p *Pipeline) serveStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	now := time.Now()

	stations := map[string]any{}
	var active, volunteerTotal, volunteerActive int
	bySource := map[string]int{}
	counts, vbs := p.rollups(now)
	rows := p.stationRowsFrom(now, counts)
	byVia, byClient, byMint := feedCounts(rows)
	for _, s := range rows {
		live := now.Sub(s.LastSeen) < stationActive
		if live {
			active++
		}
		kind := sourceKind(s.Source)
		bySource[kind]++
		// Keep this list in sync with the client's isVolunteer. v1 and http are retired contributor
		// identities that may still appear in the 30-day station list.
		if kind == "station" || kind == "udp" || kind == "http" || kind == "v1" || kind == "mmsi" {
			volunteerTotal++
			if live {
				volunteerActive++
			}
		}
	}
	stations["total"], stations["active"], stations["by_source"] = len(rows), active, bySource
	stations["volunteer_total"], stations["volunteer_active"] = volunteerTotal, volunteerActive
	stations["by_via"], stations["by_client"], stations["by_mint"] = byVia, byClient, byMint

	var withPos int
	byKind := map[string]int{}
	p.vmu.RLock()
	nv := len(p.vessels)
	for _, v := range p.vessels {
		if v.HasPos {
			withPos++
		}
		byKind[v.Kind]++
	}
	p.vmu.RUnlock()
	vessels := map[string]any{"total": p.vesselTotal(nv), "active": nv, "with_position": withPos, "by_kind": byKind}
	if c := p.recordCounts.Load(); c != nil {
		for _, w := range recordWindows {
			vessels[w.key] = c.Heard[w.key]
		}
		vessels["new"] = c.New
	}

	p.smu.RLock()
	streams := len(p.subs) - int(p.taps.Load())
	p.smu.RUnlock()
	clients := map[string]any{"streams": streams, "streams_opened": p.usage.streams.windows(now), "requests": p.usage.requests.windows(now)}

	sources := map[string]any{}
	names := map[string]bool{}
	for _, k := range p.usage.sourceNames(now) {
		names[k] = true
	}
	for k := range vbs { // a source that only ever duplicated others still hears vessels
		names[k] = true
	}
	age := map[string]time.Duration{} // youngest station of each kind; station rows also see duplicate-only activity
	for _, s := range rows {
		kind, a := sourceKind(s.Source), now.Sub(s.LastSeen)
		if cur, ok := age[kind]; !ok || a < cur {
			age[kind] = a
		}
	}
	for k := range names {
		vs := vbs[k]
		a, ok := age[k]
		if !ok {
			a = now.Sub(bootTime)
		}
		sources[k] = map[string]any{"events": p.usage.source(k).windows(now), "last_age_s": int64(a.Seconds()),
			"vessels": vs[0], "vessels_exclusive": vs[1]} // distinct MMSIs heard in the last vesselTTL; exclusive = no other kind heard them
		if d := p.delays.snapshot(k); d != nil {
			sources[k].(map[string]any)["delay"] = d
		}
	}

	p.rate.mu.Lock()
	perSec := p.rate.perSec
	p.rate.mu.Unlock()

	json.NewEncoder(w).Encode(map[string]any{
		"time":     now.UTC(),
		"stations": stations,
		"vessels":  vessels,
		"events":   map[string]any{"per_second": perSec, "last_24h": p.usage.events.sum(now, 24), "last_7d": p.usage.events.sum(now, 7*24), "duplicates": p.usage.dups.windows(now)},
		"clients":  clients,
		"sources":  sources,
	})
}
