package main

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// oldTrackPipeline is a pipeline whose feed is configured, with ClickHouse holding a position 3 hours old and one 20
// days old for each of n vessels, from 257000001 up.
func oldTrackPipeline(t *testing.T, n int) (*Pipeline, string, ed25519.PrivateKey) {
	t.Helper()
	p, ch := trackPipeline(t)
	noAuth = false
	t.Cleanup(func() { noAuth = true })
	kid, key := testIssuer(t, p)
	p.auth.entitlements = &entitlementCache{}
	p.auth.entitlements.polling.Store(true)
	v := newVessel()
	v.Lat, v.Lon = 59.9, 10.7
	var points []trackPoint
	for i := range n {
		for _, age := range []time.Duration{20 * 24 * time.Hour, 3 * time.Hour} {
			points = append(points, newTrackPoint(257000001+uint32(i), time.Now().Add(-age).Truncate(time.Second), v, "aishub"))
		}
	}
	if err := ch.insert(context.Background(), "", points); err != nil {
		t.Fatal(err)
	}
	return p, kid, key
}

// memberFeed is a feed with one account, ownerA, that holds keys and has no plan.
func memberFeed(keys ...string) string {
	return fmt.Sprintf(`{"complete":true,"subs":{},"accounts":{%q:{"keys":["%s"],"udp":[]}}}`, ownerA, strings.Join(keys, `","`))
}

// askTrack requests a vessel's track from age ago to now, with tok unless it is "", from the address ip.
func askTrack(p *Pipeline, tok, ip, vessel string, age time.Duration) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/v1/vessels/"+vessel+"/track?from="+time.Now().Add(-age).UTC().Format(time.RFC3339), nil)
	r.RemoteAddr = ip + ":1234"
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	w := httptest.NewRecorder()
	httpHandler(p).ServeHTTP(w, r)
	return w
}

func TestOldTracksNeedAnAccount(t *testing.T) {
	const week, ip = 7 * 24 * time.Hour, "192.0.2.1"
	p, kid, key := oldTrackPipeline(t, 1)
	member := signedToken(t, key, personalClaims(kid, "ed25519:member", time.Now()))
	stranger := signedToken(t, key, personalClaims(kid, "ed25519:stranger", time.Now()))
	partner := signedToken(t, key, Claims{Kid: kid, Sub: "partner", Role: "partner"})
	check := func(who, tok string, age time.Duration, want int) {
		t.Helper()
		if w := askTrack(p, tok, ip, "257000001", age); w.Code != want {
			t.Errorf("%s, %v back: %d, want %d: %s", who, age, w.Code, want, w.Body)
		}
	}

	setFeed(t, p, memberFeed("ed25519:member"), time.Now())
	for who, tok := range map[string]string{"no token": "", "a token in no account": stranger} {
		check(who, tok, week, 200)
		check(who, tok, week+30*time.Minute, 200) // its clock runs behind
		check(who, tok, week+2*time.Hour, 403)
	}
	check("a member", member, 30*24*time.Hour, 200)
	check("a partner", partner, 30*24*time.Hour, 200)
	if body := askTrack(p, stranger, ip, "257000001", 30*24*time.Hour).Body.String(); !strings.Contains(body, accountURL) {
		t.Errorf("the refusal does not say where to sign in: %s", body)
	}
	// An old range that leaves from out starts a day before its end.
	if w := get(t, p, "/v1/vessels/257000001/track?to="+time.Now().Add(-10*24*time.Hour).UTC().Format(time.RFC3339)); w.Code != 403 {
		t.Errorf("an old to without from: %d", w.Code)
	}

	// Over MCP the same caller gets the same answer.
	from := time.Now().Add(-30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	for sub, refused := range map[string]bool{"ed25519:member": false, "ed25519:stranger": true} {
		c := personalClaims(kid, sub, time.Now())
		ctx := context.WithValue(context.Background(), mcpClaimsKey{}, p.effective(&c, ip))
		var out mcpTrack
		msg := mcpCall(t, mcpClientCtx(t, p, ctx), "get_vessel_track", map[string]any{"mmsi": 257000001, "from": from}, &out)
		if refused != strings.Contains(msg, accountURL) || refused != (msg != "") {
			t.Errorf("MCP, %s: %q", sub, msg)
		}
	}

	// A plan and the feeder tier reach everything.
	setFeed(t, p, fleetFeed(3, "ed25519:stranger"), time.Now())
	check("a plan", stranger, 30*24*time.Hour, 200)
	setFeed(t, p, memberFeed("ed25519:member"), time.Now())
	credit(p, "ed25519:feeder")
	credit(p, "ed25519:feeder")
	check("a feeder", signedToken(t, key, personalClaims(kid, "ed25519:feeder", time.Now())), 30*24*time.Hour, 200)
}

// The rule refuses only a token the feed can say is in no account.
func TestOldTracksWithoutAFreshFeed(t *testing.T) {
	const month, ip = 30 * 24 * time.Hour, "192.0.2.1"
	p, kid, key := oldTrackPipeline(t, 1)
	member := signedToken(t, key, personalClaims(kid, "ed25519:member", time.Now()))
	stranger := signedToken(t, key, personalClaims(kid, "ed25519:stranger", time.Now()))
	check := func(when string, wantStranger int) {
		t.Helper()
		// more requests from one address than a minute's older history allows
		historyLimit, tokenHistoryLimit = newLimiter("history", historyPerMinute), newLimiter("history", historyPerMinute)
		if w := askTrack(p, member, ip, "257000001", month); w.Code != 200 {
			t.Errorf("%s, a member: %d %s", when, w.Code, w.Body)
		}
		if w := askTrack(p, stranger, ip, "257000001", month); w.Code != wantStranger {
			t.Errorf("%s, a token in no account: %d, want %d", when, w.Code, wantStranger)
		}
		if w := askTrack(p, "", ip, "257000001", month); w.Code != 403 {
			t.Errorf("%s, no token: %d, want 403", when, w.Code)
		}
	}
	check("before the first feed", 200)
	setFeed(t, p, `{"complete":true,"subs":{}}`, time.Now())
	check("a feed without accounts", 200)
	setFeed(t, p, memberFeed("ed25519:member"), time.Now())
	check("a fresh feed", 403)
	setFeed(t, p, memberFeed("ed25519:member"), time.Now().Add(-60*24*time.Hour))
	check("a stale feed", 200)

	// A server that polls no feed, for want of one or because its settings are invalid, has no accounts to ask for.
	p.auth.entitlements = &entitlementCache{}
	historyLimit = newLimiter("history", historyPerMinute)
	if w := askTrack(p, "", ip, "257000001", month); w.Code != 200 {
		t.Errorf("no feed polled: %d %s", w.Code, w.Body)
	}
	p.auth.entitlements = nil
	if w := askTrack(p, "", ip, "257000001", month); w.Code != 200 {
		t.Errorf("no feed configured: %d %s", w.Code, w.Body)
	}
}
