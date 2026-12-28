package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// readAccess shuts the access log down and reads back every line it wrote.
// raw leaves out the fields that differ on every run, so tests can search it for leaked digits: a nanosecond timestamp, a slow request's milliseconds, or a client hash under a random salt can contain a tile number or coordinate by chance.
func readAccess(t *testing.T, p *Pipeline, dir string) (lines []accessLine, raw string) {
	t.Helper()
	p.access.shutdown()
	files, _ := filepath.Glob(filepath.Join(dir, "access", "v1", "*", "*", "*", "*.gz"))
	if len(files) == 0 {
		t.Fatal("no access log written")
	}
	var all strings.Builder
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			t.Fatal(err)
		}
		zr, err := gzip.NewReader(fh)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(zr)
		sc.Buffer(nil, 1<<20) // a subscription's vessels can outgrow the default line
		for sc.Scan() {
			all.WriteString(stableAccessLine(t, sc.Bytes()))
			var l accessLine
			if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
				t.Fatalf("%v: %s", err, sc.Text())
			}
			lines = append(lines, l)
		}
		if err := sc.Err(); err != nil {
			t.Fatal(err)
		}
		fh.Close()
	}
	return lines, all.String()
}

// Run-to-run noise is left out of the searched text, and a leak in any other field stays in it.
func TestStableAccessLine(t *testing.T) {
	got := stableAccessLine(t, []byte(`{"t":"2026-11-25T02:16:32.953030274Z","ms":9530.5,"client":"3f9530ab17361c0d","path":"/a&b","x\"ms":9530}`))
	if strings.Contains(got, "2026") || strings.Contains(got, "17361") || strings.Contains(got, "9530.5") {
		t.Errorf("noise kept: %s", got)
	}
	if !strings.Contains(got, `"x\"ms":9530`) || !strings.Contains(got, `"/a&b"`) {
		t.Errorf("another field changed: %s", got)
	}
	if got := stableAccessLine(t, []byte(`{"client":"anon:203.0.113.77"}`)); !strings.Contains(got, "203.0.113.77") {
		t.Errorf("an unhashed client was dropped: %s", got)
	}
}

var clientHash = regexp.MustCompile(`^[0-9a-f]{16}$`)

// stableAccessLine re-encodes one line without its t and ms fields or a hashed client, keeping every other field, known or not. A client that is not a hash stays, so the leak checks still see it.
func stableAccessLine(t *testing.T, line []byte) string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	var fields map[string]any
	if err := dec.Decode(&fields); err != nil {
		t.Fatalf("%v: %s", err, line)
	}
	delete(fields, "t")
	delete(fields, "ms")
	if c, ok := fields["client"].(string); ok && clientHash.MatchString(c) {
		delete(fields, "client")
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(fields); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestAccessLog(t *testing.T) {
	p := testPipeline(t)
	noAuth = false
	defer func() { noAuth = true }()
	dir := t.TempDir()
	p.access = newAccessArchive(dir, nil)
	kid, priv := testIssuer(t, p)
	tok, _ := signToken(priv, Claims{Kid: kid, Sub: "fleet-co", Role: "partner", Exp: time.Now().Add(time.Hour).Unix()})
	h := httpHandler(p)

	// Through Caddy, with a token in the query and a page URL that carries one too.
	r := httptest.NewRequest("GET", "/v1/vessels?bbox=59,10,60,11&key="+tok, nil)
	r.RemoteAddr = "127.0.0.1:5000"
	r.Header.Set("X-Forwarded-For", "203.0.113.77")
	r.Header.Set("X-Request-Id", "req-1")
	r.Header.Set("User-Agent", "maplibre-test")
	r.Header.Set("Referer", "https://charts.example/map?key="+tok+"#z5")
	h.ServeHTTP(httptest.NewRecorder(), r)

	// Straight to the server, anonymous, naming its own request id; and a tile, by the route pattern.
	r = httptest.NewRequest("GET", "/v1/vessels/tiles/3/4/2", nil)
	r.RemoteAddr = "198.51.100.9:6000"
	r.Header.Set("X-Request-Id", "forged")
	h.ServeHTTP(httptest.NewRecorder(), r)

	lines, raw := readAccess(t, p, dir)
	if strings.Contains(raw, tok) || strings.Contains(raw, "203.0.113.77") || strings.Contains(raw, "198.51.100.9") || strings.Contains(raw, "anon:") {
		t.Fatalf("a token or a full address reached the log:\n%s", raw)
	}
	if len(lines) != 2 {
		t.Fatalf("%d lines:\n%s", len(lines), raw)
	}
	a, b := lines[0], lines[1]
	if a.Route != "/v1/vessels" || a.Query != "bbox=59.0%2C10.0%2C60.0%2C11.0" || a.Status != 200 || a.Bytes == 0 || a.Ms <= 0 {
		t.Errorf("request: %+v", a)
	}
	if a.ID != "req-1" || a.Sub != "fleet-co" || a.Role != "partner" || a.UA != "maplibre-test" || a.Referer != "https://charts.example/map" {
		t.Errorf("caller: %+v", a)
	}
	if a.Net != "203.0.113.0/24" || len(a.Client) != 16 {
		t.Errorf("client: %q %q", a.Net, a.Client)
	}
	if b.Route != "/v1/vessels/tiles/{z}/{x}/{y}" || b.Path != "/v1/vessels/tiles/3/4/2" || b.ID != "" || b.Sub != "" || b.Role != "" {
		t.Errorf("anonymous tile: %+v", b)
	}
	if b.Net != "198.51.100.0/24" || b.Client == a.Client {
		t.Errorf("anonymous client: %q %q", b.Net, b.Client)
	}
	if _, err := time.Parse(time.RFC3339Nano, a.T); err != nil {
		t.Errorf("t: %v", err)
	}
}

// A search from the visitor's position, the view, and a deep tile are all logged to about 10 km.
func TestAccessLogCoarsensLocations(t *testing.T) {
	p := testPipeline(t)
	dir := t.TempDir()
	p.access = newAccessArchive(dir, nil)
	h := httpHandler(p)
	for _, target := range []string{
		"/v1/vessels?q=nordic&around=10.73519,59.91272",
		"/v1/vessels?bbox=59.91234,10.71234,59.93456,10.75678",
		"/v1/vessels/tiles/15/17361/9530",
		"/v1/vessels/tiles/5/16/9",
	} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", target, nil))
	}
	lines, raw := readAccess(t, p, dir)
	for _, precise := range []string{"10.735", "59.912", "59.934", "10.756", "17361", "9530"} {
		if strings.Contains(raw, precise) {
			t.Errorf("%s reached the log:\n%s", precise, raw)
		}
	}
	got := map[string]accessLine{}
	for _, l := range lines {
		got[l.Path+"?"+l.Query] = l
	}
	for _, want := range []string{
		"/v1/vessels?around=10.7%2C59.9&q=nordic",
		"/v1/vessels?bbox=59.9%2C10.7%2C59.9%2C10.8",
		"/v1/vessels/tiles/12/2170/1191?",
		"/v1/vessels/tiles/5/16/9?",
	} {
		if _, ok := got[want]; !ok {
			t.Errorf("no line %s in %v", want, slices.Collect(maps.Keys(got)))
		}
	}
	if l := got["/v1/vessels/tiles/12/2170/1191?"]; l.Z != 15 {
		t.Errorf("deep tile zoom %d, want 15", l.Z)
	}
}

// No token or precise tile reaches the log by another parameter name, a path, a header, or an unrouted tile URL.
func TestAccessLogLeaksNothing(t *testing.T) {
	p := testPipeline(t)
	dir := t.TempDir()
	p.access = newAccessArchive(dir, nil)
	h := httpHandler(p)
	const tok = "ak1.eyJzdWIiOiJsZWFrIn0.c2ln"
	for _, target := range []string{
		"/v1/vessels?bbox=59,10,60,11&token=" + tok + "&Key=" + tok + "&api_key=" + tok,
		"/v1/vessels/" + tok,
		"/v1/vessels/tiles/15/17361/9530.pbf",
		"/v1/vessels/tiles/15/17361/9530/",
		"/v1/vessels/tiles/fifteen/x/y",
		"//v1/vessels/tiles/15/17361/9530",
		"/ais/v1/vessels/tiles/15/17361/9530.pbf",
		"/v1/vessels/tiles/tiles.json15/17361/9530.pbf",
		"/v1/vessels/59.91234,10.73456",
		"/v1/vessels/imo9241061/track",
		"/v1/stations/15/17361/9530",
		"/v1/stations/station:ed25519:abc/n2k",
		"/59.91234,10.73456/x",
	} {
		r := httptest.NewRequest("GET", target, nil)
		r.Header.Set("User-Agent", "client/1 key="+tok)
		r.Header.Set("Origin", "https://"+tok+".example")
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	lines, raw := readAccess(t, p, dir)
	for _, leak := range []string{"eyJzdWIiOiJsZWFrIn0", "17361", "9530", "token=", "Key=", "api_key=", "59.91", "10.73"} {
		if strings.Contains(raw, leak) {
			t.Errorf("%s reached the log:\n%s", leak, raw)
		}
	}
	paths := map[string]int{}
	for _, l := range lines {
		paths[l.Path] = l.Z
	}
	if z, ok := paths["/v1/vessels/tiles/12/2170/1191"]; !ok || z != 15 {
		t.Errorf("a .pbf tile was not logged coarse: %v", paths)
	}
	if _, ok := paths["/v1/vessels/tiles/invalid"]; !ok {
		t.Errorf("a junk tile path was not logged as invalid: %v", paths)
	}
	for _, want := range []string{"/v1/vessels/x", "/v1/vessels/IMO9241061/track", "/v1/stations/x", "/x", "/v1/stations/station:ed25519:abc/n2k"} {
		if _, ok := paths[want]; !ok {
			t.Errorf("no line for %s: %v", want, paths)
		}
	}
}

func TestClientNet(t *testing.T) {
	for ip, want := range map[string]string{
		"203.0.113.77":        "203.0.113.0/24",
		"::ffff:203.0.113.77": "203.0.113.0/24",
		"2001:db8:1:2::5":     "2001:db8:1::/48",
		"not an address":      "",
	} {
		if got, _ := clientNet(ip); got != want {
			t.Errorf("clientNet(%q) = %q, want %q", ip, got, want)
		}
	}
	_, v4 := clientNet("203.0.113.77")
	_, mapped := clientNet("::ffff:203.0.113.77")
	if v4 != mapped {
		t.Error("a mapped address hashes apart from its IPv4 form")
	}
	if v4[:12] == strings.TrimPrefix(udpStation("203.0.113.77"), "udp:") {
		t.Error("the access hash matches the UDP station id")
	}
}

// The access log uploads to a bucket of its own, never the archive's, which is meant to become public.
func TestAccessLogNeverUsesTheArchiveBucket(t *testing.T) {
	t.Setenv("R2_ACCOUNT_ID", "acct")
	t.Setenv("R2_ACCESS_KEY_ID", "id")
	t.Setenv("R2_SECRET_ACCESS_KEY", "secret")
	t.Setenv("R2_BUCKET", "ais-archive")
	for bucket, want := range map[string]string{"": "", "ais-archive": "", "ais-access": "ais-access"} {
		t.Setenv("ACCESS_BUCKET", bucket)
		got := ""
		if c := accessStoreFromEnv(); c != nil {
			got = c.bucket
		}
		if got != want {
			t.Errorf("ACCESS_BUCKET=%q uploads to %q, want %q", bucket, got, want)
		}
	}
}

// Without a bucket the access log keeps its hours on disk only for accessRetention.
func TestAccessLogExpiresWithoutABucket(t *testing.T) {
	dir := t.TempDir()
	a := newAccessArchive(dir, nil)
	old, recent := filepath.Join(dir, "access", "v1", "old.gz"), filepath.Join(dir, "access", "v1", "recent.gz")
	os.MkdirAll(filepath.Dir(old), 0o755)
	for _, f := range []string{old, recent} {
		os.WriteFile(f, []byte("x"), 0o644)
	}
	stale := time.Now().Add(-accessRetention - time.Hour)
	os.Chtimes(old, stale, stale)
	other := filepath.Join(dir, "CC0-1.0", "station", "x", "old.gz") // another archive's hour, should ACCESS_DIR cover it
	os.MkdirAll(filepath.Dir(other), 0o755)
	os.WriteFile(other, []byte("x"), 0o644)
	os.Chtimes(other, stale, stale)
	a.sweep()
	if _, err := os.Stat(other); err != nil {
		t.Errorf("expiry reached outside access/: %v", err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("an hour past retention survived the sweep")
	}
	if _, err := os.Stat(recent); err != nil {
		t.Errorf("a recent hour was deleted: %v", err)
	}
	a.shutdown()
}

// A full queue drops lines rather than holding up the request.
func TestAccessLogDropsWhenBehind(t *testing.T) {
	p := testPipeline(t)
	p.access = &archive{dir: "x", ch: make(chan Reception, 1)} // no writer draining it
	r, n := withAccessNote(httptest.NewRequest("GET", "/health", nil))
	p.logAccess(r, n, "/health", 200, 0, time.Now(), time.Now())
	p.logAccess(r, n, "/health", 200, 0, time.Now(), time.Now())
	if p.accessDropped.Load() != 1 {
		t.Fatalf("dropped %d", p.accessDropped.Load())
	}
}

// A request that finishes after the access log shut down is counted, not left in a queue nothing reads.
func TestAccessLogCountsLinesAfterShutdown(t *testing.T) {
	p := testPipeline(t)
	p.access = newAccessArchive(t.TempDir(), nil)
	p.access.shutdown()
	r, n := withAccessNote(httptest.NewRequest("GET", "/health", nil))
	p.logAccess(r, n, "/health", 200, 0, time.Now(), time.Now())
	if p.accessDropped.Load() != 1 {
		t.Fatalf("dropped %d after shutdown", p.accessDropped.Load())
	}
}

// subscribeLines are the subscriptions among lines.
func subscribeLines(lines []accessLine) (out []accessLine) {
	for _, l := range lines {
		if strings.HasSuffix(l.Route, subscribeSuffix) {
			out = append(out, l)
		}
	}
	return out
}

func TestAccessLogSubscriptions(t *testing.T) {
	p := testPipeline(t)
	noAuth = false
	defer func() { noAuth = true }()
	dir := t.TempDir()
	p.access = newAccessArchive(dir, nil)
	kid, priv := testIssuer(t, p)
	tok, _ := signToken(priv, Claims{Kid: kid, Sub: "fleet-co", Role: "partner", Exp: time.Now().Add(time.Hour).Unix()})
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dial := func(path string) *websocket.Conn {
		t.Helper()
		c, _, err := websocket.Dial(ctx, srv.URL+path, &websocket.DialOptions{HTTPHeader: http.Header{"X-Request-Id": {"req-" + path[:3]}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.CloseNow() })
		return c
	}
	read := func(c *websocket.Conn) string {
		t.Helper()
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	send := func(c *websocket.Conn, frame string) {
		t.Helper()
		if err := c.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
			t.Fatal(err)
		}
	}
	// An unknown frame is answered once every frame before it is handled.
	settle := func(c *websocket.Conn) {
		t.Helper()
		send(c, `{"type":"sync"}`)
		for !strings.Contains(read(c), "unknown type") {
		}
	}

	v0 := dial("/v0/stream")
	send(v0, `{"APIKey":"`+tok+`","BoundingBoxes":[[[60.01234,11],[59,10]]],"FiltersShipMMSI":["257000002","257000001"]}`)
	read(v0) // the confirmation

	v1 := dial("/v1/stream?key=" + tok)
	send(v1, `{"type":"subscribe","bbox":[[59.91234,10.71234,60.5,11.5]]}`)
	send(v1, `{"type":"subscribe","bbox":[[59.91235,10.71235,60.5,11.5]]}`) // the same once rounded
	send(v1, `{"type":"subscribe","bbox":[[5,5,6,6],[1,1,2,2]],"mmsi":[257000001]}`)
	send(v1, `{"type":"subscribe"}`)
	settle(v1)

	anon := dial("/v1/stream")
	send(anon, `{"type":"subscribe","bbox":[[-90,-180,90,180]]}`) // refused: past the area cap
	send(anon, `{"type":"subscribe","bbox":[[40,-70,41,-69]]}`)
	settle(anon)

	res, err := http.Get(srv.URL + "/v1/stream?bbox=59.91234,10.71234,60,11&key=" + tok)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	bufio.NewReader(res.Body).ReadString('\n') // the welcome, sent after the line

	listening := func() int {
		p.smu.RLock()
		defer p.smu.RUnlock()
		return len(p.subs)
	}
	before := listening()
	dial("/v1/nmea?bbox=30.04321,20,31,21&key=" + tok)
	for listening() == before { // it joins the fan-out after its line is written
		if ctx.Err() != nil {
			t.Fatal("the nmea stream never opened")
		}
		time.Sleep(time.Millisecond)
	}

	// Read while every stream is still open, as at a restart.
	lines, raw := readAccess(t, p, dir)
	for _, leak := range []string{tok, "127.0.0.1", "anon:", "60.012", "59.912", "10.712", "30.043"} {
		if strings.Contains(raw, leak) {
			t.Errorf("%s reached the log:\n%s", leak, raw)
		}
	}
	var got []string
	for _, l := range subscribeLines(lines) {
		q, _ := url.QueryUnescape(l.Query)
		got = append(got, strings.Join([]string{l.Route, l.Path, l.ID, l.Sub, l.Role, strconv.Itoa(l.Status), q, strconv.Itoa(l.Vessels)}, " "))
	}
	want := []string{
		"/v0/stream#subscribe /v0/stream req-/v0 fleet-co partner 101 bbox=59.0,10.0,60.0,11.0 2",
		"/v1/stream#subscribe /v1/stream req-/v1 fleet-co partner 101 bbox=59.9,10.7,60.5,11.5 0",
		"/v1/stream#subscribe /v1/stream req-/v1 fleet-co partner 101 bbox=1.0,1.0,2.0,2.0&bbox=5.0,5.0,6.0,6.0 1",
		"/v1/stream#subscribe /v1/stream req-/v1 fleet-co partner 101  0",
		"/v1/stream#subscribe /v1/stream req-/v1   101 bbox=40.0,-70.0,41.0,-69.0 0",
		"/v1/stream#subscribe /v1/stream  fleet-co partner 200 bbox=59.9,10.7,60.0,11.0 0",
		"/v1/nmea#subscribe /v1/nmea req-/v1 fleet-co partner 101 bbox=30.0,20.0,31.0,21.0 0",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A line says what the stream accepted, not what the URL held.
func TestAccessLogSubscriptionMatchesTheStream(t *testing.T) {
	p := testPipeline(t)
	dir := t.TempDir()
	p.access = newAccessArchive(dir, nil)
	h := httpHandler(p)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // each stream ends as soon as it is accepted
	for _, target := range []string{
		"/v1/stream?bbox=60,11,59,-0.01&snapshot=1&q=59.91234,10.71234",
		"/v1/stream?mmsi=257000002,257000001&mmsi=257000003",
		"/v1/stream?imo=9241061",
	} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", target, nil).WithContext(ctx))
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	c, _, err := websocket.Dial(context.Background(), srv.URL+"/v1/nmea?bbox=1,1,2,2&mmsi=257000001", nil)
	if err != nil {
		t.Fatal(err)
	}
	c.Close(websocket.StatusNormalClosure, "") // answered only after the line is written

	lines, _ := readAccess(t, p, dir)
	var got []string
	for _, l := range subscribeLines(lines) {
		q, _ := url.QueryUnescape(l.Query)
		got = append(got, q+" "+strconv.Itoa(l.Vessels))
	}
	want := []string{"bbox=59.0,0.0,60.0,11.0 0", " 2", " 1", "bbox=1.0,1.0,2.0,2.0 0"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

// Neither a socket that resubscribes in a loop nor an outsized frame or header can fill the disk.
func TestAccessLogBoundsSubscriptions(t *testing.T) {
	p := testPipeline(t)
	dir := t.TempDir()
	p.access = newAccessArchive(dir, nil)
	subscriptionLogLimit = newLimiter("subscription_log", 3)
	defer func() { subscriptionLogLimit = newLimiter("subscription_log", httpPerMinute) }()
	r := httptest.NewRequest("GET", "/v1/stream", nil)
	r.Pattern = "/v1/stream"
	r.Header.Set("User-Agent", strings.Repeat("a", 10*maxLoggedHeader))
	s := subscriptionLog{p: p, r: r}
	points := []bbox{{math.MaxFloat64, 5, math.MaxFloat64, 5}}
	for i := range 3 * maxLoggedBoxes {
		lat := float64(i) / 10
		points = append(points, bbox{lat, 5, lat, 5})
	}
	var vessels []uint32
	for i := range uint32(2 * maxLoggedVessels) {
		vessels = append(vessels, 200000000+i)
	}
	c := &Claims{Role: "anonymous"}
	s.accepted(c, 101, points, vessels, vessels)
	for i := range uint32(10) {
		s.accepted(c, 101, nil, []uint32{i}, nil)
	}
	if n := p.accessCapped.Load(); n != 8 {
		t.Errorf("%d counted as capped, want 8", n)
	}
	if n := p.accessDropped.Load(); n != 0 {
		t.Errorf("%d counted as dropped by a writer that kept up", n)
	}
	lines, _ := readAccess(t, p, dir)
	if len(lines) != 3 {
		t.Fatalf("%d lines, want 3", len(lines))
	}
	q, _ := url.ParseQuery(lines[0].Query)
	if n := len(q["bbox"]); n != maxLoggedBoxes {
		t.Errorf("%d boxes on a line, want %d", n, maxLoggedBoxes)
	}
	if l := lines[0]; l.Vessels != 4*maxLoggedVessels || l.Unplaced != 2*maxLoggedVessels || !l.Truncated {
		t.Errorf("%d vessels, %d unplaced, truncated %v", l.Vessels, l.Unplaced, l.Truncated)
	}
	if n := len(lines[0].UA); n != maxLoggedHeader {
		t.Errorf("%d bytes of user agent, want %d", n, maxLoggedHeader)
	}
}

// Comparing a repeat costs as much as logging it, so repeats count toward the cap.
func TestAccessLogCapsRepeatedSubscriptions(t *testing.T) {
	p := testPipeline(t)
	dir := t.TempDir()
	p.access = newAccessArchive(dir, nil)
	subscriptionLogLimit = newLimiter("subscription_log", 3)
	defer func() { subscriptionLogLimit = newLimiter("subscription_log", httpPerMinute) }()
	s := subscriptionLog{p: p, r: httptest.NewRequest("GET", "/v1/stream", nil)}
	for range 10 {
		s.accepted(&Claims{Role: "anonymous"}, 101, nil, []uint32{1}, nil)
	}
	if n := p.accessCapped.Load(); n != 7 {
		t.Errorf("%d counted as capped, want 7", n)
	}
	if lines, _ := readAccess(t, p, dir); len(lines) != 1 {
		t.Errorf("%d lines, want 1", len(lines))
	}
}

// A subscription past the caps says so, and a change past them is still a new subscription.
func TestAccessLogMarksTruncatedSubscriptions(t *testing.T) {
	var boxes []bbox
	for i := range maxLoggedBoxes + 2 {
		lat := 10 + float64(i)/10
		boxes = append(boxes, bbox{lat, 5, lat, 5})
	}
	var ids []uint32
	for i := range uint32(maxLoggedVessels + 2) {
		ids = append(ids, 200000000+i)
	}
	const b, v = maxLoggedBoxes, maxLoggedVessels
	for name, ask := range map[string]func(s *subscriptionLog, c *Claims, n int){
		"bbox": func(s *subscriptionLog, c *Claims, n int) { s.accepted(c, 101, boxes[:b+n], nil, nil) },
		"mmsi": func(s *subscriptionLog, c *Claims, n int) { s.accepted(c, 101, nil, ids[:v+n], nil) },
		"imo":  func(s *subscriptionLog, c *Claims, n int) { s.accepted(c, 101, nil, nil, ids[:v+n]) },
	} {
		t.Run(name, func(t *testing.T) {
			p := testPipeline(t)
			dir := t.TempDir()
			p.access = newAccessArchive(dir, nil)
			s := subscriptionLog{p: p, r: httptest.NewRequest("GET", "/v1/stream", nil)}
			c := &Claims{Role: "anonymous"}
			for _, n := range []int{0, 1, 2, 2} { // the last is a repeat
				ask(&s, c, n)
			}
			lines, _ := readAccess(t, p, dir)
			var got []bool
			for _, l := range lines {
				got = append(got, l.Truncated)
				if l.Query != lines[0].Query { // a cut line keeps the first of the sorted list, all the uncut one held
					t.Errorf("a cut line kept %.80s, want %.80s", l.Query, lines[0].Query)
				}
			}
			if want := []bool{false, true, true}; !slices.Equal(got, want) {
				t.Errorf("truncated %v, want %v", got, want)
			}
		})
	}
}

func TestSubscriptionQueryStaysOnTheGlobe(t *testing.T) {
	got := subscriptionQuery([]bbox{{-math.MaxFloat64, -400, math.MaxFloat64, 400}})["bbox"]
	if want := []string{"-90.0,-180.0,90.0,180.0"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A subscription the writer had no room for is logged when the client asks again.
func TestAccessLogRetriesADroppedSubscription(t *testing.T) {
	p := testPipeline(t)
	p.access = &archive{dir: "x", ch: make(chan Reception, 1)} // no writer draining it
	s := subscriptionLog{p: p, r: httptest.NewRequest("GET", "/v1/stream", nil)}
	c := &Claims{Role: "anonymous"}
	s.accepted(c, 101, nil, []uint32{1}, nil)
	s.accepted(c, 101, nil, []uint32{2, 3}, nil) // dropped
	<-p.access.ch
	s.accepted(c, 101, nil, []uint32{2, 3}, nil)
	select {
	case rx := <-p.access.ch:
		if !strings.Contains(rx.Body, `"vessels":2`) {
			t.Errorf("logged %s", rx.Body)
		}
	default:
		t.Error("the subscription was not logged again")
	}
}

func TestAccessLogLeavesOutTheProbe(t *testing.T) {
	p := testPipeline(t)
	p.access = &archive{dir: "x", ch: make(chan Reception, 1)}
	p.probeKey = newProbeKey()
	r := httptest.NewRequest("GET", "/v1/stream", nil)
	r.Header.Set("Authorization", "Bearer "+p.probeKey)
	(&subscriptionLog{p: p, r: r}).accepted(&Claims{Role: "anonymous"}, 101, nil, nil, nil)
	if n := len(p.access.ch); n != 0 {
		t.Errorf("%d lines for the probe", n)
	}
}

func TestPlaceVessels(t *testing.T) {
	at := func(mmsi, imo uint32, lat, lon float64) record {
		return record{mmsi: mmsi, v: &vessel{IMO: imo, HasPos: true, Lat: lat, Lon: lon}}
	}
	find := func(q recordQuery) ([]record, error) {
		switch {
		case q.mmsis != nil && q.imos != nil:
			t.Error("one query for both kinds matches only vessels in both lists")
			return nil, nil
		case q.imos != nil: // most recently heard first
			return []record{{mmsi: 257000005, v: &vessel{IMO: 9241061}}, at(257000006, 9241061, 48.9, -123.1), at(257000007, 9241061, 10.5, 10.5)}, nil
		}
		return []record{at(257000001, 0, 48.4, -123.5), at(257000002, 0, -0.5, 0.5), {mmsi: 257000003, v: &vessel{}}}, nil
	}
	cells, unplaced, err := placeVessels(find, []uint32{257000001, 257000002, 257000003, 257000004}, []uint32{9241061})
	if want := map[string]int{"48,-124": 2, "-1,0": 1}; err != nil || !maps.Equal(cells, want) || unplaced != 2 {
		t.Errorf("cells %v, %d unplaced, %v; want %v, 2 unplaced", cells, unplaced, err, want)
	}
}

func TestAccessLogNamesNoVessels(t *testing.T) {
	for _, role := range []string{"partner", "personal", "anonymous"} {
		t.Run(role, func(t *testing.T) {
			p := testPipeline(t)
			dir := t.TempDir()
			p.access = newAccessArchive(dir, nil)
			p.vmu.Lock()
			p.putVesselLocked(257000001, &vessel{HasPos: true, Lat: 48.4, Lon: -123.5})
			p.putVesselLocked(257000002, &vessel{HasPos: true, Lat: 59.9, Lon: 10.7, IMO: 9241061})
			p.vmu.Unlock()
			s := subscriptionLog{p: p, r: httptest.NewRequest("GET", "/v1/stream", nil)}
			s.accepted(&Claims{Role: role, Sub: "someone"}, 101, nil, []uint32{257000001, 257000004, 257000001}, []uint32{9241061})

			lines, raw := readAccess(t, p, dir)
			for _, number := range []string{"257000001", "257000002", "257000004", "9241061"} {
				if strings.Contains(raw, number) {
					t.Errorf("%s reached the log:\n%s", number, raw)
				}
			}
			l := lines[0]
			if want := map[string]int{"48,-124": 1, "59,10": 1}; l.Vessels != 3 || l.Unplaced != 1 || !maps.Equal(l.Cells, want) {
				t.Errorf("%d vessels, %d unplaced, cells %v; want 3, 1, %v", l.Vessels, l.Unplaced, l.Cells, want)
			}
		})
	}
}

// A stream's URL is logged when it closes, after its subscription's own line.
func TestAccessLogStreamRequestNamesNoVessels(t *testing.T) {
	p := testPipeline(t)
	dir := t.TempDir()
	p.access = newAccessArchive(dir, nil)
	h := httpHandler(p)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, target := range []string{"/v1/stream?mmsi=257000001&bbox=59,10,60,11", "/v1/stream?imo=9241061", "/v1/nmea?bbox=1,1,2,2&mmsi=257000001", "/v0/stream?mmsi=257000001", "/v1/stream/?mmsi=257000001", "/v1/vessels?mmsi=257000001"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", target, nil).WithContext(ctx))
	}
	lines, _ := readAccess(t, p, dir)
	requests := 0
	for _, l := range lines {
		named := strings.Contains(l.Query, "257000001") || strings.Contains(l.Query, "9241061")
		if want := l.Route == "/v1/vessels"; named != want {
			t.Errorf("%s?%s names a vessel: %v, want %v", l.Route, l.Query, named, want)
		}
		if !strings.HasSuffix(l.Route, subscribeSuffix) {
			requests++
		}
	}
	if requests != 6 {
		t.Errorf("%d request lines, want 6", requests)
	}
}

// The record answers for vessels the cache has dropped.
func TestAccessLogPlacesVesselsFromTheRecord(t *testing.T) {
	p := testPipeline(t)
	st, err := openStore(filepath.Join(t.TempDir(), "vessels.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.db.Close()
	st.mirror.file([]record{{mmsi: 257000001, v: &vessel{HasPos: true, Lat: 48.4, Lon: -123.5}}})
	p.store = st
	var l accessLine
	l.follow(p.findVessels, []uint32{257000001}, nil)
	if l.Cells["48,-124"] != 1 || l.Unplaced != 0 {
		t.Errorf("cells %v, %d unplaced", l.Cells, l.Unplaced)
	}
}

func TestAccessLogSurvivesAnUnreadableRecord(t *testing.T) {
	var l accessLine
	l.follow(func(recordQuery) ([]record, error) { return nil, os.ErrClosed }, []uint32{257000001}, nil)
	if l.Vessels != 1 || l.Cells != nil || l.Unplaced != 0 {
		t.Errorf("%+v", l)
	}
}

// Two lists that look the same on a line are still two subscriptions.
func TestAccessLogTellsUnplacedListsApart(t *testing.T) {
	p := testPipeline(t)
	dir := t.TempDir()
	p.access = newAccessArchive(dir, nil)
	s := subscriptionLog{p: p, r: httptest.NewRequest("GET", "/v1/stream", nil)}
	for _, mmsi := range []uint32{1, 2, 2} {
		s.accepted(&Claims{Role: "anonymous"}, 101, nil, []uint32{mmsi}, nil)
	}
	if lines, _ := readAccess(t, p, dir); len(lines) != 2 {
		t.Errorf("%d lines, want 2", len(lines))
	}
}
