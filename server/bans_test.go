package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeClock moves a ban table's time by hand.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }
func clockedTable(mode banMode) (*banTable, *fakeClock) {
	c := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	return &banTable{mode: mode, nowFunc: c.now}, c
}

var (
	anonWho = banWho{class: banAddress, addr: "203.0.113.5"}
)

// Each strike lengthens the penalty along the ladder and stays at the last step; a subject earns at most one
// strike a minute, and a quiet day forgives one strike.
func TestBanLadderAndDecay(t *testing.T) {
	b, clk := clockedTable(bansOn)
	for i, want := range []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 6 * time.Hour, 24 * time.Hour, 24 * time.Hour} {
		b.strike(anonWho, "test")
		b.strike(anonWho, "test") // the same minute: no second strike
		wait, key := b.hold(anonWho)
		if wait != want || key != "a:203.0.113.5" {
			t.Fatalf("strike %d: held %v by %q, want %v", i+1, wait, key, want)
		}
		clk.advance(time.Minute)
	}
	e := b.m["a:203.0.113.5"]
	if e.strikes != 6 {
		t.Fatalf("strikes = %d, want 6", e.strikes)
	}
	clk.advance(2*strikeDecay + time.Hour) // two quiet days past the 24-hour penalty's last strike
	if got := e.decayed(clk.now()); got != 4 {
		t.Errorf("after two quiet days: %d strikes, want 4", got)
	}
	b.strike(anonWho, "test")
	if wait, _ := b.hold(anonWho); wait != 24*time.Hour { // the fifth strike
		t.Errorf("strike after decay: held %v, want 24h", wait)
	}
	clk.advance(10 * strikeDecay)
	b.strike(anonWho, "test")
	if wait, _ := b.hold(anonWho); wait != time.Minute {
		t.Errorf("strike after the record has decayed: held %v, want 1m", wait)
	}
}

// "Well past" a limit is refusals equal to the limit inside a minute, and never fewer than strikeFloor, so a
// client that stops at its first 429, with a burst still in flight, is never struck.
func TestStrikeNeedsSendingWellPast(t *testing.T) {
	b, _ := clockedTable(bansOn)
	for range strikeFloor - 1 {
		b.refused(anonWho, lim("area", 3), 3, true)
	}
	if wait, _ := b.hold(anonWho); wait != 0 {
		t.Fatalf("held after %d refusals of a 3-a-minute limit", strikeFloor-1)
	}
	b.refused(anonWho, lim("area", 3), 3, true)
	if wait, _ := b.hold(anonWho); wait != time.Minute {
		t.Fatalf("not struck after %d refusals: %v", strikeFloor, wait)
	}

	b2, _ := clockedTable(bansOn)
	for range 119 {
		b2.refused(anonWho, lim("http", 120), 120, true)
	}
	if wait, _ := b2.hold(anonWho); wait != 0 {
		t.Fatal("struck short of the limit's own size in refusals")
	}
	b2.refused(anonWho, lim("http", 120), 120, true)
	if wait, _ := b2.hold(anonWho); wait == 0 {
		t.Fatal("not struck at the limit's own size in refusals")
	}
}

// Refusals spread so that no minute holds strikeAfter of them, as from a client that waits for Retry-After
// each time, never strike.
func TestRefusalsAcrossMinutesDoNotAdd(t *testing.T) {
	b, clk := clockedTable(bansOn)
	for range 50 {
		b.refused(anonWho, lim("area", 3), 3, true)
		clk.advance(7 * time.Second) // one refusal per window, as a client honoring Retry-After sees
		if wait, _ := b.hold(anonWho); wait != 0 {
			t.Fatal("struck a client that came back at most once a window")
		}
	}
}

// A client that waits out its penalty gets the one strike and no more. Requests held during a penalty never
// strike, however many: behind a shared address they are many clients'. One that keeps going past its limit
// once the penalty ends is struck again.
func TestHeldRequestsNeverStrike(t *testing.T) {
	b, clk := clockedTable(bansOn)
	b.strike(anonWho, "test")
	for range 10000 {
		b.hold(anonWho)
	}
	clk.advance(61 * time.Second)
	if wait, _ := b.hold(anonWho); wait != 0 {
		t.Fatal("still held after the penalty")
	}
	if e := b.m["a:203.0.113.5"]; e.strikes != 1 {
		t.Fatalf("held requests struck: %d strikes", e.strikes)
	}
	for range strikeFloor {
		b.refused(anonWho, lim("area", 3), 3, true)
	}
	if wait, _ := b.hold(anonWho); wait != 5*time.Minute {
		t.Errorf("going past the limit again after the penalty: held %v, want 5m", wait)
	}
}

// The anonymous and personal budgets share a name; their refusals are counted apart, so neither a mix of
// the two nor the order they come in moves the threshold.
func TestRefusalsCountedPerBudget(t *testing.T) {
	b, _ := clockedTable(bansOn)
	personal := banWho{class: banPersonal, addr: anonWho.addr, sub: "ed25519:p"}
	for range 59 {
		b.refused(personal, lim("area", 60), 60, true)
	}
	b.refused(anonWho, lim("area", 20), 20, true)
	if b.m["a:203.0.113.5"] != nil {
		t.Fatal("59 personal refusals and one anonymous struck the address at the anonymous threshold")
	}
	for range 19 {
		b.refused(anonWho, lim("area", 20), 20, true)
	}
	if b.m["a:203.0.113.5"] == nil {
		t.Error("20 anonymous refusals did not strike, after personal ones")
	}
}

// A personal token earns strikes for itself and for its address. An address penalty holds a token issued
// after it began, or one with strikes of its own, and passes a token held before it with none.
func TestPersonalTokenAndSharedAddress(t *testing.T) {
	b, clk := clockedTable(bansOn)
	before := clk.now().Add(-time.Hour).Unix()
	offender := banWho{class: banPersonal, addr: "198.51.100.9", sub: "ed25519:off", iat: before}
	neighbor := banWho{class: banPersonal, addr: "198.51.100.9", sub: "ed25519:nb", iat: before}
	for range strikeFloor {
		b.refused(offender, lim("area", 5), 5, true)
	}
	if b.m["t:ed25519:off"] == nil || b.m["a:198.51.100.9"] == nil {
		t.Fatalf("strikes: %v", b.list())
	}
	if wait, key := b.hold(offender); wait == 0 || key != "t:ed25519:off" {
		t.Errorf("offender: %v %q", wait, key)
	}
	if wait, _ := b.hold(neighbor); wait != 0 {
		t.Errorf("a neighbor's token from before the penalty is held: %v", wait)
	}
	fresh := neighbor
	fresh.sub, fresh.iat = "ed25519:new", clk.now().Unix()
	if wait, key := b.hold(fresh); wait == 0 || key != "a:198.51.100.9" {
		t.Errorf("a token issued during the address penalty passes: %v %q", wait, key)
	}
	if wait, _ := b.hold(banWho{class: banAddress, addr: "198.51.100.9"}); wait == 0 {
		t.Error("a tokenless neighbor passes the address penalty")
	}
	// The offender's token is held from any address.
	moved := offender
	moved.addr = "192.0.2.1"
	if wait, _ := b.hold(moved); wait == 0 {
		t.Error("the struck token passes from another address")
	}
	// Once the token's own penalty ends, its strike still keeps it inside the address penalty.
	b.lift("t:ed25519:off")
	b.strike(banWho{class: banToken, sub: "ed25519:off"}, "test")
	clk.advance(61 * time.Second)
	b.strike(banWho{class: banAddress, addr: "198.51.100.9"}, "test") // the address escalates to 5 minutes
	if wait, key := b.hold(offender); wait == 0 || key != "a:198.51.100.9" {
		t.Errorf("a token with strikes passes the address penalty: %v %q", wait, key)
	}
}

// Refusals by a limit that counts per address strike the address and the token that went past it; a
// neighbor refused once along the way is not struck. A limit that counts per token leaves the address alone.
func TestPersonalStrikeAttribution(t *testing.T) {
	b, _ := clockedTable(bansOn)
	offender := banWho{class: banPersonal, addr: "198.51.100.9", sub: "ed25519:off"}
	neighbor := banWho{class: banPersonal, addr: "198.51.100.9", sub: "ed25519:nb"}
	b.refused(neighbor, lim("area", 5), 5, true)
	for range strikeFloor - 1 {
		b.refused(offender, lim("area", 5), 5, true)
	}
	if b.m["t:ed25519:nb"] != nil {
		t.Error("the neighbor was struck")
	}
	if b.m["a:198.51.100.9"] == nil || b.m["t:ed25519:off"] != nil {
		t.Errorf("after the address's tenth refusal: %v", b.list())
	}

	b2, _ := clockedTable(bansOn)
	for range 20 {
		b2.refused(offender, lim("http", 5), 5, false)
	}
	if b2.m["a:198.51.100.9"] != nil || b2.m["t:ed25519:off"] == nil {
		t.Errorf("a per-token limit: %v", b2.list())
	}
}

// Feeder, partner and paid tokens, and personal tokens at the earned feeder tier, earn strikes for the token
// only, and an address penalty does not hold them.
func TestTokenOnlyClasses(t *testing.T) {
	for _, cl := range []*Claims{
		{Sub: "feed", Role: "feeder"},
		{Sub: "part", Role: "partner"},
		{Sub: "acct:x", Role: "partner"},
		{Sub: "ed25519:f", Role: "personal", Feeder: true, FeederOwn: true},
	} {
		who := whoAt("198.51.100.20", cl)
		if who.class != banToken {
			t.Errorf("%s/%s: class %v", cl.Role, cl.Sub, who.class)
			continue
		}
		b, _ := clockedTable(bansOn)
		b.strike(banWho{class: banAddress, addr: "198.51.100.20"}, "test")
		if wait, _ := b.hold(who); wait != 0 {
			t.Errorf("%s held by an address penalty", cl.Sub)
		}
		for range strikeFloor {
			b.refused(who, lim("http", 5), 5, true) // a per-address limit: the refusals may be its neighbors'
		}
		if b.m["t:"+cl.Sub] != nil {
			t.Errorf("%s struck by a per-address limit", cl.Sub)
		}
		for range strikeFloor {
			b.refused(who, lim("connect", 5), 5, false)
		}
		if b.m["t:"+cl.Sub] == nil {
			t.Errorf("%s not struck by its own limit", cl.Sub)
		}
		if e := b.m["a:198.51.100.20"]; e.strikes != 1 {
			t.Errorf("%s struck its address", cl.Sub)
		}
	}
}

// Admin, peer and node tokens, and the loopback health probe, are never struck or held. Through the proxy a
// loopback hop is the client's own and counts.
func TestExemptCallers(t *testing.T) {
	for _, c := range []struct {
		ip string
		cl *Claims
	}{
		{"127.0.0.1", nil},
		{"::1", nil},
		{"198.51.100.1", &Claims{Sub: "op", Role: "admin"}},
		{"198.51.100.1", &Claims{Sub: "hub", Role: "peer"}},
		{"198.51.100.1", &Claims{Sub: "web", Role: "partner", RPM: new(int)}}, // a service with its own request limit
	} {
		if who := whoAt(c.ip, c.cl); who.class != banExempt {
			t.Errorf("%s %v: class %v", c.ip, c.cl, who.class)
		}
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "127.0.0.1:5"
	r.Header.Set("X-Forwarded-For", "203.0.113.8")
	if who := whoOf(r, nil, nil); who.class != banAddress || who.addr != "203.0.113.8" {
		t.Errorf("proxied request: %+v", who)
	}
	b, _ := clockedTable(bansOn)
	b.strike(banWho{}, "test")
	b.refused(banWho{}, lim("http", 1), 1, true)
	if len(b.m) != 0 {
		t.Errorf("exempt caller struck: %v", b.list())
	}
}

// When widenAt /64s inside one /48 are under penalty at once, the /48 is penalized and holds a /64 inside it
// that has no strikes of its own.
func TestWidenToSlash48(t *testing.T) {
	b, _ := clockedTable(bansOn)
	in := func(i int) banWho {
		return banWho{class: banAddress, addr: addrKey(fmt.Sprintf("2001:db8:1:%x::1", i))}
	}
	for i := range widenAt - 1 {
		b.strike(in(i), "test")
	}
	if wait, _ := b.hold(in(100)); wait != 0 {
		t.Fatal("widened short of widenAt")
	}
	b.strike(in(widenAt), "test")
	if wait, key := b.hold(in(100)); wait == 0 || key != "w:2001:db8:1::/48" {
		t.Errorf("a clean /64 in the /48: %v %q", wait, key)
	}
	if wait, _ := b.hold(banWho{class: banAddress, addr: addrKey("2001:db8:2::1")}); wait != 0 {
		t.Error("a /64 outside the /48 is held")
	}
	if !b.lift(banKey("network", "2001:DB8:1::/48")) {
		t.Error("lift /48")
	}
	if wait, _ := b.hold(in(100)); wait != 0 {
		t.Error("held after the /48 was lifted")
	}
}

// Log mode records strikes and counts what it would hold, and holds nothing.
func TestBansLogMode(t *testing.T) {
	b, _ := clockedTable(bansLog)
	b.strike(anonWho, "test")
	if wait, _ := b.hold(anonWho); wait != 0 {
		t.Error("log mode held a request")
	}
	strikes, held := b.counters()
	if strikes[[2]string{"address", "test"}] != 1 || held[[2]string{"address", "log"}] != 1 {
		t.Errorf("log mode counters: %v %v", strikes, held)
	}
	off, _ := clockedTable(bansOff)
	off.strike(anonWho, "test")
	if len(off.m) != 0 {
		t.Error("off mode struck")
	}
}

// banPipeline is a pipeline with penalties enforced and limits small enough to reach.
func banPipeline(t *testing.T) *Pipeline {
	t.Helper()
	p := testPipeline(t)
	noAuth = false
	t.Cleanup(func() { noAuth = true })
	p.bans.mode = bansOn
	return p
}

func reqFrom(method, path, ip, tok string) *http.Request {
	r := httptest.NewRequest(method, path, nil)
	r.RemoteAddr = ip + ":40000"
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	return r
}

// A caller that keeps polling past its limit is struck, and then every request it makes, on every limited
// path, gets a 429 naming the penalty with Retry-After before the handler runs or the limit is counted.
func TestHeldOnEveryPath(t *testing.T) {
	p := banPipeline(t)
	anonAreaLimit = newLimiter("area", 2)
	t.Cleanup(func() { anonAreaLimit = newLimiter("area", anonAreaPerMinute) })
	h := httpHandler(p)
	const ip = "203.0.113.50"
	for range 2 + strikeFloor {
		h.ServeHTTP(httptest.NewRecorder(), reqFrom("GET", "/v1/vessels?bbox=59,10,60,11", ip, ""))
	}
	refusals := p.refusals.snapshot()
	for _, path := range []string{"/v1/vessels?bbox=59,10,60,11", "/v1/stats", "/v1/vessels/257000000", "/mcp", "/v1/vessels/tiles/1/0/0", "/v1/coverage/tiles/1/0/0", "/v1/stream", "/v1/stream?sse=1", "/v1/nmea", "/v0/stream"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, reqFrom("GET", path, ip, ""))
		if path == "/v0/stream" { // held after the handshake, once the token arrives
			continue
		}
		ra, _ := strconv.Atoi(w.Header().Get("Retry-After"))
		if w.Code != http.StatusTooManyRequests || ra < 50 || ra > 61 || !strings.Contains(w.Body.String(), "1-minute penalty") {
			t.Errorf("%s: %d Retry-After %q %q", path, w.Code, w.Header().Get("Retry-After"), w.Body.String())
		}
	}
	_, seed := newIssuerKey()
	t.Setenv("PERSONAL_ISSUER_KEY", "p:"+seed)
	keys := httptest.NewRequest("POST", "/v1/keys", strings.NewReader(newTestKey().body(mintRequest{TS: time.Now().Unix()})))
	keys.RemoteAddr = ip + ":40000"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, keys) // a new key
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "penalty") {
		t.Errorf("/v1/keys: %d %q", w.Code, w.Body.String())
	}
	if got := p.refusals.snapshot(); fmt.Sprint(got) != fmt.Sprint(refusals) {
		t.Errorf("held requests reached a limit: %v, was %v", got, refusals)
	}
	// Another address is untouched, and the loopback probe is never held.
	for _, other := range []string{"203.0.113.51", "127.0.0.1"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, reqFrom("GET", "/v1/stats", other, ""))
		if w.Code != 200 {
			t.Errorf("%s: %d", other, w.Code)
		}
	}
}

// A personal token held before its address was penalized keeps working at that address through HTTP; a
// token issued during the penalty does not.
func TestHeldPersonalTokensOverHTTP(t *testing.T) {
	p := banPipeline(t)
	kid, priv := testIssuer(t, p)
	const ip = "198.51.100.60"
	p.bans.strike(banWho{class: banAddress, addr: ip}, "test")
	old, _ := signToken(priv, personalClaims(kid, "ed25519:old", time.Now().Add(-time.Hour)))
	fresh, _ := signToken(priv, personalClaims(kid, "ed25519:fresh", time.Now().Add(time.Second)))
	feeder, _ := signToken(priv, Claims{Kid: kid, Sub: "feed", Role: "feeder"})
	h := httpHandler(p)
	for tok, want := range map[string]int{old: 200, fresh: 429, feeder: 200, "": 429} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, reqFrom("GET", "/v1/stats", ip, tok))
		if w.Code != want {
			t.Errorf("token %.20q: %d want %d", tok, w.Code, want)
		}
	}
}

// An address under penalty mints nothing, over either transport.
// A key that held a token before the address's penalty began, with no strikes of its own, renews during it,
// and its new token, issued inside the penalty, passes it through the renewed set; a new key, a key with
// strikes, or a key first given a token after the penalty began does not. Times are the server's own.
func TestRenewalDuringAddressPenalty(t *testing.T) {
	p := banPipeline(t)
	_, seed := newIssuerKey()
	t.Setenv("PERSONAL_ISSUER_KEY", "p:"+seed)
	const ip = "198.51.100.73"
	now := time.Now()
	old, struck, fresh := newTestKey(), newTestKey(), newTestKey()
	for _, k := range []testKey{old, struck, fresh} {
		if _, _, _, err := p.mintPersonal("198.51.100.74", "test", k.signReq(mintRequest{TS: now.Add(-2 * time.Minute).Unix()})); err != nil {
			t.Fatal(err)
		}
	}
	setFirst := func(k testKey, at int64) {
		p.names.mu.Lock()
		p.names.m[stationSource(k.sub())].SignedAt = at
		p.names.mu.Unlock()
	}
	setFirst(old, now.Add(-time.Hour).Unix())
	setFirst(struck, now.Add(-time.Hour).Unix())
	p.bans.strike(banWho{class: banAddress, addr: ip}, "test") // since = now, the real clock
	p.bans.strike(banWho{class: banToken, sub: struck.sub()}, "test")
	setFirst(fresh, now.Unix()+1) // first given a token after the penalty began, whatever ts it signed

	_, c, _, err := p.mintPersonal(ip, "test", old.signReq(mintRequest{TS: now.Unix()}))
	if err != nil {
		t.Fatalf("renewal of a key from before the penalty: %v", err)
	}
	if c.Iat < now.Unix() {
		t.Fatalf("the renewed token's iat %d is before the penalty", c.Iat)
	}
	if wait, _ := p.bans.hold(banWho{class: banPersonal, addr: ip, sub: c.Sub, iat: c.Iat}); wait != 0 {
		t.Errorf("the renewed token is held: %v", wait)
	}
	for name, k := range map[string]testKey{"a key with strikes": struck, "a key first given a token after the penalty": fresh, "a new key": newTestKey()} {
		if _, _, _, err := p.mintPersonal(ip, "test", k.signReq(mintRequest{TS: now.Unix()})); err == nil {
			t.Errorf("%s renewed", name)
		}
	}
}

// A held mint is refused before the mint limit is charged, over either transport, so held requests cannot
// use up a neighbor's room to renew.
func TestHeldMintNotChargedToTheMintLimit(t *testing.T) {
	p := banPipeline(t)
	_, seed := newIssuerKey()
	t.Setenv("PERSONAL_ISSUER_KEY", "p:"+seed)
	keysLimit = newLimiter("keys", 2)
	t.Cleanup(func() { keysLimit = newLimiter("keys", keysPerMinute) })
	const ip = "198.51.100.77"
	p.bans.strike(banWho{class: banAddress, addr: ip}, "test")
	h := httpHandler(p)
	for range 5 {
		r := httptest.NewRequest("POST", "/v1/keys", strings.NewReader(newTestKey().body(mintRequest{TS: time.Now().Unix()})))
		r.RemoteAddr = ip + ":1"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "new key") {
			t.Fatalf("held mint: %d %q", w.Code, w.Body.String())
		}
	}
	if ok, _ := keysLimit.check(addrKey(ip), keysLimit.max); !ok {
		t.Error("held mints were charged to the mint limit")
	}
}

// The renewed set takes only keys that held a token before the penalty in force now, with no strikes: not a
// key whose mint passed before a penalty began, nor every mint in log mode.
func TestRenewedChecksEligibility(t *testing.T) {
	b, clk := clockedTable(bansLog)
	ip := "198.51.100.76"
	b.strike(banWho{class: banAddress, addr: ip}, "test")
	since := clk.now().Unix()
	b.renewed(ip, "ed25519:new", since+1)
	b.renewed(ip, "ed25519:never", 0)
	b.strike(banWho{class: banToken, sub: "ed25519:struck"}, "test")
	b.renewed(ip, "ed25519:struck", since-100)
	b.renewed(ip, "ed25519:old", since-100)
	if got := b.m["a:"+ip].renewed; len(got) != 1 || !got["ed25519:old"] {
		t.Errorf("renewed = %v, want only ed25519:old", got)
	}
}

// A /v0/stream reconnect loop is refused by the connect limit but strikes no one: every /v0 caller has a
// token, and most tokens pass an address penalty that would hold their tokenless neighbors.
func TestV0ConnectLoopDoesNotStrikeTheAddress(t *testing.T) {
	p := banPipeline(t)
	wsConnectLimit = newLimiter("connect", 1)
	t.Cleanup(func() { wsConnectLimit = newLimiter("connect", connectsPerMinute) })
	h := httpHandler(p)
	for range 1 + 3*strikeFloor {
		h.ServeHTTP(httptest.NewRecorder(), reqFrom("GET", "/v0/stream", "203.0.113.95", ""))
	}
	if strikes, _ := p.bans.counters(); len(strikes) != 0 {
		t.Errorf("strikes: %v", strikes)
	}
}

// A personal token lifted to the feeder tier by its network's UDP stations is still a personal token here:
// its strikes go to the address too. Only a token whose own stations feed is struck as the token alone.
func TestNetworkLiftedFeederStaysPersonal(t *testing.T) {
	p := testPipeline(t)
	const ip = "192.0.2.78"
	for range feederMinEvents24h {
		p.stations.event(&Event{Station: udpStation(ip), Source: udpStation(ip), Time: time.Now(), MMSI: 1})
	}
	p.stations.noteNet(netKey(ip), udpStation(ip))
	c := personalClaims("k", "ed25519:lifted", time.Now())
	e := p.effective(&c, ip)
	if !e.Feeder || e.FeederOwn {
		t.Fatalf("network lift: Feeder %v FeederOwn %v", e.Feeder, e.FeederOwn)
	}
	if who := whoAt(ip, e); who.class != banPersonal {
		t.Errorf("network-lifted token: class %v, want personal", who.class)
	}
	own := personalClaims("k", "ed25519:own", time.Now())
	for range feederMinEvents24h {
		p.stations.event(&Event{Station: stationSource(own.Sub), Source: stationSource(own.Sub), Time: time.Now(), MMSI: 2})
	}
	if e := p.effective(&own, "192.0.2.200"); !e.FeederOwn || whoAt("192.0.2.200", e).class != banToken {
		t.Errorf("own-station feeder: FeederOwn %v", e.FeederOwn)
	}
}

func TestPenalizedAddressCannotMint(t *testing.T) {
	p := banPipeline(t)
	_, seed := newIssuerKey()
	t.Setenv("PERSONAL_ISSUER_KEY", "p:"+seed)
	const ip = "198.51.100.70"
	p.bans.strike(banWho{class: banAddress, addr: ip}, "test")
	k := newTestKey()
	_, _, _, err := p.mintPersonal(ip, "test", k.signReq(mintRequest{TS: time.Now().Unix()}))
	me, ok := err.(*mintError)
	if !ok || me.status != http.StatusTooManyRequests || me.retry <= 0 {
		t.Fatalf("mint from a penalized address: %v", err)
	}
	if _, _, _, err := p.mintPersonal("198.51.100.71", "test", k.signReq(mintRequest{TS: time.Now().Unix()})); err != nil {
		t.Errorf("mint from another address: %v", err)
	}
}

// Keeping on past the connect limit is a tight reconnect loop, and it strikes the caller.
func TestReconnectLoopStrikes(t *testing.T) {
	p := banPipeline(t)
	anonConnectLimit = newLimiter("connect", 2)
	t.Cleanup(func() { anonConnectLimit = newLimiter("connect", anonConnectsPerMinute) })
	h := httpHandler(p)
	const ip = "203.0.113.80"
	for range 2 + strikeFloor {
		h.ServeHTTP(httptest.NewRecorder(), reqFrom("GET", "/v1/stream?sse=1", ip, ""))
	}
	if strikes, _ := p.bans.counters(); strikes[[2]string{"address", "connect"}] != 1 {
		t.Errorf("strikes: %v", strikes)
	}
}

// An MCP tool call refused by the area budget counts toward a strike like the same refusal over HTTP.
func TestMCPChargeStrikes(t *testing.T) {
	p := banPipeline(t)
	anonAreaLimit = newLimiter("area", 1)
	t.Cleanup(func() { anonAreaLimit = newLimiter("area", anonAreaPerMinute) })
	who := banWho{class: banAddress, addr: "203.0.113.90"}
	ctx := context.WithValue(context.WithValue(context.Background(), mcpAddrKey{}, who.addr), callerKey{}, who)
	for range 1 + strikeFloor {
		p.mcpCharge(ctx, mcpClaims(ctx), areaLimitFor)
	}
	if wait, _ := p.bans.hold(who); wait == 0 {
		t.Error("not struck")
	}
}

// MQTT CONNECT is held by the penalty of the token it names.
func TestMQTTConnectHeld(t *testing.T) {
	p := banPipeline(t)
	kid, priv := testIssuer(t, p)
	tok, _ := signToken(priv, Claims{Kid: kid, Sub: "feed", Role: "feeder"})
	p.bans.strike(banWho{class: banToken, sub: "feed"}, "test")
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{"X-Forwarded-For": {"198.51.100.40"}} // through the proxy, not the loopback probe
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream", &websocket.DialOptions{Subprotocols: []string{"mqtt"}, HTTPHeader: hdr})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	nc := websocket.NetConn(ctx, c, websocket.MessageBinary)
	m := &mqttClient{t: t, nc: nc, br: bufio.NewReader(nc), ws: c}
	m.send(mqttConnect, 0, connectPacket("x", tok))
	if pk := m.expect(mqttConnack); pk.body[1] != mqttUnavailable {
		t.Errorf("connack %d, want %d", pk.body[1], mqttUnavailable)
	}
}

// An admin token lists the subjects with strikes and lifts one without a restart; nothing else may.
func TestAdminBans(t *testing.T) {
	p := banPipeline(t)
	kid, priv := testIssuer(t, p)
	admin, _ := signToken(priv, Claims{Kid: kid, Sub: "op", Role: "admin"})
	partner, _ := signToken(priv, Claims{Kid: kid, Sub: "part", Role: "partner"})
	p.bans.strike(banWho{class: banAddress, addr: "203.0.113.99"}, "test")
	h := httpHandler(p)

	w := httptest.NewRecorder()
	h.ServeHTTP(w, reqFrom("GET", "/v1/admin/bans", "198.51.100.1", partner))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("partner: %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, reqFrom("GET", "/v1/admin/bans", "198.51.100.1", admin))
	var out struct {
		Mode     string
		Subjects []banRow
	}
	json.NewDecoder(w.Body).Decode(&out)
	if out.Mode != "on" || len(out.Subjects) != 1 || out.Subjects[0].Subject != "203.0.113.99" || !out.Subjects[0].Held {
		t.Fatalf("list: %d %+v", w.Code, out)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, reqFrom("DELETE", "/v1/admin/bans?kind=token&subject=203.0.113.99", "198.51.100.1", admin))
	if w.Code != http.StatusNotFound {
		t.Errorf("lifting a token named like the penalized address: %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, reqFrom("DELETE", "/v1/admin/bans?subject=203.0.113.99", "198.51.100.1", admin))
	if w.Code != http.StatusBadRequest {
		t.Errorf("lift without a kind: %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, reqFrom("DELETE", "/v1/admin/bans?kind=address&subject=203.0.113.99", "198.51.100.1", admin))
	if w.Code != http.StatusNoContent {
		t.Errorf("lift: %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, reqFrom("GET", "/v1/stats", "203.0.113.99", ""))
	if w.Code != 200 {
		t.Errorf("after lift: %d", w.Code)
	}
}

func TestBanMetrics(t *testing.T) {
	p := banPipeline(t)
	p.bans.strike(banWho{class: banAddress, addr: "203.0.113.7"}, "area")
	p.bans.hold(banWho{class: banAddress, addr: "203.0.113.7"})
	w := httptest.NewRecorder()
	p.serveMetrics(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, want := range []string{
		`aiscast_ban_strikes_total{subject="address",reason="area"} 1`,
		`aiscast_ban_held_total{subject="address",mode="on"} 1`,
		`aiscast_ban_penalized{subject="address"} 1`,
		`aiscast_ban_enforced 1`,
	} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("missing %s", want)
		}
	}
}

// /v0/stream learns the token after the handshake, and holds a penalized one there.
func TestV0HeldAfterHandshake(t *testing.T) {
	p := banPipeline(t)
	kid, priv := testIssuer(t, p)
	tok, _ := signToken(priv, Claims{Kid: kid, Sub: "part", Role: "partner"})
	p.bans.strike(banWho{class: banToken, sub: "part"}, "test")
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{"X-Forwarded-For": {"198.51.100.41"}}
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v0/stream", &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	c.Write(ctx, websocket.MessageText, []byte(`{"APIKey":"`+tok+`","BoundingBoxes":[[[59,10],[60,11]]]}`))
	_, msg, err := c.Read(ctx)
	if err != nil || !strings.Contains(string(msg), "penalty") {
		t.Errorf("v0 subscribe with a penalized token: %s %v", msg, err)
	}
	_, _, err = c.Read(ctx)
	if ce := websocket.CloseStatus(err); ce != websocket.StatusPolicyViolation { // a reason past 123 bytes would close with 1011
		t.Errorf("close status %v (%v), want policy violation", ce, err)
	}
}

// banKey tells the kinds apart and reads a subject in any form an admin might type.
func TestBanKey(t *testing.T) {
	for _, c := range [][3]string{
		{"address", "203.0.113.9", "a:203.0.113.9"},
		{"address", "2001:DB8:1:2::5", "a:2001:db8:1:2::/64"},
		{"address", "2001:db8:1:2::/64", "a:2001:db8:1:2::/64"},
		{"network", "2001:DB8:1::/48", "w:2001:db8:1::/48"},
		{"token", "203.0.113.9", "t:203.0.113.9"},
		{"network", "2001:db8:1:2::/64", ""},
		{"address", "203.0.113.0/24", ""},
		{"", "203.0.113.9", ""},
	} {
		if got := banKey(c[0], c[1]); got != c[2] {
			t.Errorf("banKey(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

// /v1/keys counts a held request once, in log mode as in on.
func TestKeysHeldCountedOnce(t *testing.T) {
	p := banPipeline(t)
	p.bans.mode = bansLog
	_, seed := newIssuerKey()
	t.Setenv("PERSONAL_ISSUER_KEY", "p:"+seed)
	const ip = "198.51.100.72"
	p.bans.strike(banWho{class: banAddress, addr: ip}, "test")
	k := newTestKey()
	r := httptest.NewRequest("POST", "/v1/keys", strings.NewReader(k.body(mintRequest{TS: time.Now().Unix()})))
	r.RemoteAddr = ip + ":1"
	w := httptest.NewRecorder()
	httpHandler(p).ServeHTTP(w, r)
	if _, held := p.bans.counters(); w.Code != 200 || held[[2]string{"address", "log"}] != 1 {
		t.Errorf("log mode mint: %d, held %v", w.Code, held)
	}
}

// testLimiters gives each name and max one limiter, so repeated refusals in a test count together.
var testLimiters = map[string]*limiter{}

func lim(name string, max int) *limiter {
	k := fmt.Sprint(name, max)
	if testLimiters[k] == nil {
		testLimiters[k] = newLimiter(name, max)
	}
	return testLimiters[k]
}

// A subject under penalty gains no strikes from refusals: /v0/stream counts its connects before it knows the
// token, and a personal token the address penalty passes still counts against its address's budgets.
func TestNoStrikesWhilePenalized(t *testing.T) {
	b, _ := clockedTable(bansOn)
	b.strike(anonWho, "test")
	for range 100 {
		b.refused(anonWho, lim("connect", 20), 20, true)
	}
	if e := b.m["a:203.0.113.5"]; e.strikes != 1 {
		t.Errorf("refusals during a penalty struck: %d strikes", e.strikes)
	}
}

// Two limiters that share a name and a max count their refusals apart.
func TestRefusalsCountedPerLimiter(t *testing.T) {
	b, _ := clockedTable(bansOn)
	v0, v1 := newLimiter("connect", 30), newLimiter("connect", 30)
	for range 15 {
		b.refused(anonWho, v0, 30, true)
		b.refused(anonWho, v1, 30, true)
	}
	if b.m["a:203.0.113.5"] != nil {
		t.Error("15 refusals from each of two limiters struck at a threshold of 30")
	}
}

// A /64 held by its /48's penalty gains no strikes, so its refusals cannot push the /48 further.
func TestNoStrikesWhileHeldBySlash48(t *testing.T) {
	b, _ := clockedTable(bansOn)
	in := func(i int) banWho {
		return banWho{class: banAddress, addr: addrKey(fmt.Sprintf("2001:db8:1:%x::1", i))}
	}
	for i := range widenAt {
		b.strike(in(i), "test")
	}
	clean := in(100)
	for range 100 {
		b.refused(clean, lim("connect", 20), 20, true)
	}
	if b.m["a:"+clean.addr] != nil || b.m["w:2001:db8:1::/48"].strikes != 1 {
		t.Errorf("refusals under the /48's penalty struck: %v", b.list())
	}
}

// Strikes, penalties and renewals survive a save and load; subjects that ran their course while the server
// was down are dropped, and the /48 widening map is rebuilt.
func TestBanStateSurvivesRestart(t *testing.T) {
	b, clk := clockedTable(bansOn)
	path := filepath.Join(t.TempDir(), "bans.json")
	b.strike(banWho{class: banAddress, addr: "198.51.100.80"}, "test")
	clk.advance(2 * time.Minute)
	b.strike(banWho{class: banAddress, addr: "198.51.100.80"}, "test") // strike 2: 5 minutes
	b.strike(banWho{class: banToken, sub: "ed25519:gone"}, "test")     // strike 1: 1 minute, decays in a day
	b.renewed("198.51.100.80", "ed25519:neighbor", 1)
	for i := range widenAt - 1 {
		b.strike(banWho{class: banAddress, addr: addrKey(fmt.Sprintf("2001:db8:5:%x::1", i))}, "test")
	}
	if err := b.save(path, false); err != nil {
		t.Fatal(err)
	}

	r, rclk := clockedTable(bansOn)
	rclk.t = clk.t.Add(30 * time.Second) // the server was down 30 seconds
	if n, err := r.load(path); err != nil || n != 2+widenAt-1 {
		t.Fatalf("load: %d %v", n, err)
	}
	if wait, key := r.hold(banWho{class: banAddress, addr: "198.51.100.80"}); key != "a:198.51.100.80" || wait != 4*time.Minute+30*time.Second {
		t.Errorf("restored address penalty: %v %q, want 4m30s left", wait, key)
	}
	if e := r.m["a:198.51.100.80"]; e.strikes != 2 || !e.renewed["ed25519:neighbor"] {
		t.Errorf("restored entry: %+v", e)
	}
	if wait, _ := r.hold(banWho{class: banToken, sub: "ed25519:gone"}); wait != 30*time.Second {
		t.Errorf("token penalty: %v, want 30s left", wait)
	}
	r.strike(banWho{class: banAddress, addr: addrKey("2001:db8:5:ff::1")}, "test") // the widenAt-th /64 in the /48
	if wait, key := r.hold(banWho{class: banAddress, addr: addrKey("2001:db8:5:1234::1")}); wait == 0 || !strings.HasPrefix(key, "w:") {
		t.Errorf("the /48 did not widen across a restart: %v %q", wait, key)
	}

	rclk.advance(time.Minute)
	if wait, _ := r.hold(banWho{class: banToken, sub: "ed25519:gone"}); wait != 0 {
		t.Errorf("a penalty that ended still holds: %v", wait)
	}
	rclk.advance(3 * strikeDecay) // every strike decays
	if err := r.save(path, true); err != nil {
		t.Fatal(err)
	}
	f, _ := clockedTable(bansOn)
	f.nowFunc = rclk.now
	if n, err := f.load(path); err != nil || n != 0 {
		t.Errorf("decayed subjects were saved: %d %v", n, err)
	}
}

// save writes only when something changed, and a lift is a change, so a lifted penalty stays lifted.
func TestBanStateSavesChangesAndLifts(t *testing.T) {
	b, _ := clockedTable(bansOn)
	path := filepath.Join(t.TempDir(), "bans.json")
	if err := b.save(path, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("an unchanged table was written: %v", err)
	}
	b.strike(banWho{class: banAddress, addr: "198.51.100.81"}, "test")
	if err := b.save(path, false); err != nil {
		t.Fatal(err)
	}
	b.lift("a:198.51.100.81")
	if err := b.save(path, false); err != nil {
		t.Fatal(err)
	}
	r, _ := clockedTable(bansOn)
	if n, err := r.load(path); err != nil || n != 0 {
		t.Errorf("a lifted penalty came back: %d %v", n, err)
	}
}

// A file that does not parse, or holds keys and entries the table does not make, restores nothing harmful.
func TestBanStateBadFile(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.json")
	os.WriteFile(bad, []byte("{not json"), 0o644)
	b, _ := clockedTable(bansOn)
	if _, err := b.load(bad); err == nil {
		t.Error("a corrupt file loaded")
	}
	odd := filepath.Join(dir, "odd.json")
	until := time.Now().Add(time.Hour).Format(time.RFC3339)
	os.WriteFile(odd, []byte(`{"subjects":{"x:1":{"strikes":1,"until":"`+until+`"},"a:":{"strikes":1,"until":"`+until+`"},"a:198.51.100.82":{"strikes":0,"until":"`+until+`"}}}`), 0o644)
	if n, err := b.load(odd); err != nil || n != 0 || b.n.Load() != 0 {
		t.Errorf("odd entries restored: %d %v", n, err)
	}
}

// A table saved in log mode restores nothing into one that holds, so switching on starts clean; it does
// restore into another log-mode run.
func TestBanStateLogModeDoesNotCarryIntoOn(t *testing.T) {
	b, clk := clockedTable(bansLog)
	path := filepath.Join(t.TempDir(), "bans.json")
	b.strike(banWho{class: banAddress, addr: "198.51.100.83"}, "test")
	if err := b.save(path, true); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("state file mode: %v %v", fi.Mode(), err)
	}
	on, _ := clockedTable(bansOn)
	on.nowFunc = clk.now
	if n, err := on.load(path); err != nil || n != 0 {
		t.Errorf("log-mode state restored under on: %d %v", n, err)
	}
	log, _ := clockedTable(bansLog)
	log.nowFunc = clk.now
	if n, err := log.load(path); err != nil || n != 1 {
		t.Errorf("log-mode state under log: %d %v", n, err)
	}
}

// An entry stamped later than now, saved by a clock that ran ahead, is dropped rather than held past the
// ladder with strikes that grow as they decay.
func TestBanStateClockAhead(t *testing.T) {
	b, clk := clockedTable(bansOn)
	path := filepath.Join(t.TempDir(), "bans.json")
	b.strike(banWho{class: banAddress, addr: "198.51.100.84"}, "test")
	if err := b.save(path, true); err != nil {
		t.Fatal(err)
	}
	r, rclk := clockedTable(bansOn)
	rclk.t = clk.t.Add(-49 * time.Hour)
	if n, err := r.load(path); err != nil || n != 0 {
		t.Errorf("a future entry restored: %d %v", n, err)
	}
}

// Saves run one at a time, and the last to finish holds the latest table.
func TestBanStateConcurrentSaves(t *testing.T) {
	b, _ := clockedTable(bansOn)
	path := filepath.Join(t.TempDir(), "bans.json")
	b.strike(banWho{class: banAddress, addr: "198.51.100.85"}, "test")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i == 10 {
				b.lift("a:198.51.100.85")
			}
			if err := b.save(path, true); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	r, _ := clockedTable(bansOn)
	if n, err := r.load(path); err != nil || n != 0 {
		t.Errorf("after concurrent saves and a lift: %d %v", n, err)
	}
}

// A personal token that floods area queries from one address strikes the address as well as itself, so minting
// another token does not shed the penalty. One that is past its own budget only because it roams strikes
// itself alone, even when its subject reads like the address it is at.
func TestTokenAreaBudgetStrikes(t *testing.T) {
	p := banPipeline(t)
	personalAreaLimit, tokenAreaLimit = newLimiter("area", 2), newLimiter("area", 2)
	t.Cleanup(func() {
		personalAreaLimit, tokenAreaLimit = newLimiter("area", personalAreaPerMinute), newLimiter("area", personalAreaPerMinute)
	})
	kid, priv := testIssuer(t, p)
	h := httpHandler(p)
	const area = "/v1/vessels?bbox=49,0,50,1"
	struck := func(k string) bool {
		p.bans.mu.Lock()
		defer p.bans.mu.Unlock()
		return p.bans.m[k] != nil && p.bans.m[k].strikes > 0
	}

	flood, _ := signToken(priv, personalClaims(kid, "ed25519:flood", time.Now()))
	for range 2 + strikeAfter(2) {
		h.ServeHTTP(httptest.NewRecorder(), reqFrom("GET", area, "198.51.100.40", flood))
	}
	if !struck("a:198.51.100.40") || !struck("t:ed25519:flood") {
		t.Errorf("one token flooding from one address: %v", p.bans.list())
	}

	// over MCP the same flood is the address's too
	ctx := context.WithValue(context.WithValue(context.Background(), mcpClaimsKey{}, &Claims{Sub: "ed25519:mcp", Role: "personal"}), mcpAddrKey{}, "198.51.100.41")
	ctx = context.WithValue(ctx, callerKey{}, banWho{class: banPersonal, addr: "198.51.100.41", sub: "ed25519:mcp"})
	for range 2 + strikeAfter(2) {
		p.mcpCharge(ctx, mcpClaims(ctx), areaLimitFor)
	}
	if !struck("a:198.51.100.41") || !struck("t:ed25519:mcp") {
		t.Errorf("one token flooding over MCP from one address: %v", p.bans.list())
	}

	// a token spends its budget at one address, then asks from another whose name is its subject
	roam, _ := signToken(priv, Claims{Kid: kid, Sub: "198.51.100.43", Role: "personal", Exp: time.Now().Add(time.Hour).Unix()})
	for range 2 {
		h.ServeHTTP(httptest.NewRecorder(), reqFrom("GET", area, "198.51.100.42", roam))
	}
	for range strikeAfter(2) {
		h.ServeHTTP(httptest.NewRecorder(), reqFrom("GET", area, "198.51.100.43", roam))
	}
	if struck("a:198.51.100.43") || struck("a:198.51.100.42") || !struck("t:198.51.100.43") {
		t.Errorf("a roaming token past its own budget: %v", p.bans.list())
	}
}
