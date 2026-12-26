package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// The sentence openwaters.io/api/ais gives for testing a publisher.
const docsTestSentence = "!AIVDO,1,1,,A,1>VbfMh00jJtG70Ggkv3Q2lt0000,0*3D"

const realMMSI = 257000001 // a vessel every subscription here follows, to show a stream is alive and what it skipped

// echoServer serves p over HTTP and opens streams on it.
type echoServer struct {
	t   *testing.T
	p   *Pipeline
	ctx context.Context
	url string
}

func newEchoServer(t *testing.T, p *Pipeline) *echoServer {
	t.Helper()
	srv := httptest.NewServer(httpHandler(p))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return &echoServer{t, p, ctx, srv.URL}
}

func (s *echoServer) dial(path, tok string) *websocket.Conn {
	s.t.Helper()
	h := http.Header{"User-Agent": {"test/1"}}
	if tok != "" {
		h.Set("Authorization", "Bearer "+tok)
	}
	c, _, err := websocket.Dial(s.ctx, "ws"+strings.TrimPrefix(s.url, "http")+path, &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { c.CloseNow() })
	return c
}

func (s *echoServer) send(c *websocket.Conn, frame string) {
	s.t.Helper()
	if err := c.Write(s.ctx, websocket.MessageText, []byte(frame)); err != nil {
		s.t.Fatal(err)
	}
}

// v1 opens a /v1/stream socket with an accepted subscription, and returns it with a reader of its events' MMSIs.
func (s *echoServer) v1(tok, subscribe string) (*websocket.Conn, func() uint32) {
	s.t.Helper()
	c := s.dial("/v1/stream", tok)
	nextFrame(s.t, s.ctx, c) // welcome
	s.send(c, subscribe)
	s.send(c, `{"type":"sync"}`) // frames are read in order, so its refusal says the subscription is in place
	if m := nextFrame(s.t, s.ctx, c); m["error"] != "unknown type" {
		s.t.Fatalf("subscription refused: %v", m)
	}
	return c, func() uint32 {
		s.t.Helper()
		for {
			_, b, err := c.Read(s.ctx)
			if err != nil {
				s.t.Fatal(err)
			}
			if mmsi := eventMMSI(s.t, b); mmsi != 0 {
				return mmsi
			}
		}
	}
}

func eventMMSI(t *testing.T, b []byte) uint32 {
	t.Helper()
	var ev struct {
		MMSI uint32 `json:"mmsi"`
	}
	if err := json.Unmarshal(b, &ev); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	return ev.MMSI
}

const followTest = `{"type":"subscribe","own":false,"mmsi":[980070007,257000001]}`

// A report under the test MMSI reaches every connection of the account that published it, and no other.
func TestTestMMSIEchoesToTheAccountOnly(t *testing.T) {
	p, kid, key := accountPipeline(t)
	setFeed(t, p, `{"complete":true,"subs":{},"accounts":{"`+ownerA+`":{"keys":["ed25519:a1","ed25519:a2"]},"`+ownerB+`":{"keys":["ed25519:b"]}}}`, time.Now())
	personal := func(sub string) string { return signedToken(t, key, personalClaims(kid, sub, time.Now())) }
	raw := func(sub string) string { return signedToken(t, key, Claims{Kid: kid, Sub: sub, Role: "peer"}) }
	s := newEchoServer(t, p)

	pub, a1 := s.v1(personal("ed25519:a1"), followTest)
	_, b := s.v1(personal("ed25519:b"), followTest)
	_, loner := s.v1(personal("ed25519:loner"), followTest) // a key in no account
	_, anon := s.v1("", followTest)
	sse := bufio.NewScanner(openSSE(t, p, personal("ed25519:a2"), "mmsi=980070007,257000001"))
	nmeaA, nmeaB := s.dial("/v1/nmea", raw("ed25519:a2")), s.dial("/v1/nmea", raw("ed25519:b"))
	v0 := s.dial("/v0/stream", "")
	s.send(v0, `{"APIKey":"`+personal("ed25519:a1")+`","BoundingBoxes":[[[-90,-180],[90,180]]],"FiltersShipMMSI":["980070007","257000001"]}`)
	if _, m, err := v0.Read(s.ctx); err != nil || !strings.Contains(string(m), "SubscriptionConfirmation") {
		t.Fatalf("v0: %s %v", m, err)
	}
	waitFor(t, "every stream", func() bool { // /v1/nmea registers after its handshake
		p.smu.RLock()
		defer p.smu.RUnlock()
		return len(p.subs) == 8
	})

	s.send(pub, `{"type":"publish","nmea":["`+docsTestSentence+`"]}`)
	waitFor(t, "the test report", func() bool { return p.stats.testMMSI.Load() == 1 })
	now := time.Now()
	p.ingestPacket("kystverket", "kystverket", now, now, posReport(realMMSI, 59.9, 10.7))

	readSSE := func() uint32 {
		for sse.Scan() {
			if d, ok := strings.CutPrefix(sse.Text(), "data: "); ok {
				if m := eventMMSI(t, []byte(d)); m != 0 {
					return m
				}
			}
		}
		t.Fatal("SSE stream ended")
		return 0
	}
	for name, read := range map[string]func() uint32{"the publishing socket, with own: false": a1, "another key's SSE stream": readSSE} {
		if first, second := read(), read(); first != testMMSI || second != realMMSI {
			t.Errorf("%s got %d then %d, want the test report then the vessel's", name, first, second)
		}
	}
	for name, read := range map[string]func() uint32{"another account": b, "a key in no account": loner, "a caller with no token": anon} {
		if got := read(); got != realMMSI {
			t.Errorf("%s got %d, want only the vessel's report", name, got)
		}
	}
	if _, m, err := nmeaA.Read(s.ctx); err != nil || !strings.Contains(string(m), "1>VbfMh00jJtG70Ggkv3Q2lt0000") {
		t.Errorf("/v1/nmea of the same account: %q %v", m, err)
	}
	if _, m, err := nmeaB.Read(s.ctx); err != nil || strings.Contains(string(m), "1>VbfMh00jJtG70Ggkv3Q2lt0000") {
		t.Errorf("/v1/nmea of another account: %q %v", m, err)
	}
	if _, m, err := v0.Read(s.ctx); err != nil || !strings.Contains(string(m), `"MMSI":257000001`) {
		t.Errorf("/v0/stream: %s %v", m, err)
	}
}

// Without an account, a token's own connections are the ones that see its test reports. Each report comes back,
// a repeated one too, though another key just sent the same sentence.
func TestTestMMSIEchoesEveryReportToAKeyWithNoAccount(t *testing.T) {
	p, kid, key := accountPipeline(t)
	s := newEchoServer(t, p)
	a, readA := s.v1(signedToken(t, key, personalClaims(kid, "ed25519:a", time.Now())), followTest)
	b, readB := s.v1(signedToken(t, key, personalClaims(kid, "ed25519:b", time.Now())), followTest)
	publish := `{"type":"publish","nmea":["` + docsTestSentence + `"]}`
	s.send(a, publish)
	s.send(a, publish)
	s.send(b, publish)
	waitFor(t, "the test reports", func() bool { return p.stats.testMMSI.Load() == 3 })
	now := time.Now()
	p.ingestPacket("kystverket", "kystverket", now, now, posReport(realMMSI, 59.9, 10.7))
	if got := [3]uint32{readA(), readA(), readA()}; got != [3]uint32{testMMSI, testMMSI, realMMSI} {
		t.Errorf("a got %v", got)
	}
	if got := [2]uint32{readB(), readB()}; got != [2]uint32{testMMSI, realMMSI} {
		t.Errorf("b got %v", got)
	}
}

// A socket that mints its token in band is the token's from then on.
func TestTestMMSIEchoesToASocketThatRegistered(t *testing.T) {
	p, send, read := registerConn(t, 10)
	send(registerFrame(newTestKey(), mintRequest{TS: time.Now().Unix()}))
	for m := read(); m["type"] != "key"; m = read() {
		if m["type"] == "error" {
			t.Fatal(m)
		}
	}
	send(`{"type":"subscribe","mmsi":[980070007]}`)
	send(`{"type":"publish","nmea":["` + docsTestSentence + `"]}`)
	for {
		m := read()
		if m["type"] == "event" {
			if m["mmsi"] != float64(testMMSI) || m["lat"] == nil {
				t.Errorf("event %v", m)
			}
			return
		}
		if m["type"] == "ack" {
			waitFor(t, "the test report", func() bool { return p.stats.testMMSI.Load() == 1 })
		}
	}
}

// A feed fetched while a report is being delivered moves keys between accounts: every key is judged by one feed, since
// a sender from the old and a stream from the new could look like one account that never held both.
func TestSameOwnerAnswersFromOneFeed(t *testing.T) {
	p, _, _ := accountPipeline(t)
	feed := func(a, b string) string {
		return `{"complete":true,"subs":{},"accounts":{"` + ownerA + `":{"keys":[` + a + `]},"` + ownerB + `":{"keys":[` + b + `]}}}`
	}
	now := time.Now()
	setFeed(t, p, feed(`"ed25519:p","ed25519:p2"`, `"ed25519:r"`), now)
	same := p.sameOwner(now)
	setFeed(t, p, feed(`"ed25519:p","ed25519:r"`, `"ed25519:p2"`), now)
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"ed25519:p", "ed25519:p2", true},
		{"ed25519:p", "ed25519:r", false},
		{"ed25519:p", "ed25519:loner", false},
		{"ed25519:loner", "ed25519:loner", true},
		{"ed25519:loner", "ed25519:other", false},
	} {
		if got := same(c.a, c.b); got != c.want {
			t.Errorf("%s and %s: %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// A test static report naming a followed IMO takes no place among the vessels followed for it.
func TestTestMMSIJoinsNoIMO(t *testing.T) {
	s := &v1Sub{imo: map[uint32]int{9241061: maxMMSIsPerIMO - 1}}
	if s.match(&Event{MMSI: testMMSI, Packet: staticIMO(testMMSI, 9241061, "TEST")}) {
		t.Error("the test MMSI joined")
	}
	if !s.match(&Event{MMSI: realMMSI, Packet: staticIMO(realMMSI, 9241061, "")}) {
		t.Error("the tenth vessel for the IMO did not join")
	}
}

// Test reports leave no vessel, history or credit behind, whoever sends them, and go to no peer or aggregator.
func TestTestMMSIIsKeptOutOfEverythingShared(t *testing.T) {
	p := testPipeline(t)
	p.attachClickHouse(&chStore{w: &memWriter{}, own: &fakeOwn{}, statics: &fakeStatics{}})
	st, err := openStore(filepath.Join(t.TempDir(), "aiscast.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.close() })
	if err := p.attachStore(st); err != nil {
		t.Fatal(err)
	}
	client, tap := p.subscribe(), p.tap()
	now := time.Now().Truncate(time.Second)
	for i, src := range []string{"station:k", "udp:boat", "peer:hub", "kystverket"} {
		at := now.Add(time.Duration(i) * time.Second)
		for _, body := range []string{docsTestSentence, ownSentence(p, posReport(testMMSI, 41.5, -70.6)), ownSentence(p, posReport(testMMSI, -33.8, 151.2))} {
			p.Ingest(Reception{Source: src, Station: src, RecvTime: at, Body: body})
		}
		p.ingestPacket(src, src, at, at, shipStatic(testMMSI, "TEST"))
	}
	mustFlush(t, p)
	if got := p.stats.testMMSI.Load(); got != 16 {
		t.Errorf("counted %d test reports, want 16", got)
	}
	if n := len(client.ch) + len(tap.ch); n != 0 {
		t.Errorf("%d events reached a stream with no token or a peer link", n)
	}
	if n := p.vesselCount(); n != 0 {
		t.Errorf("cache holds %d vessels", n)
	}
	if _, ok, _ := st.get(testMMSI); ok {
		t.Error("the record has a row")
	}
	if len(p.chQueue) != 0 || len(p.chOwn) != 0 || len(p.chStatics) != 0 {
		t.Errorf("queued for history: %d copies, own-ship sightings %v, statics %v", len(p.chQueue), p.chOwn, p.chStatics)
	}
	if got := p.stations.events24h([]string{"station:k", "udp:boat", "mmsi:980070007"}, now); got != 0 {
		t.Errorf("stations credited with %d messages", got)
	}
	if n := p.stats.implausible.Load() + p.stats.dup.Load() + p.stats.events.Load() + p.stats.invalidMMSI.Load(); n != 0 {
		t.Errorf("%d reports judged, deduplicated or counted as traffic", n)
	}
	// A UDP sender that tests with its own-ship sentence is not relabeled by it: everyone who tests would become one station.
	p.Ingest(Reception{Source: "udp:boat", Station: "udp:boat", RecvTime: now, Body: testSentence})
	if ev := <-client.ch; ev.Station != "udp:boat" {
		t.Errorf("the sender became %q", ev.Station)
	}
}

// Rows for the test MMSI in history, from before it was reserved or from an archive, do not make it a vessel.
func TestImportSkipsTestMMSI(t *testing.T) {
	first := time.Now().UTC().AddDate(0, -1, 0)
	p := historyPipeline(t, &fakeVesselHistory{rows: []historyRow{{mmsi: testMMSI, first: first, updated: first}, {mmsi: realMMSI, first: first, updated: first}}})
	if _, err := p.importVessels(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := p.store.get(testMMSI); ok {
		t.Error("the import added the test MMSI to the record")
	}
	if _, ok, _ := p.store.get(realMMSI); !ok {
		t.Error("the import skipped a vessel")
	}
}

// The raw archive keeps test reports as received, and rebuilding history from it leaves them out.
func TestReplayLeavesOutTestMMSI(t *testing.T) {
	dir := t.TempDir()
	writeRawHour(t, dir, "2026-09-01T12:00:00Z\tkystverket\t"+docsTestSentence+"\n2026-09-01T12:00:01Z\tkystverket\t"+testSentence+"\n")
	pts := replayRaw(t, dir, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	if len(pts) != 1 || pts[0].mmsi == testMMSI {
		t.Errorf("replay wrote %+v, want only the vessel's copy", pts)
	}
}
