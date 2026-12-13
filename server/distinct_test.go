package main

import (
	"context"
	"fmt"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var distinctT0 = time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC) // on a slot boundary

// The estimate stays within a few percent of the true count from a handful up to well past the budgets.
func TestDistinctCountsWithinAFewPercent(t *testing.T) {
	d := newDistinctBudget("tiles", 600)
	for i, want := range []int{1, 20, 100, 600, 1200, 3000} {
		key := fmt.Sprint("addr", i)
		var n int
		for j := range want {
			n, _ = d.count(key, "anonymous", distinctT0, uint64(j))
		}
		if err := math.Abs(float64(n-want)) / float64(want); err > 0.1 { // the standard error is about 1.6%
			t.Errorf("%d distinct counted as %d", want, n)
		}
	}
}

// Asking for the same tiles again, as a map does every few seconds, does not raise the count.
func TestDistinctRepeatsCountOnce(t *testing.T) {
	d := newDistinctBudget("tiles", 600)
	var n int
	for round := range 200 {
		for j := range 20 {
			n, _ = d.count("a", "anonymous", distinctT0.Add(time.Duration(round)*3*time.Second), tileItem(8, 130+j%5, 70+j/5))
		}
	}
	if n < 17 || n > 21 { // a few of the 20 can share a bit
		t.Errorf("20 tiles reloaded 200 times counted as %d", n)
	}
	if d.over["anonymous"] != 0 || d.crossings["anonymous"] != 0 {
		t.Errorf("a map viewer went over: %v %v", d.over, d.crossings)
	}
}

// A request with several items counts once in over, however many items it carries.
func TestDistinctOverPerRequest(t *testing.T) {
	d := newDistinctBudget("boxes", 10)
	for j := range 20 {
		d.count("a", "anonymous", distinctT0, uint64(2*j), uint64(2*j+1))
	}
	if o := d.over["anonymous"]; o < 13 || o > 16 { // past 10 after the sixth request
		t.Errorf("over %d, want 15", o)
	}
}

// Items age out of the window slot by slot: one asked for 10 minutes ago no longer counts.
func TestDistinctWindow(t *testing.T) {
	d := newDistinctBudget("tiles", 600)
	for j := range 100 {
		d.count("a", "anonymous", distinctT0, uint64(j))
	}
	if n, _ := d.count("a", "anonymous", distinctT0.Add(9*time.Minute), 1000); n < 95 {
		t.Errorf("at 9 minutes the first 100 should still count: %d", n)
	}
	if n, _ := d.count("a", "anonymous", distinctT0.Add(10*time.Minute), 1001); n > 3 {
		t.Errorf("at 10 minutes the first 100 should be gone: %d", n)
	}
	if d.exceeded("a", distinctT0.Add(10*time.Minute)) {
		t.Error("exceeded with 2 items")
	}
}

// Going past the budget counts one crossing per address, and every request past it, a repeat included, as one an
// enforced budget would refuse. Nothing else happens to the address.
func TestDistinctOver(t *testing.T) {
	d := newDistinctBudget("tiles", 50)
	crossings := 0
	for j := range 80 {
		if _, crossed := d.count("a", "anonymous", distinctT0, uint64(j)); crossed {
			crossings++
		}
	}
	d.count("a", "anonymous", distinctT0, 3) // a repeat
	if crossings != 1 || d.crossings["anonymous"] != 1 {
		t.Errorf("crossings %d, metric %v", crossings, d.crossings)
	}
	if o := d.over["anonymous"]; o < 26 || o > 35 {
		t.Errorf("over %d, want about 31", o)
	}
	if !d.exceeded("a", distinctT0) || d.exceeded("b", distinctT0) {
		t.Error("exceeded")
	}
	// Once the window empties the address is back under, and going over again is a new crossing.
	later := distinctT0.Add(11 * time.Minute)
	d.count("a", "anonymous", later, 0)
	for j := range 80 {
		d.count("a", "anonymous", later, uint64(j))
	}
	if d.crossings["anonymous"] != 2 {
		t.Errorf("crossings after the window emptied: %v", d.crossings)
	}
}

// A steady sweep that loses a slot of items at each rollover stays one crossing until it falls well under.
func TestDistinctCrossingHysteresis(t *testing.T) {
	d := newDistinctBudget("tiles", 600)
	item := uint64(0)
	for m := range 30 { // 70 new tiles a minute: about 560 to 700 in the window
		for range 70 {
			d.count("a", "anonymous", distinctT0.Add(time.Duration(m)*time.Minute), item)
			item++
		}
	}
	if c := d.crossings["anonymous"]; c != 1 {
		t.Errorf("a steady sweep crossed %d times", c)
	}
}

// A seeded hash means two processes put an item on different bits, so a client cannot choose items that share one.
func TestDistinctSeeded(t *testing.T) {
	a, b := newDistinctBudget("tiles", 1), newDistinctBudget("tiles", 1)
	for j := range 64 {
		a.count("k", "", distinctT0, uint64(j))
		b.count("k", "", distinctT0, uint64(j))
	}
	ua, ub := a.addrs["k"].union(distinctT0.UnixNano()/int64(distinctSlot)), b.addrs["k"].union(distinctT0.UnixNano()/int64(distinctSlot))
	if ua == ub {
		t.Error("two budgets set the same bits")
	}
}

// Many addresses cannot grow the table past its bound, and a full table keeps the busiest addresses.
func TestDistinctMemoryBound(t *testing.T) {
	d := newDistinctBudget("tiles", 600)
	for j := range 500 {
		d.count("busy", "anonymous", distinctT0, uint64(j))
	}
	for i := range 5 * distinctMaxAddrs {
		d.count(fmt.Sprint("flood", i), "anonymous", distinctT0, uint64(i))
		if len(d.addrs) > distinctMaxAddrs {
			t.Fatalf("%d addresses tracked", len(d.addrs))
		}
	}
	if n, _ := d.count("busy", "anonymous", distinctT0, 0); n < 450 {
		t.Errorf("the busiest address was dropped: %d", n)
	}
	if d.evicted == 0 {
		t.Error("evictions not counted")
	}
	// Addresses whose window has emptied go before any that are still counting.
	e := d.evicted
	later := distinctT0.Add(time.Hour)
	for i := range distinctMaxAddrs {
		d.count(fmt.Sprint("next", i), "anonymous", later, uint64(i))
	}
	if d.evicted != e {
		t.Errorf("%d live addresses dropped while expired ones were held", d.evicted-e)
	}
}

// Every address in one IPv6 /64 shares one count; an IPv4 address has its own.
func TestDistinctTilesPerSlash64(t *testing.T) {
	p := testPipeline(t)
	mux := httpHandler(p)
	for i := range 10 {
		r := httptest.NewRequest("GET", fmt.Sprintf("/v1/vessels/tiles/5/%d/10", i), nil)
		r.RemoteAddr = fmt.Sprintf("[2001:db8:1:2::%x]:5000", i+1)
		mux.ServeHTTP(httptest.NewRecorder(), r)
	}
	r := httptest.NewRequest("GET", "/v1/vessels/tiles/5/1/10", nil)
	r.RemoteAddr = "203.0.113.5:5000"
	mux.ServeHTTP(httptest.NewRecorder(), r)
	now := time.Now()
	slot := now.UnixNano() / int64(distinctSlot)
	got := map[string]int{}
	for k, a := range distinctTiles.addrs {
		u := a.union(slot)
		got[k] = estimate(&u)
	}
	if n := got["2001:db8:1:2::/64"]; n < 8 || n > 10 || got["203.0.113.5"] != 1 || len(got) != 2 { // two of ten tiles can share a bit
		t.Errorf("counts by key: %v", got)
	}
}

// Boxes count below the feeder tier only, and a search is not an area query.
func TestDistinctBoxesBelowFeeder(t *testing.T) {
	p := testPipeline(t)
	allowAnon = false
	defer func() { allowAnon = true }()
	dir := t.TempDir()
	p.access = newAccessArchive(dir, nil)
	kid, priv := testIssuer(t, p)
	partner, _ := signToken(priv, Claims{Kid: kid, Sub: "fleet-co", Role: "partner", Exp: time.Now().Add(time.Hour).Unix()})
	mux := httpHandler(p)
	get := func(path, tok string) {
		r := httptest.NewRequest("GET", path, nil)
		r.RemoteAddr = "198.51.100.7:5000"
		if tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		mux.ServeHTTP(httptest.NewRecorder(), r)
	}
	get("/v1/vessels?bbox=0,0,5,5", "")
	get("/v1/vessels?bbox=20,20,25,25", partner)
	get("/v1/vessels?q=ab&bbox=30,30,35,35", "")
	lines, _ := readAccess(t, p, dir)
	var got []int
	for _, l := range lines {
		got = append(got, l.Distinct)
	}
	if fmt.Sprint(got) != "[1 0 0]" {
		t.Errorf("distinct by request (anonymous, partner, search): %v", got)
	}
}

// A token's own request limit exempts it as the rate limits do: rpm 0 from tiles, any rpm from boxes.
func TestDistinctSkipsOwnRPM(t *testing.T) {
	p := testPipeline(t)
	allowAnon = false
	defer func() { allowAnon = true }()
	dir := t.TempDir()
	p.access = newAccessArchive(dir, nil)
	kid, priv := testIssuer(t, p)
	exp := time.Now().Add(time.Hour).Unix()
	zero, five := 0, 5
	unlimited, _ := signToken(priv, Claims{Kid: kid, Sub: "web", Role: "partner", Exp: exp, RPM: &zero})
	ownTiles, _ := signToken(priv, Claims{Kid: kid, Sub: "app", Role: "partner", Exp: exp, RPM: &five})
	pc := personalClaims(kid, "ed25519:x", time.Now())
	plain, _ := signToken(priv, pc)
	pc.RPM = &five
	ownBoxes, _ := signToken(priv, pc)
	mux := httpHandler(p)
	for i, c := range []struct{ path, tok string }{
		{"/v1/vessels/tiles/3/4/2", unlimited},
		{"/v1/vessels/tiles/3/4/2", ownTiles},
		{"/v1/vessels?bbox=0,0,5,5", ownBoxes},
		{"/v1/vessels?bbox=0,0,5,5", plain},
	} {
		r := httptest.NewRequest("GET", c.path, nil)
		r.RemoteAddr = fmt.Sprintf("198.51.100.%d:5000", 20+i)
		r.Header.Set("Authorization", "Bearer "+c.tok)
		mux.ServeHTTP(httptest.NewRecorder(), r)
	}
	lines, _ := readAccess(t, p, dir)
	var got []int
	for _, l := range lines {
		got = append(got, l.Distinct)
	}
	if fmt.Sprint(got) != "[0 1 0 1]" { // rpm 0 tile, rpm 5 tile, personal rpm 5 box, personal box
		t.Errorf("distinct by request: %v", got)
	}
}

// The /mcp area tools count against the same budget as /v1/vessels.
func TestDistinctBoxesFromMCP(t *testing.T) {
	p := mcpSeed(t)
	ctx := context.WithValue(context.Background(), mcpClaimsKey{}, anonymousClaims("198.51.100.8"))
	cs := mcpClientCtx(t, p, context.WithValue(ctx, mcpAddrKey{}, "198.51.100.8"))
	var out mcpVessels
	if msg := mcpCall(t, cs, "find_vessels_in_area", map[string]any{"bbox": map[string]float64{"min_lat": 59, "min_lon": 10, "max_lat": 60, "max_lon": 11}}, &out); msg != "" {
		t.Fatal(msg)
	}
	if msg := mcpCall(t, cs, "find_vessels_near", map[string]any{"lat": 30.0, "lon": 30.0}, &out); msg != "" {
		t.Fatal(msg)
	}
	if distinctBoxes.addrs["198.51.100.8"] == nil {
		t.Fatal("mcp area calls not counted")
	}
	u := distinctBoxes.addrs["198.51.100.8"].union(time.Now().UnixNano() / int64(distinctSlot))
	if n := estimate(&u); n < 1 || n > 2 {
		t.Errorf("%d boxes counted from two calls", n)
	}
	partner := mcpClientCtx(t, p, context.WithValue(context.WithValue(context.Background(), mcpClaimsKey{}, &Claims{Sub: "fleet", Role: "partner"}), mcpAddrKey{}, "198.51.100.9"))
	if msg := mcpCall(t, partner, "find_vessels_in_area", map[string]any{"bbox": map[string]float64{"min_lat": 59, "min_lon": 10, "max_lat": 60, "max_lon": 11}}, &out); msg != "" {
		t.Fatal(msg)
	}
	if distinctBoxes.addrs["198.51.100.9"] != nil {
		t.Error("a partner's area call counted")
	}
}

// A map panning a few times across one area counts a handful of boxes; a sweep counts one per box.
func TestBoxItemTellsPanningFromSweeping(t *testing.T) {
	pan := map[uint64]bool{}
	for i := range 100 { // a 2° view, nudged by a tenth of itself each time, wandering 2 views east
		lon := 10 + float64(i%20)*0.2
		lat := 59 + float64(i/20)*0.05
		pan[boxItem(bbox{lat, lon, lat + 2, lon + 2})] = true
	}
	if len(pan) > 9 {
		t.Errorf("panning counted %d boxes", len(pan))
	}
	sweep := map[uint64]bool{}
	for lat := -90.0; lat < 90; lat += 10 {
		for lon := -180.0; lon < 180; lon += 10 {
			sweep[boxItem(bbox{lat, lon, lat + 10, lon + 10})] = true
		}
	}
	if len(sweep) != 648 {
		t.Errorf("a world sweep in 10° boxes counted %d, want 648", len(sweep))
	}
	thin := map[uint64]bool{}
	for lat := -90.0; lat < 90; lat++ { // 1° by 100° boxes, 100 square degrees each
		for _, lon := range []float64{-180, -80, 20} {
			thin[boxItem(bbox{lat, lon, lat + 1, lon + 100})] = true
		}
	}
	if len(thin) != 540 {
		t.Errorf("a sweep in thin boxes counted %d, want 540", len(thin))
	}
	if boxItem(bbox{1, 1, 1, 1}) == boxItem(bbox{1, 1.01, 1, 1.01}) {
		t.Error("two points 0.01° apart are one box")
	}
}

// Over HTTP an /mcp area call reaches the access log with its count, as /v1/vessels does.
func TestDistinctMCPAccessLog(t *testing.T) {
	p := mcpSeed(t)
	allowAnon = false
	defer func() { allowAnon = true }()
	dir := t.TempDir()
	p.access = newAccessArchive(dir, nil)
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out mcpVessels
	if msg := mcpCall(t, cs, "find_vessels_in_area", map[string]any{"bbox": map[string]float64{"min_lat": 59, "min_lon": 10, "max_lat": 60, "max_lon": 11}}, &out); msg != "" {
		t.Fatal(msg)
	}
	cs.Close()
	srv.Close()
	lines, _ := readAccess(t, p, dir)
	found := false
	for _, l := range lines {
		found = found || (l.Route == "/mcp" && l.Distinct == 1)
	}
	if !found {
		t.Errorf("no /mcp line with distinct 1: %+v", lines)
	}
}

func TestDistinctAccessLogAndMetrics(t *testing.T) {
	p := testPipeline(t)
	dir := t.TempDir()
	p.access = newAccessArchive(dir, nil)
	mux := httpHandler(p)
	for _, path := range []string{"/v1/vessels/tiles/3/4/2", "/v1/vessels/tiles/3/4/3", "/v1/vessels/tiles/3/4/2"} {
		r := httptest.NewRequest("GET", path, nil)
		r.RemoteAddr = "198.51.100.9:6000"
		r.Header.Set("Origin", "https://openwaters.io")
		mux.ServeHTTP(httptest.NewRecorder(), r)
	}
	r := httptest.NewRequest("GET", "/metrics", nil)
	r.RemoteAddr = "127.0.0.1:1"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if body := w.Body.String(); !strings.Contains(body, `aiscast_distinct_addresses{budget="tiles"} 1`) ||
		!strings.Contains(body, `aiscast_distinct_crossings_total{budget="boxes",tier="anonymous"} 0`) {
		t.Errorf("metrics:\n%s", grepLines(w.Body.String(), "aiscast_distinct"))
	}
	lines, _ := readAccess(t, p, dir)
	var got []int
	for _, l := range lines {
		if strings.HasPrefix(l.Route, "/v1/vessels/tiles/") {
			got = append(got, l.Distinct)
		}
	}
	if len(got) != 3 || got[0] != 1 || got[1] < 1 || got[1] > 2 || got[2] != got[1] { // the two tiles can share a bit
		t.Errorf("distinct in the access log: %v", got)
	}
}

func grepLines(s, sub string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}
