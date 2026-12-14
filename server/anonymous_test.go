package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// With ANONYMOUS_ACCESS off, nothing that serves data answers a request with no token, a token still works, the
// server's own probe still reaches the stream, and the routes monitoring needs stay open.
func TestAnonymousAccessOff(t *testing.T) {
	p := testPipeline(t)
	noAuth, anonymousAccess = false, false
	defer func() { noAuth, anonymousAccess = true, true }()
	kid, priv := testIssuer(t, p)
	p.probeKey = newProbeKey()
	tok, _ := signToken(priv, Claims{Kid: kid, Sub: "backend", Role: "partner", Exp: time.Now().Add(time.Hour).Unix()})
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	status := func(path, token string) int {
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	// Every route is refused unless it is listed here with the reason it is not, so a route added later is
	// checked without anyone remembering to add it.
	open := map[string]string{
		"/health":                              "monitoring",
		"/metrics":                             "monitoring; the proxy keeps it off the internet",
		"/robots.txt":                          "no data",
		"/v1/keys":                             "mints personal tokens while PERSONAL_ISSUER_KEY is set, and is documented to",
		"/v1/receive":                          "takes data, and always needed a token to",
		"/v0/stream":                           "always needed an APIKey in its first frame",
		"/v1/admin/stations/{station_id}/name": "authorized by its own signature",
	}
	fill := strings.NewReplacer("{mmsi}", "257000000", "{z}", "0", "{x}", "0", "{y}", "0")
	for pat := range routes(p) {
		if _, ok := open[pat]; ok {
			continue
		}
		if got := status(fill.Replace(pat), ""); got != http.StatusUnauthorized {
			t.Errorf("GET %s with no token: %d, want 401", pat, got)
		}
	}
	if got := status("/v1/vessels?bbox=59,10,60,11", "ak1.bad.token"); got != http.StatusUnauthorized {
		t.Errorf("a bad token: %d, want 401", got)
	}
	if got := status("/v1/coverage/tiles/0/0/0", "ak1.bad.token"); got != http.StatusUnauthorized {
		t.Errorf("a bad token on a coverage tile: %d, want 401", got)
	}
	for _, path := range []string{"/v1/vessels?bbox=59,10,60,11", "/v1/stats", "/v1/vessels/tiles/0/0/0"} {
		if got := status(path, tok); got != http.StatusOK {
			t.Errorf("GET %s with a token: %d, want 200", path, got)
		}
	}
	for _, path := range []string{"/health", "/metrics", "/robots.txt"} {
		if got := status(path, ""); got == http.StatusUnauthorized {
			t.Errorf("GET %s with no token: 401, but it must stay open", path)
		}
	}
	if got := status("/v1/vessels?bbox=59,10,60,11", p.probeKey); got != http.StatusOK {
		t.Errorf("the probe key: %d, want the anonymous tier's 200", got)
	}
	if got := status("/v1/vessels?bbox=59,10,60,11", "probe."+strings.Repeat("0", 64)); got != http.StatusUnauthorized {
		t.Errorf("a guessed probe key: %d, want 401", got)
	}

	first := func(header http.Header) map[string]any {
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream", &websocket.DialOptions{HTTPHeader: header})
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		_, msg, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var f map[string]any
		json.Unmarshal(msg, &f)
		return f
	}
	if f := first(nil); f["type"] != "error" || f["error"] != errTokenRequired.Error() {
		t.Errorf("a socket with no token: %v, want the token-required error", f)
	}
	if f := first(http.Header{"Authorization": {"Bearer " + tok}}); f["type"] != "welcome" || f["role"] != "partner" {
		t.Errorf("a socket with a token: %v, want a partner welcome", f)
	}
	if f := first(http.Header{"Authorization": {"Bearer " + p.probeKey}}); f["type"] != "welcome" || f["role"] != "anonymous" {
		t.Errorf("the probe's socket: %v, want an anonymous welcome", f)
	}
}

// With no probe running there is no probe key, and an empty token must not match it.
func TestNoProbeKeyMatchesNothing(t *testing.T) {
	p := testPipeline(t)
	if p.isProbe("") || p.isProbe("probe.") {
		t.Error("a pipeline with no probe key accepted one")
	}
}

// An MQTT feeder sends its token in CONNECT, after an upgrade request that carries none. That request must
// not be refused as anonymous, or a receiver could not feed a server with ANONYMOUS_ACCESS off.
func TestAnonymousAccessOffKeepsMQTTFeeders(t *testing.T) {
	p := testPipeline(t)
	noAuth, anonymousAccess = false, false
	defer func() { noAuth, anonymousAccess = true, true }()
	kid, priv := testIssuer(t, p)
	feeder, _ := signToken(priv, Claims{Kid: kid, Sub: "st-9", Role: "feeder", Exp: time.Now().Add(time.Hour).Unix()})
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()

	for _, c := range []struct {
		name, pass string
		code       byte
	}{
		{"a feeder token in CONNECT", feeder, mqttAccepted},
		{"no credentials", "", mqttBadCredentials},
	} {
		m := dialMQTT(t, srv, "")
		user := ""
		if c.pass != "" {
			user = "x"
		}
		m.send(mqttConnect, 0, connectPacket(user, c.pass))
		if pk := m.expect(mqttConnack); pk.body[1] != c.code {
			t.Errorf("%s: connack %d, want %d", c.name, pk.body[1], c.code)
		}
	}
}

// A shared cache keys on the URL, not the token, so while anonymous access is off nothing may be marked public:
// a tile fetched with a token would be handed to the next caller without one.
func TestAnonymousAccessOffAnswersArePrivate(t *testing.T) {
	p := testPipeline(t)
	kid, priv := testIssuer(t, p)
	tok, _ := signToken(priv, Claims{Kid: kid, Sub: "backend", Role: "partner", Exp: time.Now().Add(time.Hour).Unix()})
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	cacheControl := func(path string) string {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %d", path, res.StatusCode)
		}
		if private := strings.HasPrefix(res.Header.Get("Cache-Control"), "private"); private != strings.Contains(strings.Join(res.Header.Values("Vary"), ","), "Authorization") {
			t.Errorf("GET %s: Cache-Control %q with Vary %q; a private answer varies on the token", path, res.Header.Get("Cache-Control"), res.Header.Values("Vary"))
		}
		return res.Header.Get("Cache-Control")
	}
	paths := []string{"/v1/vessels/tiles/0/0/0", "/v1/vessels/tiles.json"}

	noAuth = false
	defer func() { noAuth, anonymousAccess = true, true }()
	for _, path := range paths {
		if cc := cacheControl(path); !strings.HasPrefix(cc, "public") {
			t.Errorf("%s with anonymous access on: Cache-Control %q, want public", path, cc)
		}
	}
	anonymousAccess = false
	for _, path := range paths {
		if cc := cacheControl(path); !strings.HasPrefix(cc, "private") {
			t.Errorf("%s with anonymous access off: Cache-Control %q, want private", path, cc)
		}
	}
	if cacheScope() != "private" {
		t.Error("the coverage answers take their scope from cacheScope, which must be private here")
	}
}

// The server's own probe, dialed as main dials it, reaches the stream of a closed server, so /health holds.
func TestProbeReachesAClosedServer(t *testing.T) {
	p := testPipeline(t)
	noAuth, anonymousAccess = false, false
	defer func() { noAuth, anonymousAccess = true, true }()
	testIssuer(t, p)
	p.probeKey = newProbeKey()
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	saved := probeBoxes
	probeBoxes = []bbox{{49, 0, 50, 1}} // where the sentence below is, and inside the anonymous area cap
	defer func() { probeBoxes = saved }()
	p.probeLast.Store(time.Now().Add(-3 * time.Minute).Unix())
	ctx, cancel := context.WithCancel(context.Background())
	// The probe's stream is anonymous, so it holds an address slot until its socket closes. End it and wait for
	// the slot, or the next test to count this address's streams finds one already open.
	defer func() {
		cancel()
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			addrConns.mu.Lock()
			open := len(addrConns.n)
			addrConns.mu.Unlock()
			if open == 0 {
				return
			}
		}
		t.Error("the probe's stream never released its slot")
	}()
	go p.probeOnce(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream")
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
		p.Ingest(Reception{Source: "t", Station: "t", RecvTime: time.Now(), Body: "!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23"})
		rr := httptest.NewRecorder()
		p.serveHealth(rr, httptest.NewRequest("GET", "/health", nil))
		if rr.Code == 200 {
			return
		}
	}
	t.Fatal("the probe never received an event from a server with anonymous access off")
}

func TestParseAnonymousAccess(t *testing.T) {
	if got, err := parseAnonymousAccess("", false); err != nil || !got {
		t.Errorf("ANONYMOUS_ACCESS unset: %v, %v; want on", got, err)
	}
	for in, want := range map[string]bool{"on": true, "off": false} {
		if got, err := parseAnonymousAccess(in, true); err != nil || got != want {
			t.Errorf("ANONYMOUS_ACCESS=%q: %v, %v; want %v", in, got, err, want)
		}
	}
	// A value meant as "off" must never leave the server open: it is an error, and reads as off until main exits.
	// A line left empty in an env file is one of them.
	for _, in := range []string{"", "0", "false", "OFF", "off ", "no"} {
		if got, err := parseAnonymousAccess(in, true); err == nil || got {
			t.Errorf("ANONYMOUS_ACCESS=%q: %v, %v; want off and an error", in, got, err)
		}
	}
}

func TestAccessConflict(t *testing.T) {
	defer func() { noAuth, anonymousAccess, anonymousAccessErr = true, true, nil }()
	noAuth, anonymousAccess, anonymousAccessErr = true, false, nil
	if accessConflict() == nil {
		t.Error("ANONYMOUS_ACCESS=off beside INSECURE_NO_AUTH=1 must be refused")
	}
	noAuth = false
	if err := accessConflict(); err != nil {
		t.Errorf("ANONYMOUS_ACCESS=off alone: %v", err)
	}
	_, anonymousAccessErr = parseAnonymousAccess("0", true)
	if accessConflict() == nil {
		t.Error("an unreadable ANONYMOUS_ACCESS must be refused")
	}
}

// main itself refuses the access settings it cannot run with, before it opens a socket or a file. The test runs
// main in a copy of this test binary, since each refusal exits the process.
func TestMainRefusesAccessSettings(t *testing.T) {
	if os.Getenv("AISCAST_TEST_RUN_MAIN") == "1" {
		os.Args = os.Args[:1]
		main()
		return
	}
	for _, c := range []struct{ env, want string }{
		{"ALLOW_ANON=1", "ALLOW_ANON is not a setting"},
		{"ALLOW_ANON=0", "ALLOW_ANON is not a setting"},
		{"ALLOW_ANON=", "ALLOW_ANON is not a setting"},
		{"ANONYMOUS_ACCESS=0", "want on or off"},
		{"ANONYMOUS_ACCESS=", "want on or off"},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMainRefusesAccessSettings$")
		cmd.Dir = t.TempDir()
		// Every upstream and store off and loopback ports, so a main that got past the check would touch
		// nothing outside the temporary directory before the timeout stops it.
		cmd.Env = []string{
			"AISCAST_TEST_RUN_MAIN=1", c.env,
			"ADDR=127.0.0.1:0", "UDP_ADDR=127.0.0.1:0", "KYSTVERKET=0", "DIGITRAFFIC=0", "ARCHIVE_DIR=", "ACCESS_DIR=off", "STORE=off",
		}
		out, err := cmd.CombinedOutput()
		timedOut := ctx.Err() != nil
		cancel()
		if timedOut {
			t.Errorf("%s: main kept running:\n%s", c.env, out)
		} else if err == nil || !strings.Contains(string(out), c.want) {
			t.Errorf("%s: main exited %v, want %q:\n%s", c.env, err, c.want, out)
		}
	}
}
