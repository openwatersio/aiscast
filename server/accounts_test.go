package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const (
	ownerA = "11111111-1111-4111-8111-111111111111"
	ownerB = "22222222-2222-4222-8222-222222222222"
)

// accountPipeline is a pipeline with an issuer for test tokens and an entitlement cache, as a server whose feed is
// configured has.
func accountPipeline(t *testing.T) (*Pipeline, string, ed25519.PrivateKey) {
	t.Helper()
	p := testPipeline(t)
	noAuth = false
	t.Cleanup(func() { noAuth = true })
	kid, key := testIssuer(t, p)
	p.auth.entitlements = &entitlementCache{}
	return p, kid, key
}

// setFeed parses body as a feed fetched at fetched and makes it current.
func setFeed(t *testing.T, p *Pipeline, body string, fetched time.Time) {
	t.Helper()
	s, err := parseEntitlementFeed([]byte(body))
	if err != nil {
		t.Fatalf("feed refused: %v", err)
	}
	s.fetched, s.validUntil = fetched, fetched.Add(entitlementMaxStaleness)
	p.auth.entitlements.snapshot.Store(s)
}

func until() int64 { return time.Now().Add(time.Hour).Unix() }

// fleetFeed is a feed with one account, ownerA, holding keys and a Fleet plan: MMSIs only, 500 of them.
func fleetFeed(conns int, keys ...string) string {
	k, _ := json.Marshal(keys)
	return fmt.Sprintf(`{"complete":true,"subs":{},"accounts":{%q:{"keys":%s,"udp":["udp:0123456789ab"],"plan":{"conns":%d,"area":-1,"mmsis":500,"access_until":%d}}}}`,
		ownerA, k, conns, until())
}

// credit gives the account's stations feederMinEvents24h new messages between them: half from a key's station
// and half from the account's UDP station.
func credit(p *Pipeline, sub string) {
	now := time.Now()
	for i := range feederMinEvents24h {
		id := stationSource(sub)
		if i%2 == 1 {
			id = "udp:0123456789ab"
		}
		p.stations.event(&Event{Station: id, Source: id, Time: now.Add(-time.Duration(i) * time.Second), MMSI: 1})
	}
}

func signedToken(t *testing.T, key ed25519.PrivateKey, c Claims) string {
	t.Helper()
	tok, err := signToken(key, c)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestEntitlementFeedFormats(t *testing.T) {
	u := until()
	t.Run("a feed with only subscriptions", func(t *testing.T) {
		s, err := parseEntitlementFeed([]byte(fmt.Sprintf(`{"complete":true,"subs":{"acct:a":{"conns":5,"area":-1,"mmsis":500,"access_until":%d}}}`, u)))
		if err != nil || s.entries["acct:a"].MMSIs != 500 || len(s.accounts) != 0 || len(s.revoked) != 0 {
			t.Fatalf("%+v %v", s, err)
		}
	})
	t.Run("fields the server does not know", func(t *testing.T) {
		body := fmt.Sprintf(`{"complete":true,"apps":{"x":1},"subs":{"acct:a":{"conns":5,"area":-1,"mmsis":500,"access_until":%d,"rate":9},"acct:short":{"conns":5,"area":-1,"access_until":%d}},
			"accounts":{%q:{"keys":["ed25519:k1","acct:a"],"udp":["udp:0123456789ab"],"credits":7,"plan":{"conns":10,"area":2500,"mmsis":2000,"access_until":%d,"tier":"region"}}},"revoked":["ed25519:gone"]}`,
			u, u, ownerA, u)
		s, err := parseEntitlementFeed([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := s.entries["acct:a"]; !ok {
			t.Error("a subscription with an extra field was skipped")
		}
		if _, ok := s.entries["acct:short"]; ok {
			t.Error("a subscription missing a limit was kept")
		}
		a := s.owners["ed25519:k1"]
		if a == nil || a != s.owners["acct:a"] || a.plan == nil || a.plan.Area != 2500 || len(a.udp) != 1 {
			t.Fatalf("account: %+v", a)
		}
		if !s.revoked["ed25519:gone"] {
			t.Error("revocation missing")
		}
	})
	t.Run("a known field of the wrong type refuses the feed", func(t *testing.T) {
		for _, body := range []string{
			`{"complete":true,"subs":{},"accounts":[]}`,
			`{"complete":true,"subs":{},"accounts":null}`,
			`{"complete":true,"subs":{},"revoked":{}}`,
			`{"complete":true,"subs":{},"revoked":null}`,
			`{"complete":true,"subs":{},"accounts":{},"accounts":{}}`,
			`{"complete":true}`,
		} {
			if _, err := parseEntitlementFeed([]byte(body)); err == nil {
				t.Errorf("accepted %s", body)
			}
		}
	})
	t.Run("invalid accounts are skipped", func(t *testing.T) {
		body := fmt.Sprintf(`{"complete":true,"subs":{},"accounts":{
			"not-a-uuid":{"keys":["ed25519:k1"]},
			%q:{"keys":"ed25519:k2"},
			"33333333-3333-4333-8333-333333333333":{"keys":["ed25519:k3"],"udp":["10.0.0.1"]},
			"44444444-4444-4444-8444-444444444444":{"keys":["app:vendor/k4"]},
			%q:{"keys":["ed25519:k5"]}}}`, ownerA, ownerB)
		s, err := parseEntitlementFeed([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"ed25519:k1", "ed25519:k2", "ed25519:k3", "app:vendor/k4"} {
			if s.owners[k] != nil {
				t.Errorf("%s kept from an invalid account", k)
			}
		}
		if s.owners["ed25519:k5"] == nil {
			t.Error("a valid account was dropped")
		}
	})
	t.Run("a key under two owners belongs to neither", func(t *testing.T) {
		body := fmt.Sprintf(`{"complete":true,"subs":{},"accounts":{%q:{"keys":["ed25519:both","ed25519:a"]},%q:{"keys":["ed25519:both","ed25519:b"]}}}`, ownerA, ownerB)
		s, err := parseEntitlementFeed([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if s.owners["ed25519:both"] != nil || s.owners["ed25519:a"] == nil || s.owners["ed25519:b"] == nil {
			t.Fatalf("owners: %v", s.owners)
		}
	})
	t.Run("a plan with a missing or invalid limit gives no plan", func(t *testing.T) {
		for _, plan := range []string{
			fmt.Sprintf(`{"area":0,"mmsis":0,"access_until":%d}`, u),
			fmt.Sprintf(`{"conns":0,"area":0,"mmsis":0,"access_until":%d}`, u),
			fmt.Sprintf(`{"conns":5,"area":-2,"mmsis":0,"access_until":%d}`, u),
			fmt.Sprintf(`{"conns":5,"area":null,"mmsis":0,"access_until":%d}`, u),
			fmt.Sprintf(`{"conns":5,"Area":-1,"area":0,"mmsis":0,"access_until":%d}`, u),
			`{"conns":5,"area":0,"mmsis":0}`,
			`"world"`,
		} {
			s, err := parseEntitlementFeed([]byte(fmt.Sprintf(`{"complete":true,"subs":{},"accounts":{%q:{"keys":["ed25519:k"],"plan":%s}}}`, ownerA, plan)))
			if err != nil {
				t.Fatal(err)
			}
			if a := s.owners["ed25519:k"]; a == nil || a.plan != nil {
				t.Errorf("plan %s: %+v", plan, a)
			}
		}
	})
}

// The token's own allowance comes first in what effective returns, and its account's come in options, in the
// order plan, feeder, own.
func TestAccountAllowances(t *testing.T) {
	p, kid, _ := accountPipeline(t)
	now := time.Now()
	me := personalClaims(kid, "ed25519:me", now)
	setFeed(t, p, fleetFeed(3, "ed25519:me", "ed25519:other", "acct:paid"), now)

	e := p.effective(&me, "")
	if e.Allowance != "" || e.Conns != personalConns || len(e.choices()) != 2 {
		t.Fatalf("own first, then plan: %+v %d", e, len(e.choices()))
	}
	plan := e.choices()[0]
	if plan.Allowance != "plan" || plan.Conns != 3 || plan.Area != -1 || plan.MMSIs != 500 || !plan.mayRaw() || !plan.may("publish") || plan.countKey() != "owner#"+ownerA+"/plan" {
		t.Fatalf("plan: %+v", plan)
	}
	if tierOf(plan) != "plan" {
		t.Errorf("tier %q", tierOf(plan))
	}

	credit(p, "ed25519:other") // another key's station and the account's UDP station, together
	p.auth.entitlements.snapshot.Load().feeding = nil
	e = p.effective(&me, "")
	if len(e.choices()) != 3 {
		t.Fatalf("plan, feeder, own: %d", len(e.choices()))
	}
	fed := e.choices()[1]
	if fed.Allowance != "feeder" || fed.Conns != feederConns || fed.Area != 0 || fed.MMSIs != feederMMSIs || !fed.mayRaw() || fed.countKey() != "owner#"+ownerA+"/feeder" {
		t.Fatalf("shared feeder: %+v", fed)
	}
	if own := p.effective(&me, ""); own.Feeder {
		t.Error("the account's contribution made the token's own allowance a feeder's")
	}

	world := []bbox{{0, 0, 40, 40}}
	small := []bbox{{0, 0, 10, 10}}
	cases := []struct {
		name string
		d    demand
		want string // the allowance chosen, or "refused"
	}{
		{"an area takes the shared feeder allowance, since the plan follows by MMSI only", demand{boxes: world}, "feeder"},
		{"a small area still takes the shared feeder allowance, the first that admits it", demand{boxes: small}, "feeder"},
		{"300 vessels take the plan", demand{vessels: 300}, "plan"},
		{"300 vessels in an area take none: limits are never mixed", demand{boxes: world, vessels: 300}, "refused"},
		{"IMO lookups take the plan", demand{vessels: 1, imo: true}, "plan"},
	}
	for _, c := range cases {
		got, msg := choose(e, c.d.refusal)
		name := got.Allowance
		if msg != "" {
			name = "refused"
		}
		if name != c.want {
			t.Errorf("%s: %q (%s)", c.name, name, msg)
		}
	}

	p.auth.accountIssuer = "acct"
	paid := Claims{Kid: "acct", Sub: "acct:paid", Role: "partner", Conns: 5, Area: -1, MMSIs: 500}
	if got := p.effective(&paid, ""); len(got.choices()) != 3 || got.choices()[0].Allowance != "plan" || got.choices()[0].may("publish") {
		t.Errorf("an acct: subject in the account shares its allowances and still only reads: %+v", got.choices())
	}
	for _, other := range []Claims{
		personalClaims(kid, "ed25519:stranger", now),
		{Kid: kid, Sub: "ed25519:other", Role: "feeder"},
		{Kid: kid, Sub: "ed25519:other", Role: "partner", BBox: []bbox{{58, 4, 62, 8}}}, // hand-issued: keeps the limits it carries
	} {
		if got := p.effective(&other, ""); len(got.choices()) != 1 {
			t.Errorf("%s %s drew on an account: %+v", other.Role, other.Sub, got.choices())
		}
	}
	p.nodeSubs = map[string]bool{"ed25519:me": true}
	if got := p.effective(&me, ""); got.Role != "peer" || len(got.choices()) != 1 {
		t.Errorf("a node drew on an account: %+v", got.choices())
	}
}

// A stale feed links no key to an account: personal tokens fall back to their own allowance and still verify,
// acct: tokens are refused as before, and revocations stay.
func TestStaleFeed(t *testing.T) {
	p, _, key := accountPipeline(t)
	acctPub, acctKey, _ := ed25519.GenerateKey(nil)
	p.auth.keys["acct"], p.auth.accountIssuer = acctPub, "acct"
	stale := time.Now().Add(-entitlementMaxStaleness - time.Second)
	setFeed(t, p, fmt.Sprintf(`{"complete":true,"subs":{"acct:paid":{"conns":5,"area":-1,"mmsis":500,"access_until":%d}},"accounts":{%q:{"keys":["ed25519:me","ed25519:gone"],"plan":{"conns":10,"area":0,"mmsis":0,"access_until":%d}}},"revoked":["ed25519:gone"]}`,
		until(), ownerA, until()), stale)
	me := signedToken(t, key, Claims{Kid: "t", Sub: "ed25519:me", Role: "personal"})
	cl, err := p.auth.verify(me, time.Now())
	if err != nil {
		t.Fatalf("a personal token was refused for a stale feed: %v", err)
	}
	if e := p.effective(cl, ""); len(e.choices()) != 1 {
		t.Errorf("a stale feed still gave the plan: %+v", e.choices())
	}
	paid := signedToken(t, acctKey, Claims{Kid: "acct", Sub: "acct:paid", Role: "partner"})
	if _, err := p.auth.verify(paid, time.Now()); !errors.Is(err, errInactiveEntitlement) {
		t.Errorf("acct: token with a stale feed: %v", err)
	}
	gone := signedToken(t, key, Claims{Kid: "t", Sub: "ed25519:gone", Role: "personal"})
	if _, err := p.auth.verify(gone, time.Now()); err == nil || err.Error() != "token revoked" {
		t.Errorf("a revocation lapsed with the feed: %v", err)
	}
}

// Without a feed configured, every token keeps its own allowance.
func TestNoFeedConfigured(t *testing.T) {
	p := testPipeline(t)
	kid, _ := testIssuer(t, p)
	me := personalClaims(kid, "ed25519:me", time.Now())
	if e := p.effective(&me, ""); len(e.choices()) != 1 || e.Conns != personalConns {
		t.Errorf("%+v", e.choices())
	}
}

// The last valid feed is saved, and restored at start with the time it was fetched.
func TestEntitlementStateRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "entitlements.json")
	body := fmt.Sprintf(`{"complete":true,"subs":{},"accounts":{%q:{"keys":["ed25519:me"],"plan":{"conns":10,"area":0,"mmsis":0,"access_until":%d}}},"revoked":["ed25519:gone"],"replaced":{"ed25519:me":100}}`, ownerA, until())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
	defer srv.Close()
	c := &entitlementCache{statePath: path}
	if err := c.refresh(srv.Client(), srv.URL, "secret"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file: %v %v", fi, err)
	}

	restarted := &entitlementCache{statePath: path}
	if err := restarted.load(); err != nil {
		t.Fatal(err)
	}
	if a := restarted.account("ed25519:me", time.Now()); a == nil || a.plan == nil {
		t.Error("the account did not survive a restart")
	}
	if !restarted.revokedSub("ed25519:gone") {
		t.Error("the revocation did not survive a restart")
	}
	if restarted.replacedAt("ed25519:me") != 100 {
		t.Error("the replacement did not survive a restart")
	}

	// A feed saved longer ago than the freshness limit restores its revocations and no accounts.
	old, _ := json.Marshal(entitlementState{Fetched: time.Now().Add(-time.Hour).Unix(), Feed: json.RawMessage(body)})
	os.WriteFile(path, old, 0o600)
	restarted = &entitlementCache{statePath: path}
	if err := restarted.load(); err != nil {
		t.Fatal(err)
	}
	if restarted.account("ed25519:me", time.Now()) != nil || !restarted.revokedSub("ed25519:gone") {
		t.Error("an old saved feed was taken as fresh, or lost its revocations")
	}
	os.WriteFile(path, []byte(`{"fetched":1,"feed":{"complete":false}}`), 0o600)
	if err := (&entitlementCache{statePath: path}).load(); err == nil {
		t.Error("an invalid saved feed was restored")
	}
}

func TestParseMaxStaleness(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"": entitlementMaxStaleness, "24h": 24 * time.Hour, "5m": 5 * time.Minute, "300s": 5 * time.Minute,
		"0": entitlementMaxStaleness, "-1m": entitlementMaxStaleness, "5": entitlementMaxStaleness, "soon": entitlementMaxStaleness,
		"30s": entitlementMaxStaleness, "4m59s": entitlementMaxStaleness, // below the default, a feed could lapse between polls
	} {
		if got := parseMaxStaleness(in); got != want {
			t.Errorf("parseMaxStaleness(%q) = %v, want %v", in, got, want)
		}
	}
}

// ENTITLEMENTS_MAX_STALENESS lets a feed older than the default window keep its subscriptions and accounts, from a
// fetch and from the saved file, until the setting's window ends. Revocations hold either way.
func TestEntitlementMaxStalenessSetting(t *testing.T) {
	body := fmt.Sprintf(`{"complete":true,"subs":{"acct:paid":{"conns":5,"area":-1,"mmsis":500,"access_until":%d}},"accounts":{%q:{"keys":["ed25519:me"],"plan":{"conns":10,"area":0,"mmsis":0,"access_until":%d}}},"revoked":["ed25519:gone"]}`,
		until(), ownerA, until())
	path := filepath.Join(t.TempDir(), "entitlements.json")
	saveAt := func(age time.Duration) {
		t.Helper()
		data, _ := json.Marshal(entitlementState{Fetched: time.Now().Add(-age).Unix(), Feed: json.RawMessage(body)})
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	counts := func(c *entitlementCache, at time.Time) bool {
		_, paid := c.lookup("acct:paid", at)
		a := c.account("ed25519:me", at)
		if paid != (a != nil) {
			t.Fatalf("the subscription and the account disagree: %v %v", paid, a)
		}
		if !c.revokedSub("ed25519:gone") {
			t.Fatal("the revocation lapsed")
		}
		return paid
	}

	saveAt(10 * time.Minute)
	def := &entitlementCache{statePath: path}
	if err := def.load(); err != nil {
		t.Fatal(err)
	}
	if counts(def, time.Now()) {
		t.Error("a feed saved 10 minutes ago counted under the default window")
	}
	long := &entitlementCache{statePath: path, maxStaleness: time.Hour}
	if err := long.load(); err != nil {
		t.Fatal(err)
	}
	if !counts(long, time.Now()) {
		t.Error("a feed saved 10 minutes ago did not count under a 1h window")
	}
	if counts(long, time.Now().Add(51*time.Minute)) {
		t.Error("a restored feed counted past its 1h window")
	}
	saveAt(61 * time.Minute)
	if err := long.load(); err != nil {
		t.Fatal(err)
	}
	if counts(long, time.Now()) {
		t.Error("a feed saved 61 minutes ago counted under a 1h window")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
	defer srv.Close()
	fetched := &entitlementCache{maxStaleness: time.Hour}
	if err := fetched.refresh(srv.Client(), srv.URL, "secret"); err != nil {
		t.Fatal(err)
	}
	if !counts(fetched, time.Now().Add(30*time.Minute)) {
		t.Error("a fetched feed stopped counting before its 1h window")
	}
	if counts(fetched, time.Now().Add(61*time.Minute)) {
		t.Error("a fetched feed counted past its 1h window")
	}
}

// startEntitlements reads ENTITLEMENTS_MAX_STALENESS before it restores the saved feed.
func TestStartEntitlementsMaxStaleness(t *testing.T) {
	p, _, _ := accountPipeline(t)
	p.auth.accountIssuer = "acct"
	path := filepath.Join(t.TempDir(), "entitlements.json")
	body := fmt.Sprintf(`{"complete":true,"subs":{},"accounts":{%q:{"keys":["ed25519:me"]}}}`, ownerA)
	data, _ := json.Marshal(entitlementState{Fetched: time.Now().Add(-10 * time.Minute).Unix(), Feed: json.RawMessage(body)})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ENTITLEMENTS_URL", "https://127.0.0.1:1/feed") // refused, so the restored feed stays in use
	t.Setenv("ENTITLEMENTS_TOKEN", "secret")
	t.Setenv("ENTITLEMENTS_STATE", path)
	t.Setenv("ENTITLEMENTS_MAX_STALENESS", "2h")
	p.auth.startEntitlements()
	if got := p.auth.entitlements.window(); got != 2*time.Hour {
		t.Fatalf("window = %v, want 2h", got)
	}
	if p.auth.entitlements.account("ed25519:me", time.Now()) == nil {
		t.Error("the restored feed did not count under ENTITLEMENTS_MAX_STALENESS")
	}
}

// /metrics reports the feed's age, its window, and failed refreshes by reason, and nothing from the feed.
func TestEntitlementMetrics(t *testing.T) {
	entitlementsMisconfigured.Store(false)
	t.Cleanup(func() { entitlementsMisconfigured.Store(false) })
	c := &entitlementCache{}
	var out strings.Builder
	c.writeMetrics(&out, time.Now())
	if out.Len() != 0 {
		t.Errorf("metrics without a feed configured: %s", out.String())
	}
	c.polling.Store(true)
	out.Reset()
	c.writeMetrics(&out, time.Now())
	if strings.Contains(out.String(), "aiscast_entitlements_age_seconds") {
		t.Error("an age before any feed was fetched")
	}
	if !strings.Contains(out.String(), `aiscast_entitlements_refresh_failures_total{reason="request"} 0`) {
		t.Errorf("failure counters missing before any failure:\n%s", out.String())
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer bad.Close()
	c.refresh(bad.Client(), bad.URL, "secret")
	invalid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"complete":false}`) }))
	defer invalid.Close()
	c.refresh(invalid.Client(), invalid.URL, "secret")
	c.refresh(invalid.Client(), invalid.URL, "secret")
	body := fmt.Sprintf(`{"complete":true,"subs":{},"accounts":{%q:{"keys":["ed25519:secretkey"]}}}`, ownerA)
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
	defer good.Close()
	if err := c.refresh(good.Client(), good.URL, "secret"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	c.writeMetrics(&out, time.Now().Add(3*time.Minute))
	for _, want := range []string{
		"aiscast_entitlements_age_seconds 180\n",
		"aiscast_entitlements_max_staleness_seconds 300\n",
		`aiscast_entitlements_refresh_failures_total{reason="status"} 1`,
		`aiscast_entitlements_refresh_failures_total{reason="invalid"} 2`,
		`aiscast_entitlements_refresh_failures_total{reason="request"} 0`,
		"aiscast_entitlements_save_failures_total 0\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("metrics lack %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "secretkey") || strings.Contains(out.String(), ownerA) {
		t.Error("metrics carry the feed's contents")
	}
	if strings.Contains(out.String(), "misconfigured") {
		t.Error("a valid configuration reported as misconfigured")
	}
}

// Feed settings that are present but invalid poll nothing, and /metrics says so, so the misconfiguration alerts.
func TestEntitlementsMisconfiguredMetric(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	issuer := "acct-kid:" + base64.RawURLEncoding.EncodeToString(pub)
	for name, env := range map[string]map[string]string{
		"plain HTTP":           {"ACCOUNT_ISSUER_PUBKEY": issuer, "ENTITLEMENTS_URL": "http://accounts.example/feed", "ENTITLEMENTS_TOKEN": "secret"},
		"no token":             {"ACCOUNT_ISSUER_PUBKEY": issuer, "ENTITLEMENTS_URL": "https://accounts.example/feed"},
		"invalid issuer alone": {"ACCOUNT_ISSUER_PUBKEY": "acct:not-a-key"},
	} {
		t.Run(name, func(t *testing.T) {
			entitlementsMisconfigured.Store(false)
			t.Cleanup(func() { entitlementsMisconfigured.Store(false) })
			for _, k := range []string{"ACCOUNT_ISSUER_PUBKEY", "ENTITLEMENTS_URL", "ENTITLEMENTS_TOKEN"} {
				t.Setenv(k, env[k])
			}
			v := verifierFromEnv()
			if env["ACCOUNT_ISSUER_PUBKEY"] == issuer && v.accountIssuer == "" {
				t.Fatal("the valid issuer key was refused, so the URL and token checks are not reached")
			}
			v.startEntitlements()
			var out strings.Builder
			v.entitlements.writeMetrics(&out, time.Now())
			if !strings.Contains(out.String(), "aiscast_entitlements_misconfigured 1\n") {
				t.Errorf("no misconfiguration metric:\n%s", out.String())
			}
		})
	}
	entitlementsMisconfigured.Store(false)
	t.Setenv("ACCOUNT_ISSUER_PUBKEY", "")
	t.Setenv("ENTITLEMENTS_URL", "")
	t.Setenv("ENTITLEMENTS_TOKEN", "")
	verifierFromEnv().startEntitlements()
	if entitlementsMisconfigured.Load() {
		t.Error("no feed settings at all reported as misconfigured")
	}
}

// The shared allowances count streams under the account, so a second key does not add streams, and a key never
// gets less than its own.
func TestSharedAllowanceCountsByOwner(t *testing.T) {
	p, kid, _ := accountPipeline(t)
	now := time.Now()
	setFeed(t, p, fleetFeed(1, "ed25519:one", "ed25519:two"), now)
	one, two := personalClaims(kid, "ed25519:one", now), personalClaims(kid, "ed25519:two", now)
	vessels := func(n int) func(*Claims) string { return demand{vessels: n}.refusal }

	s1, msg, _ := openStream(p.effective(&one, ""), "198.51.100.10", vessels(300))
	if msg != "" || s1.claims().Allowance != "plan" {
		t.Fatalf("first key: %v %q", s1, msg)
	}
	defer s1.release()
	if _, msg, full := openStream(p.effective(&two, ""), "198.51.100.11", vessels(300)); !full || msg != "concurrent connections per key exceeded" {
		t.Errorf("second key took a second plan stream: %q", msg)
	}
	s2, msg, _ := openStream(p.effective(&two, ""), "198.51.100.11", vessels(10))
	if msg != "" || s2.claims().Allowance != "" {
		t.Fatalf("second key did not fall back to its own: %q", msg)
	}
	s2.release()
}

// welcomes reads frames from c until the next welcome or error, skipping events.
func nextFrame(t *testing.T, ctx context.Context, c *websocket.Conn) map[string]any {
	t.Helper()
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		json.Unmarshal(b, &m)
		if m["type"] != "event" {
			return m
		}
	}
}

// held is how many streams count under key.
func held(key string) int {
	conns.mu.Lock()
	defer conns.mu.Unlock()
	return conns.n[key]
}

// A subscription moves the socket to the first allowance that admits it. The welcome keeps the token's own
// limits and lists the others, so a client that reads only the limits never asks for more than its own.
func TestStreamChoosesAllowancePerSubscription(t *testing.T) {
	p, kid, key := accountPipeline(t)
	setFeed(t, p, fleetFeed(3, "ed25519:me"), time.Now())
	credit(p, "ed25519:me")
	tok := signedToken(t, key, personalClaims(kid, "ed25519:me", time.Now()))
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + tok}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	welcome := nextFrame(t, ctx, c)
	if welcome["type"] != "welcome" {
		t.Fatalf("want a welcome: %v", welcome)
	}
	if l := welcome["limits"].(map[string]any); l["conns"] != float64(personalConns) || l["area"] != personalArea || l["publish"] != true {
		t.Fatalf("connects on the token's own allowance: %v", l)
	}
	var names []string
	for _, a := range welcome["allowances"].([]any) {
		names = append(names, a.(map[string]any)["allowance"].(string))
	}
	if strings.Join(names, ",") != "plan,feeder,own" {
		t.Fatalf("allowances in the welcome: %v", welcome["allowances"])
	}
	me := personalClaims(kid, "ed25519:me", time.Now())
	if plan := p.effective(&me, "").choices()[0]; plan.Allowance != "plan" || welcomeFor(plan, true, true).Limits.MMSIs != personalMMSIs {
		t.Fatalf("a socket welcome on the plan gave the plan's limits: %+v", welcomeFor(plan, true, true).Limits)
	}
	send := func(s string) {
		if err := c.Write(ctx, websocket.MessageText, []byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	// on waits for the socket to hold a stream of the account's allowance.
	on := func(allowance string) {
		t.Helper()
		k := "owner#" + ownerA + "/" + allowance
		for held(k) != 1 {
			if ctx.Err() != nil {
				t.Fatalf("the socket did not move to %s", allowance)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	send(`{"type":"subscribe","bbox":[[0,0,40,40]]}`)
	on("feeder")
	mmsis := make([]string, 300)
	for i := range mmsis {
		mmsis[i] = fmt.Sprint(200000000 + i)
	}
	send(`{"type":"subscribe","mmsi":[` + strings.Join(mmsis, ",") + `]}`)
	on("plan")
	if held("owner#"+ownerA+"/feeder") != 0 {
		t.Fatal("the shared feeder stream was kept after the move")
	}
	// A move sends no new welcome: the first frame after it is the refusal, not a welcome with the plan's limits.
	send(`{"type":"subscribe","bbox":[[0,0,40,40]],"mmsi":[` + strings.Join(mmsis, ",") + `]}`)
	if m := nextFrame(t, ctx, c); m["type"] != "error" {
		t.Fatalf("an area with 300 vessels mixed two allowances: %v", m)
	}
	// Each subscription reads the allowances from the current feed: once the plan ends, 300 vessels are refused.
	// The socket moves off the plan first, so the plan's end does not close it.
	send(`{"type":"subscribe","bbox":[[0,0,40,40]]}`)
	on("feeder")
	setFeed(t, p, fmt.Sprintf(`{"complete":true,"subs":{},"accounts":{%q:{"keys":["ed25519:me"],"udp":["udp:0123456789ab"]}}}`, ownerA), time.Now())
	send(`{"type":"subscribe","mmsi":[` + strings.Join(mmsis, ",") + `]}`)
	if m := nextFrame(t, ctx, c); m["type"] != "error" {
		t.Fatalf("an ended plan was offered: %v", m)
	}
}

// openSSE opens an SSE stream with tok and returns its body once the welcome arrives.
func openSSE(t *testing.T, p *Pipeline, tok, query string) io.ReadCloser {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(p.serveV1SSE))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"?"+query, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("stream refused: %d %s", resp.StatusCode, b)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp.Body
}

// closesSoon is whether body ends within three seconds.
func closesSoon(body io.Reader) bool {
	done := make(chan struct{})
	go func() { io.Copy(io.Discard, body); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(3 * time.Second):
		return false
	}
}

func TestFeedRevocationClosesStreams(t *testing.T) {
	p, kid, key := accountPipeline(t)
	tok := signedToken(t, key, personalClaims(kid, "ed25519:me", time.Now()))
	setFeed(t, p, `{"complete":true,"subs":{}}`, time.Now())
	body := openSSE(t, p, tok, "mmsi=227006760")
	setFeed(t, p, `{"complete":true,"subs":{},"revoked":["ed25519:me"]}`, time.Now())
	if !closesSoon(body) {
		t.Fatal("a revoked token's stream stayed open")
	}
	if _, err := p.auth.verify(tok, time.Now()); err == nil {
		t.Error("a revoked token verified")
	}
}

// A stream that depends on the plan closes when the plan ends; one on the token's own allowance stays.
func TestPlanEndClosesStreams(t *testing.T) {
	p, kid, key := accountPipeline(t)
	setFeed(t, p, fleetFeed(3, "ed25519:me"), time.Now())
	tok := signedToken(t, key, personalClaims(kid, "ed25519:me", time.Now()))
	mmsis := make([]string, 300)
	for i := range mmsis {
		mmsis[i] = fmt.Sprint(200000000 + i)
	}
	onPlan := openSSE(t, p, tok, "mmsi="+strings.Join(mmsis, ","))
	onOwn := openSSE(t, p, tok, "bbox=0,0,10,10")
	setFeed(t, p, fmt.Sprintf(`{"complete":true,"subs":{},"accounts":{%q:{"keys":["ed25519:me"]}}}`, ownerA), time.Now())
	if !closesSoon(onPlan) {
		t.Error("a stream on an ended plan stayed open")
	}
	if closesSoon(onOwn) {
		t.Error("a stream on the token's own allowance closed with the plan")
	}
}

func TestAppSubjectsReserved(t *testing.T) {
	p := testPipeline(t)
	kid, key := testIssuer(t, p)
	tok := signedToken(t, key, Claims{Kid: kid, Sub: "app:" + ownerA + "/ed25519:k", Role: "personal"})
	if _, err := p.auth.verify(tok, time.Now()); err != errBadToken {
		t.Errorf("an app: subject verified: %v", err)
	}
}

func TestMintClaimsUDPStationID(t *testing.T) {
	p := mintPipeline(t)
	k := newTestKey()
	code, out := mint(t, p, k.signed(time.Now().Unix(), true, nil, nil), "203.0.113.77")
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	claims := out["claims"].(map[string]any)
	if ids, _ := claims["udp_ids"].([]any); len(ids) != 1 || ids[0] != udpStation("203.0.113.77") {
		t.Errorf("udp_ids: %v", claims["udp_ids"])
	}
	tok, _ := out["token"].(string)
	b64, _, _ := strings.Cut(strings.TrimPrefix(tok, tokenPrefix), ".")
	body, _ := base64.RawURLEncoding.DecodeString(b64)
	var signed Claims
	if json.Unmarshal(body, &signed) != nil || len(signed.UDPIDs) != 1 || signed.UDP[0] != "203.0.113.77" {
		t.Errorf("the signed token: %s", body)
	}
	if code, out = mint(t, p, newTestKey().signed(time.Now().Unix(), false, nil, nil), ""); code != 200 || out["claims"].(map[string]any)["udp_ids"] != nil {
		t.Errorf("udp_ids without bind_ip: %v", out)
	}
}

// A partner token, paid or hand-issued, is told it can only read wherever it tries to send.
func TestReadOnlyTokensSayWhy(t *testing.T) {
	p, kid, key := accountPipeline(t)
	tok := signedToken(t, key, Claims{Kid: kid, Sub: "partner:acme", Role: "partner"})
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/receive", strings.NewReader(sentence))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(b), "can only read") {
		t.Errorf("/v1/receive: %d %s", resp.StatusCode, b)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + tok}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	nextFrame(t, ctx, c) // welcome
	c.Write(ctx, websocket.MessageText, []byte(`{"type":"publish","nmea":["`+sentence+`"]}`))
	if m := nextFrame(t, ctx, c); m["error"] != errReadOnlyToken.msg {
		t.Errorf("publish frame: %v", m)
	}

	m := dialMQTT(t, srv, "")
	m.send(mqttConnect, 0, connectPacket("x", tok))
	if pk := m.expect(mqttConnack); pk.body[1] != mqttNotAuthorized {
		t.Errorf("connack %d", pk.body[1])
	}
	if _, err := m.read(); websocket.CloseStatus(err) != websocket.StatusPolicyViolation || !strings.Contains(err.Error(), "can only read") {
		t.Errorf("MQTT close: %v", err)
	}
}

// An HTTP request takes the first allowance that admits it, and is checked whole against that one.
func TestRequestChoosesAllowance(t *testing.T) {
	p, kid, key := accountPipeline(t)
	setFeed(t, p, fleetFeed(3, "ed25519:me"), time.Now())
	member := signedToken(t, key, personalClaims(kid, "ed25519:me", time.Now()))
	stranger := signedToken(t, key, personalClaims(kid, "ed25519:stranger", time.Now()))
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	get := func(tok, query string) int {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/vessels?"+query, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	mmsis := make([]string, 300)
	for i := range mmsis {
		mmsis[i] = fmt.Sprint(200000000 + i)
	}
	list := "mmsi=" + strings.Join(mmsis, ",")
	if code := get(member, list); code != http.StatusOK {
		t.Errorf("300 vessels on the plan: %d", code)
	}
	if code := get(stranger, list); code != http.StatusBadRequest {
		t.Errorf("300 vessels without an account: %d", code)
	}
	if code := get(member, "bbox=0,0,10,10"); code != http.StatusOK {
		t.Errorf("an area falls back to the token's own allowance: %d", code)
	}
	if code := get(member, "bbox=0,0,40,40"); code != http.StatusBadRequest {
		t.Errorf("an area no allowance admits: %d", code)
	}
}

// A stream that asks nothing of an allowance, such as an MQTT feeder's, takes the token's own, so publishers do
// not use up the account's streams. It takes a shared one only when its own are all in use.
func TestIdleStreamsUseOwnAllowance(t *testing.T) {
	p, kid, _ := accountPipeline(t)
	setFeed(t, p, fleetFeed(1, "ed25519:me"), time.Now())
	me := personalClaims(kid, "ed25519:me", time.Now())
	cl := p.effective(&me, "")
	var held []*streamSlot
	defer func() {
		for _, s := range held {
			s.release()
		}
	}()
	for i := range personalConns {
		s, msg := openIdle(cl, fmt.Sprintf("198.51.100.%d", 20+i))
		if msg != "" || s.claims().Allowance != "" {
			t.Fatalf("idle stream %d: %q %+v", i, msg, s)
		}
		held = append(held, s)
	}
	s, msg := openIdle(cl, "198.51.100.30")
	if msg != "" || s.claims().Allowance != "plan" {
		t.Fatalf("with its own streams in use: %q", msg)
	}
	held = append(held, s)
	if _, msg := openIdle(cl, "198.51.100.31"); msg != "concurrent connections per key exceeded" {
		t.Errorf("every stream in use: %q", msg)
	}
}

// A refusal says the stream cap when an allowance that admits the stream is full, so the client retries later.
func TestFullAllowanceIsReportedAsCap(t *testing.T) {
	p, kid, _ := accountPipeline(t)
	setFeed(t, p, fleetFeed(3, "ed25519:me"), time.Now())
	credit(p, "ed25519:me")
	me := personalClaims(kid, "ed25519:me", time.Now())
	cl := p.effective(&me, "")
	area := demand{boxes: []bbox{{0, 0, 40, 40}}}.refusal
	var held []*streamSlot
	defer func() {
		for _, s := range held {
			s.release()
		}
	}()
	for i := range feederConns {
		s, msg, _ := openStream(cl, fmt.Sprintf("198.51.100.%d", 40+i), area)
		if msg != "" {
			t.Fatal(msg)
		}
		held = append(held, s)
	}
	if _, msg, full := openStream(cl, "198.51.100.60", area); !full || msg != "concurrent connections per key exceeded" {
		t.Errorf("%q %v", msg, full)
	}
}

// A /v0 resend that names another token is refused when either token's limits come from an entitlement.
func TestV0ResendKeepsToken(t *testing.T) {
	p, kid, key := accountPipeline(t)
	setFeed(t, p, fmt.Sprintf(`{"complete":true,"subs":{},"accounts":{%q:{"keys":["ed25519:paid"],"plan":{"conns":3,"area":0,"mmsis":0,"access_until":%d}}}}`, ownerA, until()), time.Now())
	free := signedToken(t, key, personalClaims(kid, "ed25519:free", time.Now()))
	paid := signedToken(t, key, personalClaims(kid, "ed25519:paid", time.Now()))
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v0/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	c.Write(ctx, websocket.MessageText, []byte(fmt.Sprintf(`{"APIKey":%q,"BoundingBoxes":[[[0,0],[10,10]]]}`, free)))
	if _, b, err := c.Read(ctx); err != nil || !strings.Contains(string(b), "SubscriptionConfirmation") {
		t.Fatalf("%s %v", b, err)
	}
	c.Write(ctx, websocket.MessageText, []byte(fmt.Sprintf(`{"APIKey":%q,"BoundingBoxes":[[[-90,-180],[90,180]]]}`, paid)))
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("closed without the refusal: %v", err)
		}
		if strings.Contains(string(b), "SubscriptionConfirmation") {
			t.Fatal("a resend with another account's token was accepted")
		}
		if strings.Contains(string(b), errBadKey) {
			return
		}
	}
}

func TestFeedRefusals(t *testing.T) {
	for _, body := range []string{
		`{"complete":true,"subs":{"acct:a":{"conns":5,"conns":10,"area":0,"mmsis":0,"access_until":1800000000}}}`,
		`{"complete":true,"subs":{},"accounts":{"` + ownerA + `":{"keys":["ed25519:a"],"keys":["ed25519:b"]}}}`,
		`{"complete":true,"subs":{},"accounts":{"` + ownerA + `":{"plan":{"conns":5,"conns":5,"area":0,"mmsis":0,"access_until":1800000000}}}}`,
	} {
		if _, err := parseEntitlementFeed([]byte(body)); err == nil {
			t.Errorf("a repeated field did not refuse the feed: %s", body)
		}
	}
	s, err := parseEntitlementFeed([]byte(`{"complete":true,"subs":{},"revoked":["ed25519:k","acct:x","partner:acme","station-42"],
		"accounts":{"aaaaaaaa-1111-4111-8111-111111111111":{"keys":["ed25519:a"]},"AAAAAAAA-1111-4111-8111-111111111111":{"keys":["ed25519:b"]},"AaAaAaAa-1111-4111-8111-111111111111":{"keys":["ed25519:c"]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !s.revoked["ed25519:k"] || !s.revoked["acct:x"] || s.revoked["partner:acme"] || s.revoked["station-42"] {
		t.Errorf("revocations reach only the subjects accounts hold: %v", s.revoked)
	}
	if s.owners["ed25519:a"] != nil || s.owners["ed25519:b"] != nil || s.owners["ed25519:c"] != nil {
		t.Error("an owner id given twice in different case was kept")
	}
}

// The feed cannot revoke a node in NODE_SUBS, though REVOKED_SUBS can.
func TestFeedSparesNodes(t *testing.T) {
	p, _, _ := accountPipeline(t)
	p.nodeSubs = map[string]bool{"ed25519:node": true}
	p.auth.spared = p.nodeSubs
	setFeed(t, p, `{"complete":true,"subs":{},"revoked":["ed25519:node","ed25519:me"]}`, time.Now())
	if p.auth.isRevoked("ed25519:node") {
		t.Error("the feed revoked a node")
	}
	if !p.auth.isRevoked("ed25519:me") {
		t.Error("the feed did not revoke a key")
	}
	p.auth.revoked["ed25519:node"] = true
	if !p.auth.isRevoked("ed25519:node") {
		t.Error("REVOKED_SUBS did not revoke a node")
	}
}

// A stream that takes a token after it opened, as register does, uses the token's own allowance first.
func TestTakeIdleUsesOwnAllowance(t *testing.T) {
	p, kid, _ := accountPipeline(t)
	setFeed(t, p, fleetFeed(3, "ed25519:me"), time.Now())
	anon := p.orAnonymous(nil, httptest.NewRequest("GET", "/", nil))
	s, msg := openIdle(anon, "198.51.100.70")
	if msg != "" {
		t.Fatal(msg)
	}
	defer s.release()
	me := personalClaims(kid, "ed25519:me", time.Now())
	if _, msg := s.takeIdle(p.effective(&me, "198.51.100.70")); msg != "" || s.claims().Allowance != "" {
		t.Fatalf("registering took %q: %q", s.claims().Allowance, msg)
	}
}

// An MQTT stream that opened on the plan, because the token's own streams were in use, closes when the plan
// ends.
func TestMQTTFallbackClosesWithPlan(t *testing.T) {
	p, kid, key := accountPipeline(t)
	setFeed(t, p, fleetFeed(3, "ed25519:me"), time.Now())
	me := personalClaims(kid, "ed25519:me", time.Now())
	cl := p.effective(&me, "")
	var held []*streamSlot
	defer func() {
		for _, s := range held {
			s.release()
		}
	}()
	for i := range personalConns {
		s, msg := openIdle(cl, fmt.Sprintf("198.51.100.%d", 80+i))
		if msg != "" {
			t.Fatal(msg)
		}
		held = append(held, s)
	}
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	m := dialMQTT(t, srv, "")
	m.send(mqttConnect, 0, connectPacket("x", signedToken(t, key, me)))
	if pk := m.expect(mqttConnack); pk.body[1] != mqttAccepted {
		t.Fatalf("CONNACK %v", pk.body)
	}
	setFeed(t, p, fmt.Sprintf(`{"complete":true,"subs":{},"accounts":{%q:{"keys":["ed25519:me"]}}}`, ownerA), time.Now())
	start := time.Now()
	m.nc.SetReadDeadline(start.Add(5 * time.Second))
	for {
		if _, err := readMQTTPacket(m.br); err != nil {
			if time.Since(start) > 4*time.Second {
				t.Fatal("the stream stayed open after the plan ended")
			}
			return
		}
	}
}

// A key listed under two accounts belongs to neither, so its station's messages qualify neither for feeder limits.
func TestSharedKeyStationQualifiesNoAccount(t *testing.T) {
	p, kid, _ := accountPipeline(t)
	setFeed(t, p, fmt.Sprintf(`{"complete":true,"subs":{},"accounts":{%q:{"keys":["ed25519:me","ed25519:both"]},%q:{"keys":["ed25519:both"]}}}`, ownerA, ownerB), time.Now())
	now := time.Now()
	for i := range feederMinEvents24h {
		id := stationSource("ed25519:both")
		p.stations.event(&Event{Station: id, Source: id, Time: now.Add(-time.Duration(i) * time.Second), MMSI: 1})
	}
	me := personalClaims(kid, "ed25519:me", now)
	if got := p.effective(&me, ""); len(got.choices()) != 1 {
		t.Fatalf("a key both accounts list made the account a feeder: %d allowances", len(got.choices()))
	}
}

// A personal token keeps the bbox and request limit it carries on the account's allowances.
func TestSharedAllowancesKeepTokenRestrictions(t *testing.T) {
	p, kid, _ := accountPipeline(t)
	setFeed(t, p, fleetFeed(3, "ed25519:me"), time.Now())
	rpm := 7
	me := personalClaims(kid, "ed25519:me", time.Now())
	me.BBox, me.RPM = []bbox{{0, 0, 10, 10}}, &rpm
	for _, o := range p.effective(&me, "").choices() {
		if len(o.BBox) != 1 || o.RPM == nil || *o.RPM != 7 {
			t.Errorf("%q allowance dropped the token's bbox or request limit: %+v", o.Allowance, o)
		}
	}
}

// An account whose keys or udp is null is skipped, as is every spelling of an owner id when one is invalid.
func TestFeedAccountShapes(t *testing.T) {
	s, err := parseEntitlementFeed([]byte(fmt.Sprintf(`{"complete":true,"subs":{},"accounts":{%q:{"keys":null},%q:{"keys":["ed25519:b"],"udp":null},
		"aaaaaaaa-1111-4111-8111-111111111111":{"keys":["ed25519:c"]},"AAAAAAAA-1111-4111-8111-111111111111":{"keys":["not a key"]}}}`, ownerA, ownerB)))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.accounts) != 0 {
		t.Errorf("accounts kept: %v", s.accounts)
	}
}

// find_vessels_near around a vessel falls back to another allowance when the circle is too wide for the one
// chosen before the vessel's position was known.
func TestFindNearVesselFallsBackToAnotherAllowance(t *testing.T) {
	p, kid, _ := accountPipeline(t)
	setFeed(t, p, fmt.Sprintf(`{"complete":true,"subs":{},"accounts":{%q:{"keys":["ed25519:me"],"udp":["udp:0123456789ab"],"plan":{"conns":3,"area":1,"mmsis":500,"access_until":%d}}}}`, ownerA, until()), time.Now())
	credit(p, "ed25519:me")
	now := time.Now()
	p.ingestPacket("aisstream", "aisstream", now, now, posReport(257000001, 59.9, 10.7))
	me := personalClaims(kid, "ed25519:me", now)
	ctx := context.WithValue(context.Background(), mcpClaimsKey{}, p.effective(&me, ""))
	if _, _, err := p.mcpFindNear(ctx, nil, mcpNearIn{MMSI: 257000001, RadiusNM: 50}); err != nil {
		t.Fatalf("a 50 NM circle around a vessel was refused though the feeder allowance admits it: %v", err)
	}
}

// A replaced token stops working everywhere while its key, station, and newer tokens carry on.
func TestFeedReplacesTokens(t *testing.T) {
	p, kid, key := accountPipeline(t)
	at := time.Now().Add(-time.Hour)
	token := func(sub string, iat time.Time) string {
		return signedToken(t, key, personalClaims(kid, sub, iat))
	}
	old, renewed, other := token("ed25519:me", at.Add(-time.Second)), token("ed25519:me", at), token("ed25519:other", at.Add(-time.Hour))
	setFeed(t, p, `{"complete":true,"subs":{}}`, time.Now())
	closed, kept := openSSE(t, p, old, "mmsi=227006760"), openSSE(t, p, renewed, "mmsi=227006760")
	// Like a revocation, it holds when the feed is stale.
	setFeed(t, p, fmt.Sprintf(`{"complete":true,"subs":{},"replaced":{"ed25519:me":%d}}`, at.Unix()), time.Now().Add(-entitlementMaxStaleness-time.Second))
	if !closesSoon(closed) {
		t.Error("a replaced token's stream stayed open")
	}
	if closesSoon(kept) {
		t.Error("the new token's stream closed")
	}
	if _, err := p.auth.verify(old, time.Now()); err == nil || err.Error() != "token replaced by a newer one" {
		t.Errorf("a replaced token: %v", err)
	}
	for name, tok := range map[string]string{"the new token": renewed, "another key's token": other} {
		if _, err := p.auth.verify(tok, time.Now()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := p.auth.verify(signedToken(t, key, Claims{Kid: kid, Sub: "ed25519:me", Role: "personal"}), time.Now()); err == nil {
		t.Error("a token with no issue time verified")
	}
	if _, err := p.auth.verify(signedToken(t, key, Claims{Kid: kid, Sub: "ed25519:me", Role: "feeder"}), time.Now()); err != nil {
		t.Errorf("the feed replaced an operator's token: %v", err)
	}
	if p.auth.isRevoked("ed25519:me") {
		t.Error("replacing a token revoked its key")
	}
	node := *p.auth // a copy, since the open stream's watcher reads p.auth
	node.spared = map[string]bool{"ed25519:me": true}
	if _, err := node.verify(old, time.Now()); err != nil {
		t.Errorf("the feed replaced a node's token: %v", err)
	}
	setFeed(t, p, `{"complete":true,"subs":{}}`, time.Now())
	if _, err := p.auth.verify(old, time.Now()); err != nil {
		t.Errorf("a token stayed refused after the feed left its replacement out: %v", err)
	}
}

func TestFeedReplacementFormats(t *testing.T) {
	s, err := parseEntitlementFeed([]byte(`{"complete":true,"subs":{},"replaced":{"ed25519:k":100,"mldsa44:h":200,"ed25519:zero":0,"ed25519:null":null,"ed25519:text":"1","acct:x":100,"station-42":100,"ed25519:ms":1796083200000}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.replaced) != 2 || s.replaced["ed25519:k"] != 100 || s.replaced["mldsa44:h"] != 200 {
		t.Errorf("replacements: %v", s.replaced)
	}
	// A clock a little ahead of this one is fine. One further ahead would lock the key out until this clock caught up.
	soon, late := time.Now().Add(replacementSkew-time.Minute).Unix(), time.Now().Add(replacementSkew+time.Minute).Unix()
	s, err = parseEntitlementFeed([]byte(fmt.Sprintf(`{"complete":true,"subs":{},"replaced":{"ed25519:soon":%d,"ed25519:late":%d}}`, soon, late)))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.replaced) != 1 || s.replaced["ed25519:soon"] != soon {
		t.Errorf("replacements ahead of the clock: %v", s.replaced)
	}
	for _, body := range []string{
		`{"complete":true,"subs":{},"replaced":[]}`,
		`{"complete":true,"subs":{},"replaced":null}`,
		`{"complete":true,"subs":{},"replaced":{"ed25519:k":1,"ed25519:k":2}}`,
	} {
		if _, err := parseEntitlementFeed([]byte(body)); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}
