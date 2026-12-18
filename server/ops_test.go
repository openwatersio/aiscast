package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientIP(t *testing.T) {
	cases := []struct{ peer, xff, want string }{
		{"127.0.0.1:1234", "203.0.113.9", "203.0.113.9"},
		{"127.0.0.1:1234", "10.0.0.1, 203.0.113.9", "203.0.113.9"},
		{"[::1]:1234", "203.0.113.9", "203.0.113.9"},
		{"198.51.100.7:1234", "203.0.113.9", "198.51.100.7"}, // a public peer cannot name its own address
		{"127.0.0.1:1234", "", "127.0.0.1"},
		{"127.0.0.1:1234", "unknown", "127.0.0.1"}, // a hop that is not an address falls back to the peer
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.peer
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := clientIP(r); got != c.want {
			t.Errorf("peer %s xff %q: got %s want %s", c.peer, c.xff, got, c.want)
		}
	}
}

func TestRobotsDisallowsEverything(t *testing.T) {
	w := httptest.NewRecorder()
	httpHandler(testPipeline(t)).ServeHTTP(w, httptest.NewRequest("GET", "/robots.txt", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Disallow: /") {
		t.Errorf("robots.txt: %d %q", w.Code, w.Body.String())
	}
}

// A browser holding a token sends it in Authorization, which makes the request preflighted, so every JSON
// endpoint answers OPTIONS allowing that header. The query string keeps working for clients that need it.
func TestPreflightAllowsAuthorization(t *testing.T) {
	p := testPipeline(t)
	noAuth = false
	defer func() { noAuth = true }()
	kid, priv := testIssuer(t, p)
	tok, _ := signToken(priv, Claims{Kid: kid, Sub: "web", Role: "personal", Exp: time.Now().Add(time.Hour).Unix()})
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()

	for _, path := range []string{"/v1/vessels", "/v1/vessels/441754000", "/v1/vessels/441754000/track", "/v1/stations", "/v1/stats", "/mcp", "/openapi.json", "/v1/receive", "/v1/keys"} {
		req, _ := http.NewRequest("OPTIONS", srv.URL+path, nil)
		req.Header.Set("Origin", "https://example.test")
		req.Header.Set("Access-Control-Request-Method", "GET")
		req.Header.Set("Access-Control-Request-Headers", "authorization")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		allow := res.Header.Get("Access-Control-Allow-Headers")
		if res.StatusCode != 204 || res.Header.Get("Access-Control-Allow-Origin") != "*" || !strings.Contains(allow, "Authorization") || res.Header.Get("Access-Control-Max-Age") == "" {
			t.Errorf("%s preflight: %d origin %q allow %q max-age %q", path, res.StatusCode, res.Header.Get("Access-Control-Allow-Origin"), allow, res.Header.Get("Access-Control-Max-Age"))
		}
	}

	get := func(path, auth string) int {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	const box = "/v1/vessels?bbox=59,10,60,11"
	if s := get(box, "Bearer "+tok); s != 200 {
		t.Errorf("Authorization header: %d", s)
	}
	if s := get(box+"&key="+tok, ""); s != 200 {
		t.Errorf("?key=: %d", s)
	}
	if s := get(box, "Bearer nope"); s != 401 {
		t.Errorf("bad Authorization header: %d want 401", s)
	}
}

// A token's rpm claim moves its requests off the per-address limit: 0 lifts it, a positive value counts per sub.
// A token without the claim, or one that does not verify, still counts against the address, and one that does
// not verify is refused even by endpoints that never read the token.
func TestTokenRequestLimit(t *testing.T) {
	p := testPipeline(t)
	noAuth = false
	defer func() { noAuth = true }()
	httpLimit, tileLimit = newLimiter("test", 3), newLimiter("test", 2)
	defer func() { httpLimit, tileLimit = newLimiter("http", httpPerMinute), newLimiter("tiles", tilesPerMinute) }()
	kid, priv := testIssuer(t, p)
	exp := time.Now().Add(time.Hour).Unix()
	zero, five := 0, 5
	unlimited, _ := signToken(priv, Claims{Kid: kid, Sub: "web", Role: "partner", Exp: exp, RPM: &zero})
	own, _ := signToken(priv, Claims{Kid: kid, Sub: "app", Role: "partner", Exp: exp, RPM: &five})
	personal, _ := signToken(priv, personalClaims(kid, "ed25519:x", time.Now()))
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()

	get := func(path, tok string) int {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	count := func(path, tok string, n int) (ok int) {
		for range n {
			if get(path, tok) == 200 {
				ok++
			}
		}
		return ok
	}

	if s := get("/v1/stats", "ak1.nope.nope"); s != 401 {
		t.Errorf("bad token on a fresh address: %d want 401", s)
	}
	if ok := count("/v1/stats", "", 5); ok != 2 {
		t.Errorf("anonymous after a bad token: %d of 5 allowed, want 2", ok)
	}
	if ok := count("/v1/stats", unlimited, 10); ok != 10 {
		t.Errorf("rpm 0: %d of 10 allowed, want 10", ok)
	}
	if ok := count("/v1/stats", own, 7); ok != 5 {
		t.Errorf("rpm 5: %d of 7 allowed, want 5", ok)
	}
	if s := get("/v1/stats", personal); s != 429 {
		t.Errorf("personal token on a spent address: %d want 429", s)
	}
	if s := get("/v1/stats", "ak1.nope.nope"); s != 429 {
		t.Errorf("bad token on a spent address: %d want 429", s)
	}

	const tile = "/v1/vessels/tiles/0/0/0"
	if ok := count(tile, "", 3); ok != 2 {
		t.Errorf("anonymous tiles: %d of 3 allowed, want 2", ok)
	}
	if ok := count(tile, unlimited, 5); ok != 5 {
		t.Errorf("rpm 0 tiles: %d of 5 allowed, want 5", ok)
	}
	if s := get(tile, own); s != 429 {
		t.Errorf("rpm 5 tile on a spent address: %d want 429", s)
	}
}

// Per-address limits count an IPv6 /64 as one address, since a host picks its own addresses inside it.
func TestAddrKey(t *testing.T) {
	if a, b := addrKey("2001:db8:1:2::1"), addrKey("2001:db8:1:2:ffff::9"); a != b {
		t.Errorf("one /64 keyed apart: %q %q", a, b)
	}
	if a, b := addrKey("2001:db8:1:2::1"), addrKey("2001:db8:1:3::1"); a == b {
		t.Errorf("two /64s share the key %q", a)
	}
	if k := addrKey("192.0.2.7"); k != "192.0.2.7" {
		t.Errorf("IPv4 key %q", k)
	}
	if k := addrKey("not an address"); k != "not an address" {
		t.Errorf("unparseable key %q", k)
	}
}

// Area and list queries and anonymous tracks count against budgets of their own, by tier, and a refusal says
// which limit it met, when to come back, and what to do instead.
func TestRequestBudgets(t *testing.T) {
	p := testPipeline(t)
	noAuth = false
	defer func() { noAuth = true }()
	httpLimit, anonAreaLimit, personalAreaLimit, anonTrackLimit = newLimiter("http", 5), newLimiter("area", 2), newLimiter("area", 4), newLimiter("track", 1)
	tokenAreaLimit = newLimiter("area", 6)
	defer func() {
		tokenAreaLimit = newLimiter("area", personalAreaPerMinute)
		httpLimit, anonAreaLimit = newLimiter("http", httpPerMinute), newLimiter("area", anonAreaPerMinute)
		personalAreaLimit, anonTrackLimit = newLimiter("area", personalAreaPerMinute), newLimiter("track", anonTracksPerMinute)
	}()
	kid, priv := testIssuer(t, p)
	personal, _ := signToken(priv, personalClaims(kid, "ed25519:x", time.Now()))
	feeder, _ := signToken(priv, Claims{Kid: kid, Sub: "f", Role: "feeder", Exp: time.Now().Add(time.Hour).Unix()})
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()

	get := func(path, tok, from string) *http.Response {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		req.Header.Set("X-Forwarded-For", from)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { res.Body.Close() })
		return res
	}
	count := func(path, tok, from string, n int) (ok int) {
		for range n {
			if get(path, tok, from).StatusCode != 429 {
				ok++
			}
		}
		return ok
	}
	const area, v4 = "/v1/vessels?bbox=49,0,50,1", "192.0.2.1"

	if ok := count(area, "", v4, 4); ok != 2 {
		t.Errorf("anonymous area queries: %d of 4 allowed, want 2", ok)
	}
	res := get(area, "", v4)
	body, _ := io.ReadAll(res.Body)
	if secs, err := strconv.Atoi(res.Header.Get("Retry-After")); res.StatusCode != 429 || err != nil || secs < 1 || secs > 60 {
		t.Errorf("refusal: status %d, Retry-After %q", res.StatusCode, res.Header.Get("Retry-After"))
	}
	if h := res.Header.Get("Access-Control-Expose-Headers"); h != "Retry-After" {
		t.Errorf("a page cannot read Retry-After: Access-Control-Expose-Headers %q", h)
	}
	for _, want := range []string{"rate limited: 2 area and list queries on /v1/vessels a minute without a token", "/v1/stream", limitsURL} {
		if !strings.Contains(string(body), want) {
			t.Errorf("refusal %q does not say %q", body, want)
		}
	}
	if n := p.refusals.snapshot()[[2]string{"area", "anonymous"}]; n != 3 {
		t.Errorf("area refusals counted for anonymous: %d, want 3", n)
	}
	// the spent area budget leaves the shared one alone, and a search counts against the shared one
	if ok := count("/v1/stats", "", v4, 3) + count("/v1/vessels?q=ab", "", v4, 3); ok != 5 {
		t.Errorf("shared budget after the area budget is spent: %d of 6 allowed, want 5", ok)
	}
	// a personal token has a larger area budget, its own even on an address whose shared budget is spent
	if ok := count(area, personal, v4, 6); ok != 4 {
		t.Errorf("personal area queries: %d of 6 allowed, want 4", ok)
	}
	// a token has a budget of its own as well, 6 here: after 4 from one address, a second address gives it 2
	// more, not that address's 4, and a third gives it none
	roaming, _ := signToken(priv, personalClaims(kid, "ed25519:r", time.Now()))
	if ok := count(area, roaming, "192.0.2.19", 4) + count(area, roaming, "192.0.2.20", 6); ok != 6 {
		t.Errorf("personal area queries from two addresses: %d of 10 allowed, want 6", ok)
	}
	if ok := count(area, roaming, "192.0.2.21", 3); ok != 0 {
		t.Errorf("personal area queries from a third address: %d of 3 allowed, want 0", ok)
	}
	res = get(area, roaming, "192.0.2.21")
	if body, _ := io.ReadAll(res.Body); !strings.Contains(string(body), "a minute for one token, counted across every address") {
		t.Errorf("the token budget's refusal does not say it counts by token: %q", body)
	}
	// what the token's budget refused did not use up the third address, which another token still has
	other, _ := signToken(priv, personalClaims(kid, "ed25519:y", time.Now()))
	if ok := count(area, other, "192.0.2.21", 6); ok != 4 {
		t.Errorf("another token behind that address: %d of 6 allowed, want 4", ok)
	}
	// and what an address refuses, once others behind it have spent it, does not use up a token: this one
	// is refused there and still has its whole budget elsewhere
	late, _ := signToken(priv, personalClaims(kid, "ed25519:l", time.Now()))
	if ok := count(area, late, "192.0.2.21", 5) + count(area, late, "192.0.2.22", 4); ok != 4 {
		t.Errorf("a token refused by a spent address, then on a fresh one: %d allowed, want 4", ok)
	}
	// from the feeder tier up, an area query is one more request against the shared budget
	if ok := count(area, feeder, "192.0.2.9", 6); ok != 5 {
		t.Errorf("feeder area queries: %d of 6 allowed, want 5", ok)
	}
	if ok := count("/v1/vessels/257000001/track", "", "192.0.2.2", 3); ok != 1 {
		t.Errorf("anonymous tracks: %d of 3 allowed, want 1", ok)
	}
	if ok := count("/v1/vessels/257000001/track", personal, "192.0.2.3", 6); ok != 5 {
		t.Errorf("personal tracks count against the shared budget: %d of 6 allowed, want 5", ok)
	}
	// two addresses in one /64 share a budget; the next /64 has its own
	if ok := count(area, "", "2001:db8:1:2::1", 2) + count(area, "", "2001:db8:1:2::2", 2); ok != 2 {
		t.Errorf("one /64: %d of 4 allowed, want 2", ok)
	}
	if ok := count(area, "", "2001:db8:1:3::1", 1); ok != 1 {
		t.Errorf("another /64 refused")
	}
}

// An MCP tool that answers an area, a list or a track counts against the budget that answer has over HTTP, so
// /mcp is not a way around it.
func TestMCPChargesBudgets(t *testing.T) {
	p := testPipeline(t)
	anonAreaLimit, anonTrackLimit = newLimiter("area", 2), newLimiter("track", 1)
	defer func() {
		anonAreaLimit, anonTrackLimit = newLimiter("area", anonAreaPerMinute), newLimiter("track", anonTracksPerMinute)
	}()
	from := func(addr string, c *Claims) context.Context {
		return context.WithValue(context.WithValue(context.Background(), mcpClaimsKey{}, c), mcpAddrKey{}, addr)
	}
	anon := from("192.0.2.1", anonymousClaims("192.0.2.1"))
	for i := range 2 {
		if err := p.mcpCharge(anon, mcpClaims(anon), areaLimitFor); err != nil {
			t.Fatalf("area call %d: %v", i, err)
		}
	}
	if err := p.mcpCharge(anon, mcpClaims(anon), areaLimitFor); err == nil || !strings.Contains(err.Error(), "rate limited: 2 area and list queries") {
		t.Errorf("third area call: %v", err)
	}
	if err := p.mcpCharge(anon, mcpClaims(anon), trackLimitFor); err != nil {
		t.Errorf("first track call: %v", err)
	}
	if err := p.mcpCharge(anon, mcpClaims(anon), trackLimitFor); err == nil {
		t.Error("second track call allowed")
	}
	if n := p.refusals.snapshot()[[2]string{"area", "anonymous"}]; n != 1 {
		t.Errorf("area refusals: %d, want 1", n)
	}
	// a personal token's calls count against the token as well as the address
	personalAreaLimit, tokenAreaLimit = newLimiter("area", 2), newLimiter("area", 3)
	defer func() {
		personalAreaLimit, tokenAreaLimit = newLimiter("area", personalAreaPerMinute), newLimiter("area", personalAreaPerMinute)
	}()
	tok := &Claims{Sub: "ed25519:m", Role: "personal"}
	var ok int
	for _, addr := range []string{"192.0.2.30", "192.0.2.30", "192.0.2.31", "192.0.2.31", "192.0.2.32"} {
		if p.mcpCharge(from(addr, tok), mcpClaims(from(addr, tok)), areaLimitFor) == nil {
			ok++
		}
	}
	if ok != 3 {
		t.Errorf("a personal token's area calls from three addresses: %d allowed, want 3", ok)
	}
	// the feeder tier has no budget of its own, a caller that did not come over HTTP has no address to count
	// by, and a token with its own request limit is counted by that alone
	zero := 0
	for name, ctx := range map[string]context.Context{
		"feeder":  from("192.0.2.1", &Claims{Sub: "f", Role: "feeder"}),
		"in-proc": context.Background(),
		"own rpm": from("192.0.2.1", &Claims{Sub: "p", Role: "personal", RPM: &zero}),
	} {
		for range 5 {
			if err := p.mcpCharge(ctx, mcpClaims(ctx), areaLimitFor); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
}

// Anonymous streams are capped per addrKey, so two addresses in one IPv6 /64 share the two streams.
func TestAnonymousStreamSlotsPerNetwork(t *testing.T) {
	a, b, other := "2001:db8:9:1::1", "2001:db8:9:1::2", "2001:db8:9:2::1"
	var rel []func()
	defer func() {
		for _, f := range rel {
			f()
		}
	}()
	for _, ip := range []string{a, b} {
		f, err := acquireStream(anonymousClaims(ip), ip)
		if err != nil {
			t.Fatalf("stream from %s: %v", ip, err)
		}
		rel = append(rel, f)
	}
	if _, err := acquireStream(anonymousClaims(b), b); err == nil {
		t.Error("a third anonymous stream from one /64 was allowed")
	}
	f, err := acquireStream(anonymousClaims(other), other)
	if err != nil {
		t.Fatalf("stream from another /64: %v", err)
	}
	rel = append(rel, f)
}

// One address is given tokens for keysPerHour new keys an hour, counted in one step so that requests arriving
// together cannot exceed it. A place comes back only when every request for its key failed.
func TestMintBudget(t *testing.T) {
	var b mintBudget
	now := time.Now()
	const addr = "192.0.2.1"
	var wg sync.WaitGroup
	var got atomic.Int64
	for i := range keysPerHour * 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if pl, _ := b.reserve(addr, fmt.Sprintf("ed25519:%d", i), now); pl != nil {
				got.Add(1)
				b.settle(pl, true)
			}
		}()
	}
	wg.Wait()
	if got.Load() != keysPerHour {
		t.Fatalf("%d keys minted together, want %d", got.Load(), keysPerHour)
	}
	pl, wait := b.reserve(addr, "ed25519:new", now.Add(time.Minute))
	if pl != nil || wait <= 58*time.Minute || wait > 59*time.Minute {
		t.Errorf("a key past the budget: allowed %v, wait %v", pl != nil, wait)
	}
	if pl, _ := b.reserve("192.0.2.2", "ed25519:new", now); pl == nil {
		t.Error("another address was refused")
	}
	if pl, _ := b.reserve(addr, "ed25519:late", now.Add(time.Hour+time.Second)); pl == nil {
		t.Error("still refused after the hour")
	}

	// spent fills all but one of a fresh budget's places
	spent := func() {
		b = mintBudget{}
		for i := range keysPerHour - 1 {
			pl, _ := b.reserve(addr, fmt.Sprintf("ed25519:%d", i), now)
			b.settle(pl, true)
		}
	}
	room := func(at time.Time) bool {
		pl, _ := b.reserve(addr, "ed25519:new", at)
		return pl != nil
	}
	// two requests for one new key share a place; it is spent if either mints, in either order
	for name, firstMints := range map[string]bool{"first mints": true, "second mints": false} {
		spent()
		first, _ := b.reserve(addr, "ed25519:k", now)
		second, _ := b.reserve(addr, "ed25519:k", now)
		b.settle(first, firstMints)
		b.settle(second, !firstMints)
		if room(now) {
			t.Errorf("%s: the failing request freed the place the other minted on", name)
		}
	}
	// and it comes back once both have failed
	spent()
	first, _ := b.reserve(addr, "ed25519:k", now)
	second, _ := b.reserve(addr, "ed25519:k", now)
	b.settle(first, false)
	if room(now) {
		t.Error("a place was freed while a request for its key was still minting")
	}
	b.settle(second, false)
	if !room(now) {
		t.Error("a place was not given back after every request for its key failed")
	}
	// a request that outlives its hour settles its own place, not the key's place in the next hour
	spent()
	stale, _ := b.reserve(addr, "ed25519:k", now)
	next := now.Add(time.Hour + time.Second)
	for i := range keysPerHour - 1 {
		pl, _ := b.reserve(addr, fmt.Sprintf("ed25519:n%d", i), next)
		b.settle(pl, true)
	}
	fresh, _ := b.reserve(addr, "ed25519:k", next)
	b.settle(stale, false)
	b.settle(fresh, true)
	if room(next) {
		t.Error("a request from the hour before freed the place a mint in this hour holds")
	}
}

// Over HTTP the mint budget refuses a new key past keysPerHour with a Retry-After, and never a key that has
// held a token before, whatever the process remembers of the hour.
func TestMintBudgetOverHTTP(t *testing.T) {
	p := testPipeline(t)
	noAuth = false
	defer func() { noAuth = true }()
	pub, seed := newIssuerKey()
	t.Setenv("PERSONAL_ISSUER_KEY", "p:"+seed)
	pb, _ := base64.RawURLEncoding.DecodeString(pub)
	p.auth = &verifier{keys: map[string]ed25519.PublicKey{"p": ed25519.PublicKey(pb)}, revoked: map[string]bool{}}
	old := keysLimit
	keysLimit = newLimiter("keys", 100)
	defer func() { keysLimit = old }()
	mint := func(k testKey, ts int64) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/v1/keys", strings.NewReader(k.signed(ts, false, nil, nil)))
		r.RemoteAddr = "9.9.9.9:1"
		w := httptest.NewRecorder()
		p.serveKeys(w, r)
		return w
	}
	now := time.Now().Unix()
	first := newTestKey()
	if w := mint(first, now); w.Code != 200 {
		t.Fatalf("first key: %d %s", w.Code, w.Body)
	}
	p.mintKeys = mintBudget{} // a restart forgets the hour; the station record still knows the key
	for i := range keysPerHour {
		if w := mint(newTestKey(), now); w.Code != 200 {
			t.Fatalf("key %d: %d %s", i, w.Code, w.Body)
		}
	}
	w := mint(newTestKey(), now)
	if secs, err := strconv.Atoi(w.Header().Get("Retry-After")); w.Code != 429 || err != nil || secs < 3500 || secs > 3601 || !strings.Contains(w.Body.String(), "new keys in the last hour") {
		t.Errorf("a key past the budget: %d, Retry-After %q, %s", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
	if n := p.refusals.snapshot()[[2]string{"mint", ""}]; n != 1 {
		t.Errorf("mint refusals: %d, want 1", n)
	}
	if w := mint(first, now+1); w.Code != 200 {
		t.Errorf("a key that held a token before, on a spent address: %d %s", w.Code, w.Body)
	}
	bad := newTestKey()
	r := httptest.NewRequest("POST", "/v1/keys", strings.NewReader(strings.Replace(bad.signed(now, false, nil, nil), `"sig":"`, `"sig":"A`, 1)))
	r.RemoteAddr = "8.8.8.8:1"
	rec := httptest.NewRecorder()
	p.serveKeys(rec, r)
	if rec.Code == 200 {
		t.Fatalf("a bad signature minted: %s", rec.Body)
	}
	p.mintKeys.mu.Lock()
	held := len(p.mintKeys.seen[addrKey("8.8.8.8")].subs)
	p.mintKeys.mu.Unlock()
	if held != 0 {
		t.Errorf("a failed mint kept its place: %d held", held)
	}
}

// A refusal is counted under the tier the caller has earned, so a tokenless caller from a network that feeds
// by UDP is not counted as anonymous.
func TestRefusalsCountTheEarnedTier(t *testing.T) {
	p := testPipeline(t)
	noAuth = false
	defer func() { noAuth = true }()
	httpLimit = newLimiter("http", 1)
	defer func() { httpLimit = newLimiter("http", httpPerMinute) }()
	const ip = "192.0.2.77"
	for range feederMinEvents24h {
		p.stations.event(&Event{Station: udpStation(ip), Source: udpStation(ip), Time: time.Now(), MMSI: 1})
	}
	p.stations.noteNet(netKey(ip), udpStation(ip))
	h := httpHandler(p)
	for range 2 {
		r := httptest.NewRequest("GET", "/v1/stats", nil)
		r.RemoteAddr = ip + ":1"
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	if got := p.refusals.snapshot(); got[[2]string{"http", "anonymous_feeder"}] != 1 || got[[2]string{"http", "anonymous"}] != 0 {
		t.Errorf("refusals by tier: %v", got)
	}
}

// A request that charged the token's area budget and was then refused by the address's gives the token's
// charge back, however many requests arrive together.
func TestTokenAreaChargeRefunded(t *testing.T) {
	l := newLimiter("area", 3)
	l.check("k", 3)
	l.check("k", 3)
	l.refund("k")
	if l.spent("k", 2) || !l.spent("k", 1) {
		t.Error("a refund did not take back one request")
	}
	l.refund("k")
	l.refund("k") // never below nothing, and nothing for a key not seen
	l.refund("other")
	if ok, _ := l.check("k", 1); !ok {
		t.Error("refunds went below an empty window")
	}

	p := testPipeline(t)
	personalAreaLimit, tokenAreaLimit = newLimiter("area", 5), newLimiter("area", 50)
	defer func() {
		personalAreaLimit, tokenAreaLimit = newLimiter("area", personalAreaPerMinute), newLimiter("area", personalAreaPerMinute)
	}()
	ctx := context.WithValue(context.WithValue(context.Background(), mcpClaimsKey{}, &Claims{Sub: "ed25519:c", Role: "personal"}), mcpAddrKey{}, "192.0.2.60")
	var wg sync.WaitGroup
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.mcpCharge(ctx, mcpClaims(ctx), areaLimitFor)
		}()
	}
	wg.Wait()
	if tokenAreaLimit.spent("ed25519:c", 6) || !tokenAreaLimit.spent("ed25519:c", 5) {
		t.Error("40 calls together at an address that allows 5 did not leave the token charged for exactly 5")
	}
}
