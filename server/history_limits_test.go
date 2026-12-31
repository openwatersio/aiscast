package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// stubHistory answers every read with one position, after read, when set, has had its say.
type stubHistory struct {
	read  func(ctx context.Context) error
	reads atomic.Int64
}

func (s *stubHistory) history(ctx context.Context, mmsi uint32, from, to time.Time, _ time.Duration, _ int, _ time.Time) ([]trackPoint, error) {
	s.reads.Add(1)
	if s.read != nil {
		if err := s.read(ctx); err != nil {
			return nil, err
		}
	}
	return []trackPoint{{mmsi: mmsi, ts: from.Add(to.Sub(from) / 2), lat6: 59 * 600000, lon6: 10 * 600000, source: "kystverket"}}, nil
}

func (p *Pipeline) stubTracks() *stubHistory {
	s := &stubHistory{}
	p.attachClickHouse(&chStore{w: &fakeCH{}, r: s})
	return s
}

const recentTrack = "/v1/vessels/257000001/track"

// olderTrack asks for the last three days, which start before the last 48 hours.
func olderTrack() string {
	return recentTrack + "?from=" + time.Now().Add(-72*time.Hour).UTC().Format(time.RFC3339)
}

// Free callers get 12 older-history requests a minute, by address whatever token they bring and by token
// whatever address it is at. Recent tracks keep their own limits, and paid, feeding and partner callers theirs.
func TestOlderHistoryBudget(t *testing.T) {
	p, kid, key := accountPipeline(t)
	p.stubTracks()
	h := httpHandler(p)
	setFeed(t, p, fleetFeed(3, "ed25519:plan"), time.Now())
	credit(p, "ed25519:feeds") // half of what the tier takes goes to the token's own station each time
	credit(p, "ed25519:feeds")
	personal := func(sub string) string { return signedToken(t, key, personalClaims(kid, sub, time.Now())) }
	send := func(path, ip, tok string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, reqFrom("GET", path, ip, tok))
		return w
	}
	ok := func(n int, path, ip, tok string) (ok int) {
		t.Helper()
		for range n {
			switch w := send(path, ip, tok); w.Code {
			case 200:
				ok++
			case 429:
			default:
				t.Fatalf("%s from %s: %d %s", path, ip, w.Code, w.Body)
			}
		}
		return ok
	}

	// without a token: 12, which are also the address's track requests
	if n := ok(14, olderTrack(), "192.0.2.1", ""); n != 12 {
		t.Errorf("anonymous older history: %d of 14, want 12", n)
	}
	if n := ok(1, recentTrack, "192.0.2.1", ""); n != 0 {
		t.Error("older history without a token did not count as a track request")
	}
	if n := ok(14, recentTrack, "192.0.2.2", ""); n != 12 {
		t.Errorf("anonymous recent tracks: %d of 14, want 12", n)
	}
	w := send(olderTrack(), "192.0.2.1", "")
	if w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "12 older-history requests a minute. Retry in") || !strings.Contains(w.Body.String(), "starts more than 48 hours ago") {
		t.Errorf("refusal: Retry-After %q, %s", w.Header().Get("Retry-After"), w.Body)
	}

	// with a personal token: 12, and recent tracks still count toward the shared limit alone
	if n := ok(14, olderTrack(), "192.0.2.3", personal("ed25519:a")); n != 12 {
		t.Errorf("personal older history: %d of 14, want 12", n)
	}
	if n := ok(30, recentTrack, "192.0.2.3", personal("ed25519:a")); n != 30 {
		t.Errorf("personal recent tracks after older history is spent: %d of 30", n)
	}
	// one token at two addresses, and two tokens or none at one address
	b := personal("ed25519:b")
	if n := ok(8, olderTrack(), "192.0.2.4", b) + ok(8, olderTrack(), "192.0.2.5", b); n != 12 {
		t.Errorf("one token at two addresses: %d of 16, want 12", n)
	}
	if w := send(olderTrack(), "192.0.2.5", b); !strings.Contains(w.Body.String(), "a minute for one token") {
		t.Errorf("the token's own refusal: %s", w.Body)
	}
	if n := ok(6, olderTrack(), "192.0.2.6", personal("ed25519:c")) + ok(5, olderTrack(), "192.0.2.6", personal("ed25519:d")) + ok(5, olderTrack(), "192.0.2.6", ""); n != 12 {
		t.Errorf("two tokens and none at one address: %d of 16, want 12", n)
	}
	// what the address refused did not use up the token
	if n := ok(4, olderTrack(), "192.0.2.6", personal("ed25519:e")) + ok(12, olderTrack(), "192.0.2.7", personal("ed25519:e")); n != 12 {
		t.Errorf("a token refused by a spent address, then on a fresh one: %d, want 12", n)
	}
	// 48 hours by a clock a little behind is recent, a range the handler refuses is not charged as older, and
	// to alone can reach back
	if n := ok(14, recentTrack+"?from="+time.Now().Add(-48*time.Hour-30*time.Second).UTC().Format(time.RFC3339), "192.0.2.8", personal("ed25519:f")); n != 14 {
		t.Errorf("the last 48 hours: %d of 14", n)
	}
	if w := send(recentTrack+"?from=yesterday", "192.0.2.8", personal("ed25519:f")); w.Code != 400 || historyLimit.spent("192.0.2.8", 1) {
		t.Errorf("a bad range: %d, charged as older history %v", w.Code, historyLimit.spent("192.0.2.8", 1))
	}
	if n := ok(14, recentTrack+"?to="+time.Now().Add(-72*time.Hour).UTC().Format(time.RFC3339), "192.0.2.9", personal("ed25519:g")); n != 12 {
		t.Errorf("older history named by to alone: %d of 14, want 12", n)
	}

	rpm := 60
	own := personalClaims(kid, "ed25519:rpm", time.Now())
	own.RPM = &rpm
	for i, c := range []struct{ name, tok string }{
		{"plan", personal("ed25519:plan")},
		{"earned feeder tier", personal("ed25519:feeds")},
		{"partner", signedToken(t, key, Claims{Kid: kid, Sub: "partner", Role: "partner", Exp: until()})},
		{"peer", signedToken(t, key, Claims{Kid: kid, Sub: "peer", Role: "peer", Exp: until()})},
		{"own request limit", signedToken(t, key, own)},
	} {
		if n := ok(30, olderTrack(), "198.51.100."+string(rune('1'+i)), c.tok); n != 30 {
			t.Errorf("%s: %d of 30 older-history requests", c.name, n)
		}
	}
	if n := p.refusals.snapshot()[[2]string{"history", "personal"}]; n == 0 {
		t.Error("older-history refusals are missing from the metrics")
	}
}

// get_vessel_track counts against the same budgets as the endpoint, so /mcp is not a way around them.
func TestMCPOlderHistoryBudget(t *testing.T) {
	p := testPipeline(t)
	p.stubTracks()
	call := func(addr string, c *Claims, args map[string]any) string {
		ctx := context.WithValue(context.WithValue(context.Background(), mcpClaimsKey{}, c), mcpAddrKey{}, addr)
		var out mcpTrack
		return mcpCall(t, mcpClientCtx(t, p, ctx), "get_vessel_track", args, &out)
	}
	older := map[string]any{"mmsi": 257000001, "from": time.Now().Add(-72 * time.Hour).UTC().Format(time.RFC3339)}
	recent := map[string]any{"mmsi": 257000001}
	count := func(n int, addr string, c *Claims, args map[string]any) (ok int) {
		for range n {
			msg := call(addr, c, args)
			if msg == "" {
				ok++
			} else if !strings.Contains(msg, "rate limited: 12 ") {
				t.Fatalf("%s: %s", addr, msg)
			}
		}
		return ok
	}
	tok := &Claims{Sub: "ed25519:m", Role: "personal"}
	if n := count(8, "192.0.2.1", tok, older) + count(8, "192.0.2.2", tok, older); n != 12 {
		t.Errorf("one token at two addresses: %d of 16, want 12", n)
	}
	if n := count(14, "192.0.2.3", anonymousClaims("192.0.2.3"), older); n != 12 {
		t.Errorf("anonymous: %d of 14, want 12", n)
	}
	// the endpoint and the tool share the budget
	h := httpHandler(p)
	noAuth = false
	t.Cleanup(func() { noAuth = true })
	w := httptest.NewRecorder()
	h.ServeHTTP(w, reqFrom("GET", olderTrack(), "192.0.2.3", ""))
	if w.Code != 429 {
		t.Errorf("the endpoint after the tool spent the address's budget: %d", w.Code)
	}
	if n := count(20, "192.0.2.1", tok, recent); n != 20 {
		t.Errorf("personal recent tracks: %d of 20", n)
	}
	for _, c := range []*Claims{{Sub: "f", Role: "personal", Feeder: true}, {Sub: "a", Role: "personal", Allowance: "plan", Owner: "o"}, {Sub: "p", Role: "partner"}} {
		if n := count(20, "192.0.2.4", c, older); n != 20 {
			t.Errorf("%+v: %d of 20 older-history calls", c, n)
		}
	}
}

// An address and a personal token read older history one request at a time: the next waits, and is refused after
// historyWait without earning a strike. Recent tracks and callers above the free tiers never wait.
func TestOlderHistoryOneAtATime(t *testing.T) {
	t.Setenv("HISTORY_READS", "2") // whatever the shell that runs the tests exports
	synctest.Test(t, func(t *testing.T) {
		p := banPipeline(t)
		kid, key := testIssuer(t, p)
		ch := p.stubTracks()
		h := httpHandler(p)
		gate := make(chan struct{})
		ch.read = func(context.Context) error { <-gate; return nil }
		personal := func(sub string) string { return signedToken(t, key, personalClaims(kid, sub, time.Now())) }
		var pending []*httptest.ResponseRecorder
		start := func(path, ip, tok string) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			w.Code = 0 // until the handler answers
			pending = append(pending, w)
			go func() {
				h.ServeHTTP(w, reqFrom("GET", path, ip, tok))
				if w.Code == 0 {
					w.Code = 200
				}
			}()
			synctest.Wait()
			return w
		}
		a := personal("ed25519:a")
		first := start(olderTrack(), "203.0.113.1", a)
		sameToken := start(olderTrack(), "203.0.113.2", a)
		sameAddr := start(olderTrack(), "203.0.113.1", personal("ed25519:b"))
		noToken := start(olderTrack(), "203.0.113.1", "")
		if n := ch.reads.Load(); n != 1 {
			t.Fatalf("%d older-history reads under way for one address and token, want 1", n)
		}
		start(recentTrack, "203.0.113.1", a)
		start(olderTrack(), "203.0.113.1", signedToken(t, key, Claims{Kid: kid, Sub: "partner", Role: "partner", Exp: until()}))
		start(olderTrack(), "203.0.113.3", personal("ed25519:c"))
		if n := ch.reads.Load(); n != 4 {
			t.Fatalf("%d reads under way, want 4: a recent track, a partner, or another free caller waited", n)
		}

		time.Sleep(historyWait)
		synctest.Wait()
		for name, w := range map[string]*httptest.ResponseRecorder{"same token": sameToken, "same address": sameAddr, "no token": noToken} {
			if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "6" || !strings.Contains(w.Body.String(), "one older-history request at a time") {
				t.Errorf("%s after waiting: %d, Retry-After %q, %s", name, w.Code, w.Header().Get("Retry-After"), w.Body)
			}
		}
		if n := p.refusals.snapshot()[[2]string{"history_busy", "personal"}]; n != 2 {
			t.Errorf("busy refusals counted for personal: %d, want 2", n)
		}
		next := start(olderTrack(), "203.0.113.1", a)
		if first.Code != 0 || next.Code != 0 {
			t.Fatalf("answered before the read finished: %d %d", first.Code, next.Code)
		}
		close(gate)
		synctest.Wait()
		if first.Code != 200 || next.Code != 200 {
			t.Errorf("the first and the one that waited in time: %d %d", first.Code, next.Code)
		}
		if len(p.turns.m) != 0 {
			t.Errorf("%d turns left behind", len(p.turns.m))
		}

		// a whole budget's worth at once, all but one refused, earns no strike
		gate = make(chan struct{})
		time.Sleep(2 * time.Minute)
		for range historyPerMinute {
			start(olderTrack(), "203.0.113.9", "")
		}
		time.Sleep(historyWait)
		synctest.Wait()
		if rows := p.bans.list(); len(rows) != 0 {
			t.Errorf("waiting for a turn earned a strike: %+v", rows)
		}
		close(gate)
		synctest.Wait()
		for i, w := range pending {
			if w.Code == 0 {
				t.Errorf("request %d never answered", i)
			}
		}
	})
}

// get_vessel_track takes its turn with the endpoint, and is refused as a tool error.
func TestMCPOlderHistoryOneAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := testPipeline(t)
		ch := p.stubTracks()
		gate := make(chan struct{})
		ch.read = func(context.Context) error { <-gate; return nil }
		ctx := context.WithValue(context.WithValue(context.Background(), mcpClaimsKey{}, &Claims{Sub: "ed25519:m", Role: "personal"}), mcpAddrKey{}, "203.0.113.1")
		in := mcpTrackIn{MMSI: 257000001, From: time.Now().Add(-72 * time.Hour).UTC().Format(time.RFC3339)}
		var first, second error
		go func() { _, _, first = p.mcpGetVesselTrack(ctx, nil, in) }()
		synctest.Wait()
		go func() { _, _, second = p.mcpGetVesselTrack(ctx, nil, in) }()
		time.Sleep(historyWait)
		synctest.Wait()
		if n := ch.reads.Load(); n != 1 || !errors.Is(second, errHistoryBusy) {
			t.Errorf("%d reads under way, the second call answered %v", n, second)
		}
		close(gate)
		synctest.Wait()
		if first != nil {
			t.Errorf("the first call: %v", first)
		}
	})
}

// A turn ends however the read does: an error, a panic, or a client that leaves while reading or waiting.
func TestOlderHistoryTurnAlwaysEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := testPipeline(t)
		ch := p.stubTracks()
		cl, now := &Claims{Sub: "ed25519:a", Role: "personal"}, time.Now()
		q := trackRequest{mmsi: 257000001, from: now.Add(-72 * time.Hour), to: now, shape: true, limit: 10}
		read := func(ctx context.Context) error {
			_, _, err := p.readTrack(ctx, cl, "203.0.113.1", q, now)
			return err
		}
		free := func(after string) {
			t.Helper()
			ch.read = nil
			if err := read(context.Background()); err != nil || len(p.turns.m) != 0 {
				t.Errorf("after %s: %v, %d turns held", after, err, len(p.turns.m))
			}
		}

		ch.read = func(context.Context) error { return errors.New("clickhouse is gone") }
		read(context.Background())
		free("an error")

		ch.read = func(context.Context) error { panic("a bad row") }
		func() {
			defer func() { recover() }()
			read(context.Background())
		}()
		free("a panic")

		ch.read = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
		reading, leaveReading := context.WithCancel(context.Background())
		waiting, leaveWaiting := context.WithCancel(context.Background())
		var waited error
		go read(reading)
		synctest.Wait()
		go func() { waited = read(waiting) }()
		synctest.Wait()
		leaveWaiting()
		synctest.Wait()
		if waited == nil || len(p.refusals.snapshot()) != 0 {
			t.Errorf("a client that left while waiting: %v, refusals %v", waited, p.refusals.snapshot())
		}
		leaveReading()
		synctest.Wait()
		free("clients that left")
	})
}

// Free callers share HISTORY_READS older-history reads. One past them waits, then gets a 503 without a strike, and
// a caller waiting for a place holds one place in line however many requests it sent. Recent tracks and callers
// above the free tiers are never counted.
func TestOlderHistoryReadsShared(t *testing.T) {
	t.Setenv("HISTORY_READS", "2")
	synctest.Test(t, func(t *testing.T) {
		p := banPipeline(t)
		kid, key := testIssuer(t, p)
		ch := p.stubTracks()
		h := httpHandler(p)
		gate := make(chan struct{})
		ch.read = func(context.Context) error { <-gate; return nil }
		var pending sync.WaitGroup
		start := func(path, ip, tok string) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			w.Code = 0 // until the handler answers
			pending.Go(func() {
				h.ServeHTTP(w, reqFrom("GET", path, ip, tok))
				if w.Code == 0 {
					w.Code = 200
				}
			})
			synctest.Wait()
			return w
		}
		metrics := func() string {
			w := httptest.NewRecorder()
			p.serveMetrics(w, httptest.NewRequest("GET", "/metrics", nil))
			return w.Body.String()
		}
		partner := signedToken(t, key, Claims{Kid: kid, Sub: "partner", Role: "partner", Exp: until()})

		// one address cannot take both places
		start(olderTrack(), "203.0.113.1", "")
		start(olderTrack(), "203.0.113.1", "")
		if n := ch.reads.Load(); n != 1 {
			t.Fatalf("one address runs %d older-history reads, want 1", n)
		}
		start(olderTrack(), "203.0.113.2", signedToken(t, key, personalClaims(kid, "ed25519:a", time.Now())))
		full := start(olderTrack(), "203.0.113.3", "")
		if n := ch.reads.Load(); n != 2 {
			t.Fatalf("%d older-history reads under way, want 2", n)
		}
		if m := metrics(); !strings.Contains(m, "aiscast_history_reads{state=\"running\"} 2\n") || !strings.Contains(m, "aiscast_history_reads{state=\"limit\"} 2\n") {
			t.Error("the metrics do not show 2 of 2 reads running")
		}
		start(recentTrack, "203.0.113.3", "")
		start(olderTrack(), "203.0.113.3", partner)
		if n := ch.reads.Load(); n != 4 {
			t.Fatalf("%d reads under way, want 4: a recent track or a partner waited for a place", n)
		}

		time.Sleep(historyWait)
		synctest.Wait()
		if full.Code != http.StatusServiceUnavailable || full.Header().Get("Retry-After") != "6" || !strings.Contains(full.Body.String(), "all are in use") {
			t.Errorf("no place in time: %d, Retry-After %q, %s", full.Code, full.Header().Get("Retry-After"), full.Body)
		}
		if n := p.refusals.snapshot()[[2]string{"history_reads", "anonymous"}]; n != 1 {
			t.Errorf("refusals counted: %d, want 1", n)
		}
		if rows := p.bans.list(); len(rows) != 0 || len(p.bans.windows) != 0 {
			t.Errorf("a busy server counted toward a strike: %+v, %d windows", rows, len(p.bans.windows))
		}

		// a client that leaves while it waits is not refused, and leaves nothing behind
		ctx, leave := context.WithCancel(context.Background())
		pending.Go(func() {
			h.ServeHTTP(httptest.NewRecorder(), reqFrom("GET", olderTrack(), "203.0.113.4", "").WithContext(ctx))
		})
		synctest.Wait()
		leave()
		synctest.Wait()
		if n := p.refusals.snapshot()[[2]string{"history_reads", "anonymous"}]; n != 1 {
			t.Errorf("a client that left was counted as refused: %d", n)
		}

		waited := start(olderTrack(), "203.0.113.5", "")
		close(gate)
		pending.Wait()
		if waited.Code != 200 {
			t.Errorf("one that got a place in time: %d", waited.Code)
		}
		if len(p.historyReads) != 0 || len(p.turns.m) != 0 {
			t.Errorf("%d places and %d turns left behind", len(p.historyReads), len(p.turns.m))
		}
	})
}

// A place is given back when the read fails, panics, or loses its client.
func TestOlderHistoryPlaceAlwaysReturned(t *testing.T) {
	p := testPipeline(t)
	ch := p.stubTracks()
	now := time.Now()
	q := trackRequest{mmsi: 257000001, from: now.Add(-72 * time.Hour), to: now, shape: true, limit: 10}
	ctx, leave := context.WithCancel(context.Background())
	for _, c := range []struct {
		name string
		read func(context.Context) error
	}{
		{"error", func(context.Context) error { return errors.New("clickhouse is gone") }},
		{"panic", func(context.Context) error { panic("a bad row") }},
		{"left", func(ctx context.Context) error { leave(); <-ctx.Done(); return ctx.Err() }}, // last: it ends ctx
	} {
		before := ch.reads.Load()
		ch.read = c.read
		func() {
			defer func() { recover() }()
			p.readTrack(ctx, anonymousClaims("203.0.113.1"), "203.0.113.1", q, now)
		}()
		if len(p.historyReads) != 0 || ch.reads.Load() != before+1 {
			t.Errorf("%s: %d places still taken, %d reads", c.name, len(p.historyReads), ch.reads.Load()-before)
		}
	}
}

// get_vessel_track shares the places too.
func TestMCPOlderHistoryReadsShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := testPipeline(t)
		p.stubTracks()
		for range cap(p.historyReads) {
			p.historyReads <- struct{}{}
		}
		in := mcpTrackIn{MMSI: 257000001, From: time.Now().Add(-72 * time.Hour).UTC().Format(time.RFC3339)}
		from := func(c *Claims) context.Context {
			return context.WithValue(context.WithValue(context.Background(), mcpClaimsKey{}, c), mcpAddrKey{}, "203.0.113.1")
		}
		if _, _, err := p.mcpGetVesselTrack(from(anonymousClaims("203.0.113.1")), nil, in); !errors.Is(err, errHistoryFull) {
			t.Errorf("anonymous: %v", err)
		}
		if _, _, err := p.mcpGetVesselTrack(from(&Claims{Sub: "p", Role: "partner"}), nil, in); err != nil {
			t.Errorf("partner: %v", err)
		}
	})
}

// A free caller's older-history read reaches ClickHouse with two threads at most, and a partner's with the
// server's own setting.
func TestFreeReadThreads(t *testing.T) {
	url := os.Getenv("CLICKHOUSE_TEST_URL")
	if url == "" {
		t.Skip("CLICKHOUSE_TEST_URL is not set")
	}
	conn, err := dialClickHouse(url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.conn.Close()
	var got, own uint64
	threads := func(n *uint64) func(context.Context) error {
		return func(ctx context.Context) error {
			return conn.conn.QueryRow(ctx, "SELECT toUInt64(getSetting('max_threads'))").Scan(n)
		}
	}
	if err := threads(&own)(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := testPipeline(t)
	ch := p.stubTracks()
	ch.read = threads(&got)
	now := time.Now()
	for _, c := range []struct {
		cl    *Claims
		shape bool
		want  uint64
	}{
		{anonymousClaims("203.0.113.1"), true, 2},
		{&Claims{Sub: "ed25519:a", Role: "personal"}, false, 2},
		{&Claims{Sub: "p", Role: "partner"}, true, own},
	} {
		q := trackRequest{mmsi: 257000001, from: now.Add(-72 * time.Hour), to: now, shape: c.shape, interval: time.Minute, limit: 10}
		if _, _, err := p.readTrack(context.Background(), c.cl, "203.0.113.1", q, now); err != nil || got != c.want {
			t.Errorf("%s: %d threads %v, want %d", c.cl.Role, got, err, c.want)
		}
	}
}

// The rules on free callers' older history meet one another: a request that any of them refuses opens no vessel
// and leaves no turn, read or place held.
func TestOlderHistoryRulesTogether(t *testing.T) {
	t.Setenv("HISTORY_READS", "2")
	synctest.Test(t, func(t *testing.T) {
		p, token := oldTracks(t, 0, "ed25519:one")
		ch := p.stubTracks()
		one, ip, account := token("ed25519:one"), "192.0.2.1", trackWho("account", ownerA)
		ctx := context.WithValue(context.WithValue(context.Background(), mcpClaimsKey{},
			p.effective(mcpPtr(personalClaims("t", "ed25519:one", time.Now())), "")), mcpAddrKey{}, ip)
		in := mcpTrackIn{MMSI: 257000001, From: time.Now().Add(-5 * 24 * time.Hour).UTC().Format(time.RFC3339)}
		refused := func(name string, status int, want, who string, open int, age time.Duration) {
			t.Helper()
			tok := one
			if who == "" { // no token
				tok = ""
			}
			w := askTrack(p, tok, ip, "257000001", age)
			if w.Code != status || !strings.Contains(w.Body.String(), want) {
				t.Errorf("%s: %d %s", name, w.Code, w.Body)
			}
			vessels, err := p.store.trackVesselsOf(account, time.Now())
			if err != nil || len(vessels) != open {
				t.Errorf("%s: %d vessels open, want %d: %v", name, len(vessels), open, err)
			}
			if len(p.trackVessels.reading) != 0 || ch.reads.Load() != 0 {
				t.Errorf("%s: places held %v, %d reads", name, p.trackVessels.reading, ch.reads.Load())
			}
		}
		age := 5 * 24 * time.Hour

		refused("no account", 403, "needs a free Open Waters account", "", 0, 30*24*time.Hour)

		release, _ := p.turns.take(context.Background(), "a:"+ip)
		refused("the caller's turn taken", 429, "one older-history request at a time", "one", 0, age)
		if _, _, err := p.mcpGetVesselTrack(ctx, nil, in); !errors.Is(err, errHistoryBusy) {
			t.Errorf("MCP with the turn taken: %v", err)
		}
		release()

		for range cap(p.historyReads) {
			p.historyReads <- struct{}{}
		}
		refused("every read busy", 503, "all are in use", "one", 0, age)
		if _, _, err := p.mcpGetVesselTrack(ctx, nil, in); !errors.Is(err, errHistoryFull) {
			t.Errorf("MCP with every read busy: %v", err)
		}
		if len(p.turns.m) != 0 || len(p.trackVessels.reading) != 0 {
			t.Errorf("after busy refusals: %d turns, places %v", len(p.turns.m), p.trackVessels.reading)
		}

		historyLimit = newLimiter("history", historyPerMinute)
		for range historyPerMinute {
			historyLimit.check(ip, historyLimit.max)
		}
		refused("12 a minute spent", 429, "12 older-history requests a minute", "one", 0, age)

		// With the vessels used up, the refusal comes at once, without waiting for a turn or a read.
		historyLimit, tokenHistoryLimit = newLimiter("history", historyPerMinute), newLimiter("history", historyPerMinute)
		for i := range trackVesselsFree {
			if err := p.store.openTrackVessel([]string{account}, 258000001+uint32(i), time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		start := time.Now()
		refused("the vessels used up", 429, "history limit:", "one", trackVesselsFree, age)
		if waited := time.Since(start); waited != 0 {
			t.Errorf("a request past the vessel limit waited %v", waited)
		}
	})
}

// A plan is not on the free limits whatever a request names: a plan by MMSI only admits no box, and a stray bbox
// must not put a paying customer on the token's own allowance.
func TestOlderHistoryPlanNamingABox(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, token := oldTracks(t, 0)
		p.stubTracks()
		setFeed(t, p, fleetFeed(3, "ed25519:plan"), time.Now())
		for range cap(p.historyReads) {
			p.historyReads <- struct{}{}
		}
		release, _ := p.turns.take(context.Background(), "a:192.0.2.1")
		defer release()
		for _, age := range []time.Duration{5 * 24 * time.Hour, 30 * 24 * time.Hour} {
			from := time.Now().Add(-age).UTC().Format(time.RFC3339)
			for i := range 2 * historyPerMinute {
				r := reqFrom("GET", "/v1/vessels/257000001/track?bbox=0,0,1,1&from="+from, "192.0.2.1", token("ed25519:plan"))
				w := httptest.NewRecorder()
				httpHandler(p).ServeHTTP(w, r)
				if w.Code != 200 {
					t.Fatalf("request %d, %v back: %d %s", i, age, w.Code, w.Body)
				}
			}
		}
	})
}
