package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestSubscriptionTelemetry(t *testing.T) {
	p := testPipeline(t)
	p.subscriptions = &subscriptionTelemetry{
		queue: make(chan subscriptionEvent, 32),
		customers: map[string]subscriptionCustomer{
			"coverage-test": {ID: "example", Name: "Example", Segment: "paid", Plan: "fleet"},
		},
	}
	p.vessels[111000111] = &vessel{IMO: 9241061, Seen: time.Now()}
	kid, priv := testIssuer(t, p)
	token, err := signToken(priv, Claims{Kid: kid, Sub: "coverage-test", Role: "partner", MMSIs: 1, Exp: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	nextToken, err := signToken(priv, Claims{Kid: kid, Sub: "coverage-second", Role: "partner", Conns: 1, Exp: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	const id = "3fe509a0-67e4-4471-90ba-de5655f2f332"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	headers := http.Header{"Authorization": {"Bearer " + token}, "X-Request-Id": {id}, "User-Agent": {"https://example.com/?secret=private"}}
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()

	get := func(path string, status int, authenticated bool) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, "GET", srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if authenticated {
			req.Header = headers.Clone()
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != status {
			t.Fatalf("%s: status %d, want %d", path, res.StatusCode, status)
		}
	}
	next := func(protocol, action string, subject ...string) subscriptionEvent {
		t.Helper()
		sub := "coverage-test"
		if len(subject) != 0 {
			sub = subject[0]
		}
		select {
		case e := <-p.subscriptions.queue:
			if e.Protocol != protocol || e.Action != action || e.Sub != sub || e.ConnectionID != id {
				t.Fatalf("unexpected event %+v", e)
			}
			return e
		case <-ctx.Done():
			t.Fatalf("missing %s %s event", protocol, action)
			return subscriptionEvent{}
		}
	}

	get("/v1/vessels?mmsi=123456789,987654321", http.StatusBadRequest, true)
	get("/v1/vessels?bbox=2,3,4,5&max_age=bad", http.StatusBadRequest, true)
	get("/v1/vessels?bbox=2,3,4,5,6", http.StatusBadRequest, true)
	get("/v1/vessels?bbox=2,3,4,5", http.StatusOK, false)
	get("/v1/vessels?bbox=12.3456,23.4567,13.4567,24.5678&mmsi=123456789&signed=private", http.StatusOK, true)
	e := next("rest", "subscribe")
	var encoded bytes.Buffer
	enc := json.NewEncoder(&encoded)
	e.writeRows(func(row subscriptionRow) error { return enc.Encode(row) })
	for _, value := range []string{"12.3,23.5,13.5,24.6", "123456789", "\"segment\":\"paid\"", "\"plan\":\"fleet\""} {
		if !strings.Contains(encoded.String(), value) {
			t.Errorf("missing %q in %s", value, &encoded)
		}
	}
	for _, value := range []string{token, "signed", "private", "12.3456"} {
		if strings.Contains(encoded.String(), value) {
			t.Errorf("unexpected %q in telemetry", value)
		}
	}
	get("/v1/stream?imo=invalid", http.StatusBadRequest, true)
	get("/v1/stream?bbox=NaN,0,1,1", http.StatusBadRequest, true)
	get("/v1/stream?imo=9241061", http.StatusOK, true)
	e = next("v1-sse", "subscribe")
	encoded.Reset()
	e.writeRows(func(row subscriptionRow) error { return enc.Encode(row) })
	if !strings.Contains(encoded.String(), "9241061") || strings.Contains(encoded.String(), "111000111") {
		t.Fatalf("expected only the requested IMO: %s", &encoded)
	}
	next("v1-sse", "disconnect")

	dial := func(path string) *websocket.Conn {
		t.Helper()
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+path, &websocket.DialOptions{HTTPHeader: headers})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.CloseNow() })
		return c
	}
	send := func(c *websocket.Conn, frame string) {
		t.Helper()
		if err := c.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
			t.Fatal(err)
		}
	}
	read := func(c *websocket.Conn, want string) {
		t.Helper()
		_, data, err := c.Read(ctx)
		if err != nil || !strings.Contains(string(data), want) {
			t.Fatalf("wanted %s, got %s (%v)", want, data, err)
		}
	}

	v0 := dial("/v0/stream")
	send(v0, fmt.Sprintf(`{"APIKey":%q,"BoundingBoxes":[[[10,20],[11,21]]],"FiltersShipMMSI":["123456789"]}`, token))
	read(v0, "SubscriptionConfirmation")
	next("v0-ws", "subscribe")
	send(v0, fmt.Sprintf(`{"APIKey":%q,"BoundingBoxes":[[[10,20],[11,21]]],"FiltersShipMMSI":["987654321"]}`, token))
	read(v0, "SubscriptionConfirmation")
	next("v0-ws", "replace")
	send(v0, fmt.Sprintf(`{"APIKey":%q,"BoundingBoxes":[[[10,20],[11,21]]]}`, nextToken))
	read(v0, "SubscriptionConfirmation")
	next("v0-ws", "disconnect")
	next("v0-ws", "subscribe", "coverage-second")
	conns.mu.Lock()
	oldSlots, newSlots := conns.n["coverage-test"], conns.n["coverage-second"]
	conns.mu.Unlock()
	if oldSlots != 0 || newSlots != 1 {
		t.Fatalf("v0 slots after subject change: previous=%d new=%d", oldSlots, newSlots)
	}
	send(v0, fmt.Sprintf(`{"APIKey":%q,"BoundingBoxes":[[[10,20],[91,21]]]}`, nextToken))
	read(v0, errMalformed)
	v0.CloseNow()
	next("v0-ws", "disconnect", "coverage-second")

	v1 := dial("/v1/stream")
	read(v1, "welcome")
	send(v1, `{"type":"subscribe","bbox":[[10,20,11]]}`)
	read(v1, "bad frame")
	send(v1, `{"type":"subscribe","mmsi":[123456789]}`)
	next("v1-ws", "subscribe")
	send(v1, `{"type":"subscribe","mmsi":[123456789,987654321]}`)
	read(v1, "too many mmsi")
	send(v1, `{"type":"subscribe","imo":[9241061]}`)
	next("v1-ws", "replace")
	send(v1, `{"type":"unsubscribe"}`)
	next("v1-ws", "unsubscribe")
	send(v1, `{"type":"unsubscribe"}`)
	v1.Close(websocket.StatusNormalClosure, "")
	next("v1-ws", "disconnect")
	select {
	case e := <-p.subscriptions.queue:
		t.Errorf("unexpected event %+v", e)
	default:
	}
}

func TestSubscriptionCustomerMapping(t *testing.T) {
	path := filepath.Join(t.TempDir(), "customers.json")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(`[
		{"customer":"fleet","customer_name":"Customer","segment":"paid","plan":"world","subjects":["partner:first","partner:second"]},
		{"customer":"trial","customer_name":"Trial","segment":"trial","plan":"none","subjects":["partner:trial"]}
	]`)
	customers, err := loadSubscriptionCustomers(path)
	if err != nil {
		t.Fatal(err)
	}
	s := subscriptionTelemetry{customers: customers}
	primary := s.customer(&Claims{Sub: "partner:first", Role: "partner"})
	secondary := s.customer(&Claims{Sub: "partner:second", Role: "partner"})
	trial := s.customer(&Claims{Sub: "partner:trial", Role: "partner"})
	unknown := s.customer(&Claims{Sub: "partner:unknown", Role: "partner"})
	if primary != secondary || primary.ID != "fleet" || primary.Plan != "world" || trial.Segment != "trial" || unknown.Segment != "unclassified" {
		t.Fatalf("wrong mapping: %+v %+v %+v %+v", primary, secondary, trial, unknown)
	}
	t.Setenv("PERSONAL_ISSUER_KEY", "personal-issuer:unused")
	for _, tc := range []struct {
		claims Claims
		want   string
	}{
		{Claims{Sub: "self-minted", Role: "personal", Kid: "personal-issuer"}, "free"},
		{Claims{Sub: "self-minted", Role: "personal", Kid: "personal-issuer", Feeder: true}, "contributor"},
		{Claims{Sub: "peer", Role: "peer"}, "internal"},
	} {
		if got := s.customer(&tc.claims); got.Segment != tc.want {
			t.Errorf("%s: got %s, want %s", tc.claims.Sub, got.Segment, tc.want)
		}
	}
	for _, bad := range []string{
		`[{"customer":"test","customer_name":"Test","segment":"paid","plan":"none","subjects":["sub"]}]`,
		`[{"customer":"test","customer_name":"Test","segment":"paid","plan":"fleet","subjects":["sub","sub"]}]`,
		`[{"customer":"test","customer_name":"Test","segment":"free","plan":"none","subjects":["sub"],"token":"secret"}]`,
	} {
		write(bad)
		if _, err := loadSubscriptionCustomers(path); err == nil {
			t.Errorf("accepted invalid mapping %s", bad)
		}
	}
}

func TestSubscriptionShutdownDrainsPendingEvents(t *testing.T) {
	s := &subscriptionTelemetry{
		queue:     make(chan subscriptionEvent, 2),
		drained:   make(chan struct{}),
		finishing: make(chan struct{}),
	}
	var log bytes.Buffer
	claims := &Claims{Sub: "partner:example", Role: "partner"}
	now := time.Now()
	s.offer("pending", "rest", "subscribe", claims, subscriptionFilters{}, now, now, false)
	stream := &subscriptionSession{s: s, id: "live", protocol: "v1-ws"}
	stream.subscribe(claims, subscriptionFilters{})

	stopped := make(chan bool, 1)
	go func() { stopped <- s.stop(time.Second) }()
	<-s.finishing
	enc := json.NewEncoder(&log)
	go s.writeEvents(context.Background(), func(_ context.Context, events ...subscriptionEvent) error {
		for _, e := range events {
			if err := e.writeRows(func(row subscriptionRow) error { return enc.Encode(row) }); err != nil {
				return err
			}
		}
		return nil
	})
	if !<-stopped {
		t.Fatal("subscription writer did not drain")
	}
	s.offer("late", "rest", "subscribe", claims, subscriptionFilters{}, now, now, false)
	stream.close()
	if !strings.Contains(log.String(), `"connection_id":"pending"`) || strings.Contains(log.String(), `"connection_id":"late"`) {
		t.Fatalf("unexpected shutdown output: %s", &log)
	}
	if strings.Count(log.String(), `"action":"disconnect"`) != 1 {
		t.Fatalf("wanted one shutdown disconnect: %s", &log)
	}
	if strings.Index(log.String(), `"action":"disconnect"`) > strings.Index(log.String(), `"connection_id":"pending"`) {
		t.Fatalf("queued REST event sent ahead of shutdown disconnect: %s", &log)
	}
}

func TestSubscriptionLokiBatchesTargetRows(t *testing.T) {
	var pushes, rows int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Streams []subscriptionStream `json:"streams"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		pushes++
		for _, stream := range body.Streams {
			if stream.Labels["job"] != "aiscast-subscriptions" || stream.Labels["protocol"] != "v1-ws" {
				t.Errorf("wrong Loki labels: %v", stream.Labels)
			}
			rows += len(stream.Values)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	loki := &subscriptionLoki{client: srv.Client(), url: srv.URL}
	mmsis := make(map[uint32]bool)
	for i := range uint32(300) {
		mmsis[123456000+i] = true
	}
	if err := loki.write(context.Background(), subscriptionEvent{T: time.Now(), Protocol: "v1-ws", filters: subscriptionFilters{mmsis: mmsis}}); err != nil {
		t.Fatal(err)
	}
	srv.Close()
	if pushes != 2 || rows != 301 {
		t.Errorf("sent %d rows in %d pushes, want 301 rows in two pushes", rows, pushes)
	}
}

func TestSubscriptionShutdownCancelsInFlightWrite(t *testing.T) {
	live, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &subscriptionTelemetry{
		queue:       make(chan subscriptionEvent, 4),
		drained:     make(chan struct{}),
		finishing:   make(chan struct{}),
		cancelWrite: cancel,
	}
	writing := make(chan string, 1)
	ends := make(chan subscriptionEvent, 1)
	retried := make(chan string, 1)
	go s.writeEvents(live, func(ctx context.Context, events ...subscriptionEvent) error {
		for _, e := range events {
			switch e.Action {
			case "subscribe":
				if ctx == live {
					writing <- e.id
					<-ctx.Done()
					return ctx.Err()
				}
				retried <- e.id
			case "disconnect":
				ends <- e
			}
		}
		return nil
	})
	stream := &subscriptionSession{s: s, id: "active", protocol: "v1-ws"}
	stream.subscribe(&Claims{Sub: "partner:example", Role: "partner"}, subscriptionFilters{})
	var original string
	select {
	case original = <-writing:
	case <-time.After(time.Second):
		t.Fatal("writer did not start the push")
	}
	if !s.stop(time.Second) {
		t.Fatal("in-flight push prevented shutdown")
	}
	select {
	case end := <-ends:
		if end.ConnectionID != "active" {
			t.Fatalf("unexpected disconnect: %+v", end)
		}
	default:
		t.Fatal("disconnect was not written")
	}
	select {
	case retry := <-retried:
		if retry == "" || retry != original {
			t.Fatalf("retry changed event ID from %q to %q", original, retry)
		}
	default:
		t.Fatal("interrupted event was not retried")
	}
}
