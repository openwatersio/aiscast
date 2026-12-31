package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// useUp reads the older history of n vessels from 257000001 up, which must all be answered.
func useUp(t *testing.T, p *Pipeline, tok, ip string, n int) {
	t.Helper()
	for i := range n {
		httpLimit, anonTrackLimit = newLimiter("http", httpPerMinute), newLimiter("track", anonTracksPerMinute)
		if w := askTrack(p, tok, ip, fmt.Sprint(257000001+i), 5*24*time.Hour); w.Code != 200 {
			t.Fatalf("vessel %d: %d %s", i, w.Code, w.Body)
		}
	}
}

// oldTracks is oldTrackPipeline with the older position 4 days back, inside what a caller without an account may read.
func oldTracks(t *testing.T, n int, members ...string) (*Pipeline, func(sub string) string) {
	t.Helper()
	p, kid, key := oldTrackPipeline(t, 0)
	v := newVessel()
	v.Lat, v.Lon = 59.9, 10.7
	var points []trackPoint
	for i := range n {
		for _, age := range []time.Duration{4 * 24 * time.Hour, 3 * time.Hour} {
			points = append(points, newTrackPoint(257000001+uint32(i), time.Now().Add(-age).Truncate(time.Second), v, "aishub"))
		}
	}
	p.ch.w.insert(context.Background(), "", points)
	setFeed(t, p, memberFeed(members...), time.Now())
	return p, func(sub string) string { return signedToken(t, key, personalClaims(kid, sub, time.Now())) }
}

const nextVessel = "257000101" // the first past trackVesselsFree

func TestTrackVesselsCountPerAccount(t *testing.T) {
	p, token := oldTracks(t, 102, "ed25519:one", "ed25519:two")
	one, two := token("ed25519:one"), token("ed25519:two")
	useUp(t, p, one, "192.0.2.1", trackVesselsFree-1)

	// None of these takes the last place.
	useUp(t, p, one, "192.0.2.1", 3) // vessels already counted
	if w := askTrack(p, one, "192.0.2.1", nextVessel, 48*time.Hour); w.Code != 200 {
		t.Errorf("the last 48 hours of a new vessel: %d", w.Code)
	}
	if w := askTrack(p, one, "192.0.2.1", "257000999", 5*24*time.Hour); w.Code != 404 {
		t.Errorf("a vessel never heard: %d", w.Code)
	}
	useUp(t, p, two, "198.51.100.7", trackVesselsFree) // the account's other token takes it, and repeats the rest

	for who, w := range map[string]*struct{ tok, ip string }{"the first token": {one, "192.0.2.1"}, "the second": {two, "198.51.100.7"}, "elsewhere": {one, "203.0.113.9"}} {
		r := askTrack(p, w.tok, w.ip, nextVessel, 5*24*time.Hour)
		if r.Code != 429 || !strings.HasPrefix(r.Body.String(), "history limit: 100 ") {
			t.Errorf("%s, one vessel too many: %d %s", who, r.Code, r.Body)
		}
		var secs int
		if fmt.Sscan(r.Header().Get("Retry-After"), &secs); secs < 29*24*3600 || secs > 30*24*3600+1 {
			t.Errorf("Retry-After %d, want about 30 days", secs)
		}
	}
	if w := askTrack(p, one, "192.0.2.1", nextVessel, 47*time.Hour); w.Code != 200 {
		t.Errorf("the last 48 hours at the limit: %d", w.Code)
	}
	if w := askTrack(p, one, "192.0.2.1", "257000001", 30*24*time.Hour); w.Code != 200 {
		t.Errorf("a counted vessel at the limit: %d", w.Code)
	}
	if n := p.refusals.snapshot()[[2]string{"track_vessels", "personal"}]; n != 3 {
		t.Errorf("refusals counted: %d, want 3", n)
	}

	// A plan on the account lifts it, as does a feeder's own station.
	setFeed(t, p, fleetFeed(3, "ed25519:one"), time.Now())
	if w := askTrack(p, one, "192.0.2.1", nextVessel, 5*24*time.Hour); w.Code != 200 {
		t.Errorf("a plan: %d %s", w.Code, w.Body)
	}
	if w := get(t, p, "/v1/vessels/"+nextVessel+"/track?bbox=0,0,1,1&from="+time.Now().Add(-5*24*time.Hour).UTC().Format(time.RFC3339)+"&key="+one); w.Code != 200 {
		t.Errorf("a plan that admits no box, naming one: %d %s", w.Code, w.Body)
	}
	credit(p, "ed25519:two")
	credit(p, "ed25519:two")
	if w := askTrack(p, two, "198.51.100.7", nextVessel, 5*24*time.Hour); w.Code != 200 {
		t.Errorf("a feeder: %d %s", w.Code, w.Body)
	}
}

func TestTrackVesselsWithoutAnAccount(t *testing.T) {
	p, token := oldTracks(t, 102, "ed25519:member")
	refused := func(name, tok, ip string, want bool) {
		t.Helper()
		if w := askTrack(p, tok, ip, nextVessel, 5*24*time.Hour); (w.Code == 429) != want || (!want && w.Code != 200) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	stranger := token("ed25519:stranger")
	useUp(t, p, stranger, "2001:db8:1:2::1", trackVesselsFree)
	refused("the token at another address", stranger, "198.51.100.7", true)
	refused("another token at the address", token("ed25519:third"), "2001:db8:1:2::9", true)
	refused("no token at the address", "", "2001:db8:1:2::9", true)
	refused("an account at the address", token("ed25519:member"), "2001:db8:1:2::9", false)
	refused("no token elsewhere", "", "198.51.100.7", false)

	// Both the token and its address must have room, so the wait is the longer of the two, whichever it is.
	fill := func(kind, id string, age time.Duration) {
		t.Helper()
		for i := range trackVesselsFree {
			if err := p.store.openTrackVessel([]string{trackWho(kind, id)}, 258000001+uint32(i), time.Now().Add(-age)); err != nil {
				t.Fatal(err)
			}
		}
	}
	fill("address", "203.0.113.9", 20*24*time.Hour)
	fill("token", "ed25519:early", 20*24*time.Hour)
	for name, w := range map[string]*httptest.ResponseRecorder{
		"the token's is longer":   askTrack(p, stranger, "203.0.113.9", nextVessel, 5*24*time.Hour),
		"the address's is longer": askTrack(p, token("ed25519:early"), "2001:db8:1:2::9", nextVessel, 5*24*time.Hour),
	} {
		var secs int
		if fmt.Sscan(w.Header().Get("Retry-After"), &secs); w.Code != 429 || secs < 29*24*3600 {
			t.Errorf("%s: %d, Retry-After %d, want 30 days and not the other's 10", name, w.Code, secs)
		}
	}

	// With a stale feed a token in no known account may be a new member's: its neighbors' use does not refuse it.
	setFeed(t, p, memberFeed("ed25519:member"), time.Now().Add(-time.Hour))
	refused("a token the stale feed cannot place", token("ed25519:new"), "2001:db8:1:2::9", false)
}

// A member keeps the account's count through an outage of the accounts service.
func TestTrackVesselsWithAStaleFeed(t *testing.T) {
	p, token := oldTracks(t, 102, "ed25519:one", "ed25519:two")
	useUp(t, p, token("ed25519:one"), "192.0.2.1", trackVesselsFree)
	setFeed(t, p, memberFeed("ed25519:one", "ed25519:two"), time.Now().Add(-60*24*time.Hour))
	if w := askTrack(p, token("ed25519:two"), "198.51.100.7", nextVessel, 5*24*time.Hour); w.Code != 429 {
		t.Errorf("the account's other token: %d", w.Code)
	}
}

func TestTrackVesselsLastAcrossARestartAndExpire(t *testing.T) {
	p, token := oldTracks(t, 102, "ed25519:one")
	one := token("ed25519:one")
	useUp(t, p, one, "192.0.2.1", trackVesselsFree)
	rows := func(p *Pipeline) (n int) {
		if err := p.store.db.QueryRow(`SELECT count(*) FROM track_vessels`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := p.store.sweepTrackVessels(time.Now(), trackVesselsMax); err != nil || rows(p) != trackVesselsFree {
		t.Fatalf("rows: %d %v", rows(p), err)
	}

	next := restartedPipeline(t, p)
	noAuth = false
	next.auth = p.auth
	next.attachClickHouse(p.ch)
	if w := askTrack(next, one, "192.0.2.1", nextVessel, 5*24*time.Hour); w.Code != 429 {
		t.Fatalf("after a restart: %d", w.Code)
	}

	// One vessel's 30 days end, whether or not the sweep has run, and coming back to it did not extend them.
	useUp(t, next, one, "192.0.2.1", 1)
	if _, err := next.store.db.Exec(`UPDATE track_vessels SET at = at - ? WHERE mmsi = 257000001`, int64(trackVesselsKeep/time.Second)); err != nil {
		t.Fatal(err)
	}
	if w := askTrack(next, one, "192.0.2.1", nextVessel, 5*24*time.Hour); w.Code != 200 {
		t.Errorf("a place that expired: %d %s", w.Code, w.Body)
	}
	if w := askTrack(next, one, "192.0.2.1", "257000102", 5*24*time.Hour); w.Code != 429 {
		t.Errorf("only one place expired: %d", w.Code)
	}
	// Past the table's bound the oldest go first, so the newest places still hold.
	later := time.Now().Add(time.Hour)
	for _, mmsi := range []uint32{257000001, 257000002} {
		if err := next.store.openTrackVessel([]string{"another"}, mmsi, later); err != nil {
			t.Fatal(err)
		}
	}
	if err := next.store.sweepTrackVessels(time.Now(), 1); err != nil || rows(next) != 1 {
		t.Errorf("rows past the bound: %d %v", rows(next), err)
	}
	if open, err := next.store.trackVesselsOf("another", later); err != nil || len(open) != 1 {
		t.Errorf("the newest row went: %v %v", open, err)
	}
	if err := next.store.sweepTrackVessels(later.Add(trackVesselsKeep), trackVesselsMax); err != nil || rows(next) != 0 {
		t.Errorf("rows kept past 30 days: %d %v", rows(next), err)
	}
}

// Requests in flight together cannot each take the last place, and one that finds nothing gives its place back.
func TestTrackVesselsInFlight(t *testing.T) {
	p, _ := oldTracks(t, 0)
	now := time.Now()
	from := now.Add(-5 * 24 * time.Hour)
	cl := anonymousClaims("192.0.2.1")
	var wg sync.WaitGroup
	var mu sync.Mutex
	var places []*trackPlace
	for i := range 3 * trackVesselsFree {
		wg.Go(func() {
			if pl, msg, _ := p.takeTrackVessel(cl, "192.0.2.1", 257000001+uint32(i), from, now); msg == "" {
				mu.Lock()
				places = append(places, pl)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(places) != trackVesselsFree {
		t.Fatalf("%d admitted together, want %d", len(places), trackVesselsFree)
	}
	old := []trackPoint{{ts: from}}
	places[0].settle(nil, nil)
	places[1].settle([]trackPoint{{ts: now.Add(-time.Hour)}}, nil)
	places[2].settle(old, context.Canceled)
	for _, pl := range places[3:] {
		wg.Go(func() { pl.settle(old, nil) })
	}
	wg.Wait()
	for i := range 4 {
		pl, msg, wait := p.takeTrackVessel(cl, "192.0.2.1", 258000001+uint32(i), from, now)
		if (msg == "") != (i < 3) {
			t.Fatalf("place %d of the 3 given back: %q %v", i, msg, wait)
		}
		pl.settle(old, nil)
	}
	if len(p.trackVessels.reading) != 0 {
		t.Errorf("reads still held: %v", p.trackVessels.reading)
	}
}

// Reading an open vessel takes no second place, however the reads overlap, and two answers for one new vessel open it once.
func TestTrackVesselsOverlap(t *testing.T) {
	p, _ := oldTracks(t, 0)
	now := time.Now()
	from := now.Add(-5 * 24 * time.Hour)
	cl, who := anonymousClaims("192.0.2.1"), []string{trackWho("address", "192.0.2.1")}
	for i := range trackVesselsFree - 1 {
		if err := p.store.openTrackVessel(who, 257000001+uint32(i), now); err != nil {
			t.Fatal(err)
		}
	}
	take := func(mmsi uint32) *trackPlace {
		t.Helper()
		pl, msg, _ := p.takeTrackVessel(cl, "192.0.2.1", mmsi, from, now)
		if msg != "" {
			t.Fatalf("%d refused with %d open: %s", mmsi, trackVesselsFree-1, msg)
		}
		return pl
	}
	take(257000001) // open, and still being read
	a, b := take(258000001), take(258000001)
	b.now = now.Add(time.Minute)
	a.settle([]trackPoint{{ts: from}}, nil)
	b.settle([]trackPoint{{ts: from}}, nil)
	open, err := p.store.trackVesselsOf(who[0], now)
	if err != nil || len(open) != trackVesselsFree || open[258000001] != now.Unix() {
		t.Errorf("%d open, the last at %d, want %d at %d: %v", len(open), open[258000001], trackVesselsFree, now.Unix(), err)
	}
	if _, msg, wait := p.takeTrackVessel(cl, "192.0.2.1", 258000002, from, now); msg == "" || wait < trackVesselsKeep-time.Minute {
		t.Errorf("past the limit: %q %v", msg, wait)
	}
}

// Requests admitted while others settle find each vessel as a place held or as a row, never as neither.
func TestTrackVesselsSettleWhileAdmitting(t *testing.T) {
	p, _ := oldTracks(t, 0)
	now := time.Now()
	from := now.Add(-5 * 24 * time.Hour)
	cl := anonymousClaims("192.0.2.1")
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for i := range trackVesselsFree {
				pl, _, _ := p.takeTrackVessel(cl, "192.0.2.1", 257000001+uint32(w*1000+i), from, now)
				pl.settle([]trackPoint{{ts: from}}, nil)
			}
		})
	}
	wg.Wait()
	if open, err := p.store.trackVesselsOf(trackWho("address", "192.0.2.1"), now); err != nil || len(open) != trackVesselsFree {
		t.Errorf("%d vessels open, want %d: %v", len(open), trackVesselsFree, err)
	}
}

// The MCP tool counts against the same allowance as the track endpoint.
func TestMCPTrackVessels(t *testing.T) {
	p, token := oldTracks(t, 101, "ed25519:one")
	useUp(t, p, token("ed25519:one"), "192.0.2.1", trackVesselsFree-1)
	c := personalClaims("t", "ed25519:one", time.Now())
	ctx := context.WithValue(context.WithValue(context.Background(), mcpClaimsKey{}, p.effective(&c, "")), mcpAddrKey{}, "198.51.100.7")
	cs := mcpClientCtx(t, p, ctx)
	ask := func(mmsi int) string {
		var out mcpTrack
		return mcpCall(t, cs, "get_vessel_track", map[string]any{"mmsi": mmsi, "from": time.Now().Add(-5 * 24 * time.Hour).UTC().Format(time.RFC3339)}, &out)
	}
	if msg := ask(257000100); msg != "" {
		t.Errorf("the last place: %s", msg)
	}
	if msg := ask(257000101); !strings.HasPrefix(msg, "history limit:") || !strings.Contains(msg, "Retry in") {
		t.Errorf("past the limit: %q", msg)
	}
	if msg := ask(257000001); msg != "" {
		t.Errorf("a vessel counted over HTTP: %s", msg)
	}
	if w := askTrack(p, token("ed25519:one"), "192.0.2.1", nextVessel, 5*24*time.Hour); w.Code != 429 {
		t.Errorf("HTTP after MCP took the last place: %d", w.Code)
	}
}

func trialFeed(trial string, keys ...string) string {
	k, _ := json.Marshal(keys)
	return fmt.Sprintf(`{"complete":true,"subs":{"acct:alone":{"conns":5,"area":-1,"mmsis":500,"access_until":%d%s}},"accounts":{%q:{"keys":%s,"udp":[],"plan":{"conns":5,"area":-1,"mmsis":500,"access_until":%d%s}}}}`,
		until(), trial, ownerA, k, until(), trial)
}

// A plan on trial reads older history for trackVesselsTrial vessels, across the account's tokens, until it is paid.
func TestTrackVesselsOnTrial(t *testing.T) {
	p, token := oldTracks(t, 2, "ed25519:one", "ed25519:two")
	one, two := token("ed25519:one"), token("ed25519:two")
	now := time.Now()
	use := func(kind, id string, n int) {
		t.Helper()
		for i := range n {
			if err := p.store.openTrackVessel([]string{trackWho(kind, id)}, 258000001+uint32(i), now); err != nil {
				t.Fatal(err)
			}
		}
	}
	ask := func(name, tok, vessel string, want int) {
		t.Helper()
		if w := askTrack(p, tok, "192.0.2.1", vessel, 5*24*time.Hour); w.Code != want || want == 429 && !strings.HasPrefix(w.Body.String(), "history limit: 500 ") {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	use("account", ownerA, trackVesselsFree-1) // the free count, which the trial neither starts with nor falls back to
	setFeed(t, p, trialFeed(`,"trial":true`, "ed25519:one", "ed25519:two"), now)
	use("trial", ownerA, trackVesselsTrial-1)

	// By IMO the vessel counts under the MMSI it resolves to, so naming it either way uses one place.
	for _, mmsi := range []uint32{257000001, 257000002} {
		p.ingestPacket("kystverket", "kystverket", now, now, shipStatic(mmsi, "ONE"))
	}
	mustFlush(t, p)
	ask("the last place, by IMO", one, "9000001", 200)
	ask("the same vessel by MMSI, with the other token", two, "257000001", 200)
	if open, err := p.store.trackVesselsOf(trackWho("trial", ownerA), now); err != nil || len(open) != trackVesselsTrial {
		t.Errorf("vessels open: %d %v, want %d", len(open), err, trackVesselsTrial)
	}
	ask("past the limit, by IMO", one, "9000002", 429)
	ask("past the limit, with the other token", two, "257000002", 429)
	if w := askTrack(p, one, "192.0.2.1", "257000002", 47*time.Hour); w.Code != 200 {
		t.Errorf("the last 48 hours on trial: %d", w.Code)
	}
	// A box means nothing to a track, but this plan admits none, so the request is given the token's own allowance.
	if w := get(t, p, "/v1/vessels/257000002/track?bbox=0,0,1,1&from="+now.Add(-5*24*time.Hour).UTC().Format(time.RFC3339)+"&key="+one); w.Code != 429 {
		t.Errorf("past the limit, naming a box: %d", w.Code)
	}
	c := personalClaims("t", "ed25519:one", now)
	ctx := context.WithValue(context.Background(), mcpClaimsKey{}, p.effective(&c, ""))
	var out mcpTrack
	if msg := mcpCall(t, mcpClientCtx(t, p, ctx), "get_vessel_track", map[string]any{"imo": 9000002, "from": now.Add(-5 * 24 * time.Hour).UTC().Format(time.RFC3339)}, &out); !strings.HasPrefix(msg, "history limit: 500 ") {
		t.Errorf("past the limit, over MCP: %q", msg)
	}

	for name, trial := range map[string]string{"paid": "", "paid, said so": `,"trial":false`, "malformed": `,"trial":"yes"`} {
		setFeed(t, p, trialFeed(trial, "ed25519:one", "ed25519:two"), now)
		ask(name, one, "257000002", 200)
	}

	// Contributing earns the whole history, whatever plan is on trial.
	credit(p, "ed25519:two")
	credit(p, "ed25519:two")
	setFeed(t, p, trialFeed(`,"trial":true`, "ed25519:one", "ed25519:two"), now)
	ask("a contributor on trial", one, "257000002", 200)
}

// A subscription's own acct: token carries the trial too, whether or not an account holds it.
func TestTrackVesselsTrialOfAnAccountToken(t *testing.T) {
	p, _ := oldTracks(t, 1)
	acctPub, acctKey, _ := ed25519.GenerateKey(nil)
	p.auth.keys["acct"], p.auth.accountIssuer = acctPub, "acct"
	alone := signedToken(t, acctKey, Claims{Kid: "acct", Sub: "acct:alone", Role: "partner"})
	for i := range trackVesselsTrial {
		if err := p.store.openTrackVessel([]string{trackWho("trial", "acct:alone")}, 258000001+uint32(i), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	for trial, want := range map[string]int{`,"trial":true`: 429, "": 200} {
		setFeed(t, p, trialFeed(trial, "ed25519:one"), time.Now())
		if w := askTrack(p, alone, "192.0.2.1", "257000001", 5*24*time.Hour); w.Code != want {
			t.Errorf("trial %q: %d %s", trial, w.Code, w.Body)
		}
	}

	// In an account, it opens the account's vessels and has none of its own.
	setFeed(t, p, trialFeed(`,"trial":true`, "ed25519:one", "acct:alone"), time.Now())
	if w := askTrack(p, alone, "192.0.2.1", "257000001", 5*24*time.Hour); w.Code != 200 {
		t.Errorf("in an account with room: %d %s", w.Code, w.Body)
	}
	if open, err := p.store.trackVesselsOf(trackWho("trial", ownerA), time.Now()); err != nil || len(open) != 1 {
		t.Errorf("vessels the account has open: %d %v, want 1", len(open), err)
	}
}
