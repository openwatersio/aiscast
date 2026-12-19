package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const testOwnSentence = `!AIVDO,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*21` // testSentence as the station's own ship

// portServer is a pipeline that assigns station ports from lo-hi, on loopback sockets, with a record at path.
type portServer struct {
	*Pipeline
	t    *testing.T
	kid  string
	priv ed25519.PrivateKey
	now  time.Time // the clock ports are assigned by
}

func newPortServer(t *testing.T, path string, lo, hi int) *portServer {
	t.Helper()
	s := &portServer{Pipeline: testPipeline(t), t: t, now: time.Now()}
	noAuth = false
	t.Cleanup(func() { noAuth = true })
	stationPortLimit, udpLimit = newLimiter("station_port", publishPerMinute), newLimiter("udp", udpLinesPerMinute)
	s.kid, s.priv = testIssuer(t, s.Pipeline)
	s.attach(path, lo, hi)
	return s
}

// attach opens the record at path and the ports assigned there, as main does at start.
func (s *portServer) attach(path string, lo, hi int) {
	s.t.Helper()
	st, err := openStore(path)
	if err != nil {
		s.t.Fatal(err)
	}
	if s.ports, err = newStationPorts("udp.example.org", lo, hi, st.db); err != nil {
		s.t.Fatal(err)
	}
	s.ports.now = func() time.Time { return s.now }
	s.openStationPorts()
	s.t.Cleanup(func() { s.stop(); st.close() })
}

// stop closes every port's socket, as the process's exit does.
func (s *portServer) stop() {
	s.ports.mu.Lock()
	defer s.ports.mu.Unlock()
	for _, p := range s.ports.byPort {
		p.close()
	}
}

func (s *portServer) token(sub string) string {
	s.t.Helper()
	tok, err := signToken(s.priv, personalClaims(s.kid, sub, time.Now()))
	if err != nil {
		s.t.Fatal(err)
	}
	return tok
}

// ask posts body to /v1/udp-port as sub, from ip.
func (s *portServer) ask(sub, ip, body string) (int, map[string]any) {
	s.t.Helper()
	w := s.post(s.token(sub), ip, body)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		out = map[string]any{"error": w.Body.String()}
	}
	return w.Code, out
}

func (s *portServer) post(tok, ip, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/v1/udp-port", strings.NewReader(body))
	r.RemoteAddr = net.JoinHostPort(ip, "1")
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	w := httptest.NewRecorder()
	httpHandler(s.Pipeline).ServeHTTP(w, r)
	if link := w.Result().Header.Get("Link"); link != "<"+agreementURL+`>; rel="terms-of-service"` {
		s.t.Errorf("Link = %q, want the contributor agreement", link)
	}
	return w
}

// port asks for sub's port and fails the test unless it gets one.
func (s *portServer) port(sub, ip, body string) int {
	s.t.Helper()
	code, out := s.ask(sub, ip, body)
	if code != 200 || out["host"] != "udp.example.org" {
		s.t.Fatalf("%s: %d %v", sub, code, out)
	}
	return int(out["port"].(float64))
}

func sendUDP(t *testing.T, host string, port int, body string) {
	t.Helper()
	c, err := net.Dial("udp", net.JoinHostPort(host, fmt.Sprint(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte(body)) // a closed port may answer the second write with an error, which is the point of some tests
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

func (s *portServer) heardStation(id string) bool {
	s.stations.mu.Lock()
	defer s.stations.mu.Unlock()
	return s.stations.m[id] != nil
}

func (s *portServer) listening(port int) bool {
	pc, err := s.ports.listen(port)
	if err == nil {
		pc.Close()
	}
	return err != nil
}

func TestStationPortFilesDataUnderItsStation(t *testing.T) {
	s := newPortServer(t, filepath.Join(t.TempDir(), "a.db"), 20000, 29999)
	port := s.port("ed25519:boat", "192.0.2.1", "")
	if port < 20000 || port > 29999 {
		t.Fatalf("port %d outside the range", port)
	}
	if again := s.port("ed25519:boat", "198.51.100.9", `{"rotate": false}`); again != port {
		t.Errorf("a second request from elsewhere got %d, want %d", again, port)
	}
	if other := s.port("ed25519:other", "192.0.2.1", "{}"); other == port {
		t.Errorf("two stations share port %d", port)
	}

	// Own ship first: on 10110 that would relabel the sender mmsi:<n>.
	sendUDP(t, "127.0.0.1", port, testOwnSentence+"\r\n"+testSentence+"\r\n")
	waitFor(t, "the station is heard", func() bool { return s.heardStation("station:ed25519:boat") })
	s.stations.mu.Lock()
	for id := range s.stations.m {
		if id != "station:ed25519:boat" {
			t.Errorf("data also filed under %s", id)
		}
	}
	own := len(s.stations.m["station:ed25519:boat"].own)
	nets := len(s.stations.byNet)
	s.stations.mu.Unlock()
	if own != 0 {
		t.Errorf("own-ship candidates = %d from a station port, want none", own)
	}
	if nets != 0 {
		t.Error("the sender's network was noted: only an anonymous UDP station lifts its neighbors")
	}
	waitFor(t, "the transport is noted", func() bool {
		r := rowOf(t, s.stationRows(time.Now()), "station:ed25519:boat")
		return r.Via == "udp" && r.Client == ""
	})

	r := httptest.NewRequest("GET", "/v1/stations/station:ed25519:boat", nil)
	w := httptest.NewRecorder()
	httpHandler(s.Pipeline).ServeHTTP(w, r)
	if w.Code != 200 || strings.Contains(w.Body.String(), fmt.Sprint(port)) {
		t.Errorf("public station answer: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	s.serveMetrics(w, httptest.NewRequest("GET", "/metrics", nil))
	if m := w.Body.String(); !strings.Contains(m, "aiscast_station_port_datagrams_total 1\n") || !strings.Contains(m, `aiscast_station_ports{state="open"} 2`) || strings.Contains(m, fmt.Sprint(port)) {
		t.Error("metrics lack the totals, or name the port")
	}
}

// nmeaSentence is body, the part between ! and *, with its checksum.
func nmeaSentence(body string) string {
	var cs byte
	for i := range len(body) {
		cs ^= body[i]
	}
	return fmt.Sprintf("!%s*%02X", body, cs)
}

// One sender that tries every port changes no station's own vessel, neither one decided from what the station sent
// with its token nor one never decided, live or in a replay.
func TestStationPortNeverDecidesOwnVessel(t *testing.T) {
	s := newPortServer(t, filepath.Join(t.TempDir(), "a.db"), 20000, 29999)
	dir := t.TempDir()
	s.arch = newArchive(dir, nil)
	const boat, bare = "station:ed25519:boat", "station:ed25519:bare"
	s.Ingest(Reception{Source: boat, Station: boat, RecvTime: time.Now(), Body: testOwnSentence, Published: true})
	s.refreshOwn(time.Now())
	own := rowOf(t, s.stationRows(time.Now()), boat).MMSI
	if own == 0 {
		t.Fatal("an !AIVDO sent with the token names no vessel")
	}

	claim := nmeaSentence("AIVDO,1,1,,A,15NJ5cPP00o?8pHG8CpSWwvP2<1h,0")
	ports := []int{s.port("ed25519:boat", "192.0.2.1", ""), s.port("ed25519:bare", "192.0.2.2", "")}
	for _, port := range ports {
		sendUDP(t, "127.0.0.1", port, claim+"\n"+`\s:self*55\`+claim+"\n"+tagBlock(map[byte]string{'s': "udp:x"})+claim+"\n")
	}
	waitFor(t, "both stations are heard", func() bool { return s.heardStation(bare) && s.ports.datagrams.Load() == 2 })
	waitFor(t, "both are noted", func() bool {
		rows := s.stationRows(time.Now())
		return rowOf(t, rows, boat).Via == "udp" && rowOf(t, rows, bare).Via == "udp"
	})
	s.refreshOwn(time.Now())
	rows := s.stationRows(time.Now())
	if got := rowOf(t, rows, boat).MMSI; got != own {
		t.Errorf("own vessel %d after a stranger's claim, want %d", got, own)
	}
	if got := rowOf(t, rows, bare).MMSI; got != 0 {
		t.Errorf("own vessel %d from a stranger's claim, want none", got)
	}

	s.arch.shutdown()
	n := 0
	for _, r := range allReaders(t, dir) {
		for r.next() {
			if n++; r.source == bare && strings.Contains(r.cur.Body, "VDO") {
				t.Errorf("the archive would replay an own-ship claim: %q", r.cur.Body)
			}
		}
	}
	if n != 3 { // the token's, and the plain claim on each port
		t.Errorf("%d receptions archived, want 3", n)
	}
}

// A station that sends its type 5 with its token and to its port has each message served with its own sentences.
func TestStationPortKeepsFragmentsApart(t *testing.T) {
	p := testPipeline(t)
	sub := p.tap()
	defer p.untap(sub)
	const boat = "station:ed25519:boat"
	// Different vessels, so that neither is a copy of the other.
	port := []string{"!AIVDM,2,1,9,B,55RGLH82G=qO<DuSB20d4d58TdV2222222222216?hP7B6LB0C3VUk1p,0*17", "!AIVDM,2,2,9,B,888888888888880,2*2E"}
	token := []string{nmeaSentence("AIVDO,2,1,9,B,53GQrVH2HFaLD4Hv221@4h5HE86222222222220l1P;4840Ht0000000,0"), nmeaSentence("AIVDO,2,2,9,B,000000000000000,2")}
	for i := range port {
		for _, line := range []string{port[i], token[i]} {
			p.Ingest(Reception{Source: boat, Station: boat, RecvTime: time.Now(), Body: line, Published: true})
		}
	}
	for _, want := range [][]string{port, token} {
		if ev := <-sub.ch; !slices.Equal(ev.Sentences, want) {
			t.Errorf("sentences %q, want %q", ev.Sentences, want)
		}
	}
}

func TestPortLine(t *testing.T) {
	vdm := nmeaSentence("AIVDM,1,1,,A,15NJ5cPP00o?8pHG8CpSWwvP2<1h,0")
	vdo := nmeaSentence("AIVDO,1,1,,A,15NJ5cPP00o?8pHG8CpSWwvP2<1h,0")
	corrupt := vdm[:len(vdm)-2] + "00"
	for in, want := range map[string]string{
		vdm:                   vdm,
		vdo + "\r":            vdm,
		vdo + ",s36310,T59.0": vdm + ",s36310,T59.0",
		tagBlock(map[byte]string{'s': "rx"}) + vdo:             tagBlock(map[byte]string{'s': "rx"}) + vdm,
		`\s:self*55\` + vdo:                                    "",
		tagBlock(map[byte]string{'s': "udp:x"}) + vdm:          "",
		tagBlock(map[byte]string{'s': "mmsi:227006760"}) + vdm: "",
		corrupt: corrupt, // still a parse error
		"!AIVDM,1,1,,A,15NJ5cPP00o?8pHG8CpSWwvVDO,0*00":                    "!AIVDM,1,1,,A,15NJ5cPP00o?8pHG8CpSWwvVDO,0*00",
		vdo[:len(vdo)-2] + "00":                                            "",
		`\s:rx*00\` + vdo:                                                  "",
		nmeaSentence("AIVDO,2,1,3,A,15NJ5cPP00o?8pHG8CpSWwvP2<1h,0"):       nmeaSentence("AIVDM,2,1,3,A,15NJ5cPP00o?8pHG8CpSWwvP2<1h,0"),
		nmeaSentence("AIVDO,1,1,,$,15NJ5cPP00o?8pHG8CpSWwvP2<1h,0"):        "", // hides the start from ownShipToVDM
		nmeaSentence("AIVDM,2,1,8388611,A,15NJ5cPP00o?8pHG8CpSWwvP2<1h,0"): "", // would join a VDO's fragments
		"$GPGGA,1": "",
	} {
		if got, ok := portLine(in); ok != (want != "") || ok && got != want {
			t.Errorf("portLine(%q) = %q, %v, want %q", in, got, ok, want)
		}
	}
}

func TestStationPortTakesIPv6(t *testing.T) {
	if pc, err := net.ListenPacket("udp6", "[::1]:0"); err != nil {
		t.Skip("no IPv6 here")
	} else {
		pc.Close()
	}
	s := newPortServer(t, filepath.Join(t.TempDir(), "a.db"), 20000, 29999)
	sendUDP(t, "::1", s.port("ed25519:boat", "192.0.2.1", ""), testSentence)
	waitFor(t, "data over IPv6", func() bool { return s.heardStation("station:ed25519:boat") })
}

func TestStationPortEarnsFeederTier(t *testing.T) {
	s := newPortServer(t, filepath.Join(t.TempDir(), "a.db"), 20000, 29999)
	sendUDP(t, "127.0.0.1", s.port("ed25519:boat", "192.0.2.1", ""), testSentence)
	waitFor(t, "the station is heard", func() bool { return s.heardStation("station:ed25519:boat") })
	c := personalClaims(s.kid, "ed25519:boat", time.Now())
	if n := s.contributed24h(&c); n != 1 {
		t.Errorf("events credited to the token = %d, want 1", n)
	}
}

func TestStationPortSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	s := newPortServer(t, path, 20000, 29999)
	port, revoked := s.port("ed25519:boat", "192.0.2.1", ""), s.port("ed25519:bad", "192.0.2.1", "")
	sendUDP(t, "127.0.0.1", port, testSentence)
	waitFor(t, "heard", func() bool { return s.ports.byPort[port].heard.Load() > 0 })
	if err := s.ports.save(true); err != nil {
		t.Fatal(err)
	}
	s.stop()

	n := newPortServer(t, filepath.Join(t.TempDir(), "unused.db"), 20000, 29999)
	n.auth.revoked["ed25519:bad"] = true
	n.attach(path, 20000, 29999)
	if n.ports.byPort[port].heard.Load() == 0 {
		t.Error("when the port was last heard was not saved")
	}
	if n.listening(revoked) {
		t.Error("a revoked station's port is open after a restart")
	}
	if w := n.post(n.token("ed25519:bad"), "192.0.2.1", ""); w.Code != 401 {
		t.Errorf("a revoked token got %d", w.Code)
	}
	sendUDP(t, "127.0.0.1", port, testSentence) // before anyone asks again
	waitFor(t, "data after the restart", func() bool { return n.heardStation("station:ed25519:boat") })
	if got := n.port("ed25519:boat", "192.0.2.1", ""); got != port {
		t.Errorf("port %d after a restart, want %d", got, port)
	}

	// A range moved elsewhere leaves the old port closed and the station gets one that fits.
	n.stop()
	m := newPortServer(t, path, 30000, 30999)
	if m.listening(port) {
		t.Error("a port outside the range is open")
	}
	if got := m.port("ed25519:boat", "192.0.2.1", ""); got < 30000 || got > 30999 {
		t.Errorf("port %d outside the new range", got)
	}
	// The record forgets who asked for a port the range no longer has.
	if err := forgetPortCallers(m.ports.db, m.now.Add(portCallerKeep+time.Minute)); err != nil {
		t.Fatal(err)
	}
	var callers int
	if err := m.ports.db.QueryRow(`SELECT count(*) FROM station_ports WHERE caller != ''`).Scan(&callers); err != nil || callers != 0 {
		t.Errorf("%d callers kept past 30 days (%v)", callers, err)
	}
}

func TestStationPortRotates(t *testing.T) {
	s := newPortServer(t, filepath.Join(t.TempDir(), "a.db"), 20000, 29999)
	seen := map[int]bool{s.port("ed25519:boat", "192.0.2.1", ""): true}
	for i := range portRotationsPerDay {
		old := s.ports.bySub["ed25519:boat"].port
		port := s.port("ed25519:boat", "192.0.2.1", `{"rotate": true}`)
		if seen[port] {
			t.Fatalf("rotation %d gave back port %d", i, port)
		}
		seen[port] = true
		if s.listening(old) || !s.listening(port) {
			t.Fatal("the old port is open, or the new one is not")
		}
	}
	port := s.ports.bySub["ed25519:boat"].port
	w := s.post(s.token("ed25519:boat"), "198.51.100.1", `{"rotate": true}`)
	if w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Errorf("rotation past the limit: %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	if got := s.port("ed25519:boat", "192.0.2.1", ""); got != port {
		t.Errorf("a refused rotation changed the port from %d to %d", port, got)
	}
	s.now = s.now.Add(25 * time.Hour)
	if got := s.port("ed25519:boat", "192.0.2.1", `{"rotate": true}`); seen[got] {
		t.Errorf("a day later, rotation gave back %d with others unused", got)
	}
}

// freeRange finds n ports in a row nothing on this machine uses.
func freeRange(t *testing.T, n int) (lo, hi int) {
	t.Helper()
next:
	for lo = 21000; lo < 29000; lo += n {
		for port := lo; port < lo+n; port++ {
			pc, err := net.ListenPacket("udp", fmt.Sprintf(":%d", port))
			if err != nil {
				continue next
			}
			pc.Close()
		}
		return lo, lo + n - 1
	}
	t.Skip("no free ports in a row")
	return
}

func TestStationPortsRunOutAndAreReclaimed(t *testing.T) {
	lo, hi := freeRange(t, 3)
	s := newPortServer(t, filepath.Join(t.TempDir(), "a.db"), lo, hi)
	fed := s.port("ed25519:fed", "192.0.2.1", "")
	s.ports.byPort[fed].heard.Store(s.now.Unix())
	idle := s.port("ed25519:idle", "192.0.2.2", "")
	left := s.port("ed25519:mover", "192.0.2.3", "")
	if code, out := s.ask("ed25519:mover", "192.0.2.3", `{"rotate": true}`); code != 503 || out["error"] == "" {
		t.Fatalf("rotation with no port left: %d %v", code, out)
	}
	if !s.listening(left) {
		t.Fatal("a rotation that failed closed the port")
	}
	if code, out := s.ask("ed25519:late", "192.0.2.4", ""); code != 503 || out["error"] == "" {
		t.Fatalf("no port left: %d %v", code, out)
	}

	// A day later the ports never heard can go, the longest assigned first, and the fed one stays.
	s.ports.byPort[left].assigned++
	s.now = s.now.Add(25 * time.Hour)
	if got := s.port("ed25519:late", "192.0.2.4", ""); got != idle {
		t.Errorf("reclaimed %d, want %d, the one longest unheard", got, idle)
	}
	if got := s.port("ed25519:mover", "192.0.2.3", ""); got != left {
		t.Errorf("a neighbor's port moved from %d to %d", left, got)
	}
	if got := s.port("ed25519:idle", "192.0.2.2", ""); got != left {
		t.Errorf("reclaimed %d, want %d", got, left)
	}
	s.now = s.now.Add(time.Hour)
	if code, _ := s.ask("ed25519:mover", "192.0.2.3", ""); code != 503 {
		t.Errorf("a port assigned an hour ago, or a fed one, was reclaimed: %d", code)
	}
	s.now = s.now.Add(portSilentKeep)
	if got := s.port("ed25519:mover", "192.0.2.3", ""); got != fed {
		t.Errorf("reclaimed %d, want %d, silent for a year", got, fed)
	}
	if got := s.port("ed25519:fed", "192.0.2.1", ""); got == fed {
		t.Error("two stations hold one port")
	}
}

func TestStationPortsPerCaller(t *testing.T) {
	s := newPortServer(t, filepath.Join(t.TempDir(), "a.db"), 20000, 29999)
	n := 0
	fill := func(ip func(i int) string) {
		t.Helper()
		for i := range portsPerDay {
			n++
			s.port(fmt.Sprintf("ed25519:%d", n), ip(i), "")
		}
		if w := s.post(s.token("ed25519:more"), ip(99), ""); w.Code != 429 || w.Header().Get("Retry-After") == "" {
			t.Fatalf("port %d for one caller in a day: %d %s", portsPerDay+1, w.Code, w.Body)
		}
	}
	v4 := func(int) string { return "192.0.2.1" }
	fill(v4)
	fill(func(i int) string { return fmt.Sprintf("2001:db8:7:%x::1", i) }) // /64s of one /48
	s.port("ed25519:neighbor", "192.0.2.2", "")
	if got := s.port("ed25519:1", "192.0.2.1", ""); got != s.ports.bySub["ed25519:1"].port {
		t.Error("the limit kept a station from reading the port it has")
	}
	for range portsPer30Days/portsPerDay - 1 {
		s.now = s.now.Add(25 * time.Hour)
		fill(v4)
	}
	s.now = s.now.Add(25 * time.Hour)
	if code, _ := s.ask("ed25519:more", "192.0.2.1", ""); code != 429 {
		t.Errorf("port %d for one caller in 30 days: %d", portsPer30Days+1, code)
	}
	// After 30 days the record forgets who asked.
	s.now = s.now.Add(portCallerKeep)
	if err := errors.Join(s.ports.save(false), forgetPortCallers(s.ports.db, s.now)); err != nil {
		t.Fatal(err)
	}
	var callers int
	if err := s.ports.db.QueryRow(`SELECT count(*) FROM station_ports WHERE caller != ''`).Scan(&callers); err != nil || callers != 0 {
		t.Errorf("%d callers kept past 30 days (%v)", callers, err)
	}
	s.port("ed25519:more", "192.0.2.1", "")
}

func TestStationPortLimits(t *testing.T) {
	s := newPortServer(t, filepath.Join(t.TempDir(), "a.db"), 20000, 29999)
	stationPortLimit, udpLimit = newLimiter("station_port", 2), newLimiter("udp", 3) // before a port opens and reads them
	a, b := s.port("ed25519:a", "192.0.2.1", ""), s.port("ed25519:b", "192.0.2.1", "")
	refused := func(limit string) int64 {
		s.refusals.mu.Lock()
		defer s.refusals.mu.Unlock()
		return s.refusals.n[[2]string{limit, ""}]
	}
	three := strings.Repeat(testSentence+"\n", 3)
	sendUDP(t, "127.0.0.1", a, three)
	waitFor(t, "the port's limit", func() bool { return refused("station_port") == 1 })
	sendUDP(t, "127.0.0.1", b, three) // its own budget is whole, the address has one line left
	waitFor(t, "the address's limit", func() bool { return refused("udp") == 1 })
}

// A token the entitlement feed revokes stops its station's port without a restart, and gets it back with the token.
func TestStationPortStopsWhenFeedRevokes(t *testing.T) {
	s := newPortServer(t, filepath.Join(t.TempDir(), "a.db"), 20000, 29999)
	s.auth.entitlements = &entitlementCache{} // before a port opens and reads it
	port := s.port("ed25519:boat", "192.0.2.1", "")
	s.auth.entitlements.snapshot.Store(&entitlementSnapshot{revoked: map[string]bool{"ed25519:boat": true}})
	sendUDP(t, "127.0.0.1", port, testSentence)
	waitFor(t, "the datagram is read", func() bool { return s.ports.datagrams.Load() == 1 })
	s.openStationPorts()
	if s.listening(port) {
		t.Error("a revoked station's port is still open")
	}
	s.auth.entitlements.snapshot.Store(&entitlementSnapshot{})
	s.openStationPorts()
	sendUDP(t, "127.0.0.1", port, testOwnSentence)
	waitFor(t, "data once the token is restored", func() bool { return s.heardStation("station:ed25519:boat") })
	if n := s.stats.dup.Load(); n != 0 { // the two sentences are copies of one transmission
		t.Error("the datagram sent while revoked was ingested")
	}
}

func TestStationPortStopsForPenalty(t *testing.T) {
	s := newPortServer(t, filepath.Join(t.TempDir(), "a.db"), 20000, 29999)
	s.bans.mode = bansOn
	port := s.port("ed25519:boat", "192.0.2.1", "")
	s.bans.strike(banWho{class: banToken, sub: "ed25519:boat"}, "test")
	sendUDP(t, "127.0.0.1", port, testSentence)
	waitFor(t, "the datagram is read", func() bool { return s.ports.datagrams.Load() == 1 })
	if code, _ := s.ask("ed25519:boat", "192.0.2.1", ""); code != 429 {
		t.Errorf("a held token got %d", code)
	}
	s.bans.lift("t:ed25519:boat")
	sendUDP(t, "127.0.0.1", port, testOwnSentence)
	waitFor(t, "data once the penalty is lifted", func() bool { return s.heardStation("station:ed25519:boat") })
	if n := s.stats.dup.Load(); n != 0 { // the two sentences are copies of one transmission
		t.Error("the datagram sent during the penalty was ingested")
	}
}

func TestStationPortIgnoresScans(t *testing.T) {
	s := newPortServer(t, filepath.Join(t.TempDir(), "a.db"), 20000, 29999)
	port := s.port("ed25519:boat", "192.0.2.1", "")
	sendUDP(t, "127.0.0.1", port, "GET / HTTP/1.1\r\n\r\n")
	waitFor(t, "the datagram is read", func() bool { return s.ports.datagrams.Load() == 1 })
	time.Sleep(20 * time.Millisecond)
	if s.ports.byPort[port].heard.Load() != 0 || s.stats.parseErr.Load() != 0 {
		t.Error("a scan counts as the station feeding")
	}
	for line, want := range map[string]bool{testSentence: true, `\s:rx,c:1*55\` + testSentence: true, " " + testSentence + "\r": true, `\s:rx`: false, "!": false, "!x": false, "!AIVDX,1": false, `\x\!junk`: false, "$GPGGA,1": false, "": false} {
		if (aisSentence(line) != "") != want {
			t.Errorf("aisSentence(%q) = %v", line, !want)
		}
	}
}

func TestStationPortThatCannotBind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	s := newPortServer(t, path, 20000, 29999)
	stuck, fine := s.port("ed25519:stuck", "192.0.2.1", ""), s.port("ed25519:fine", "192.0.2.1", "")
	s.stop()

	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	blocker, err := s.ports.listen(stuck)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	if open, failed := s.openStationPorts(); open != 1 || failed != 1 {
		t.Fatalf("%d open, %d failed, want 1 and 1", open, failed)
	}
	if !s.listening(fine) {
		t.Error("one port in use kept another from opening")
	}
	if code, _ := s.ask("ed25519:stuck", "192.0.2.1", ""); code != 503 {
		t.Errorf("a port nothing listens on was handed out: %d", code)
	}
	if strings.Contains(logged.String(), fmt.Sprint(stuck)) || !strings.Contains(logged.String(), "in use") {
		t.Errorf("the log names the port, or not the reason: %s", logged.String())
	}
	blocker.Close()
	s.openStationPorts()
	if got := s.port("ed25519:stuck", "192.0.2.1", ""); got != stuck {
		t.Errorf("port %d once it can be opened, want %d", got, stuck)
	}
	// A new assignment passes over ports in use.
	real, tries := s.ports.listen, 0
	s.ports.listen = func(port int) (net.PacketConn, error) {
		if tries++; tries < 3 {
			return nil, syscall.EADDRINUSE
		}
		return real(port)
	}
	s.port("ed25519:new", "192.0.2.1", "")
}

// A server out of sockets gives no port, rather than one a station holds while others are unused.
func TestStationPortKeptWhenNoneOpens(t *testing.T) {
	s := newPortServer(t, filepath.Join(t.TempDir(), "a.db"), 20000, 29999)
	held := s.port("ed25519:held", "192.0.2.1", "")
	s.now = s.now.Add(25 * time.Hour)
	real := s.ports.listen
	s.ports.listen = func(port int) (net.PacketConn, error) {
		if port != held {
			return nil, syscall.EMFILE
		}
		return real(port)
	}
	if code, _ := s.ask("ed25519:new", "192.0.2.2", ""); code != 503 {
		t.Errorf("asking with no socket to spare: %d", code)
	}
	// Nor does it take one while unused ports are left to try.
	s.ports.listen = func(port int) (net.PacketConn, error) {
		if port != held {
			return nil, syscall.EADDRINUSE
		}
		return real(port)
	}
	if code, _ := s.ask("ed25519:new", "192.0.2.2", ""); code != 503 {
		t.Errorf("asking with the ports tried in use: %d", code)
	}
	if !s.listening(held) || s.ports.bySub["ed25519:held"] == nil {
		t.Error("a station lost its port while others were unused")
	}
}

func TestStationPortsClearOfUDPAddr(t *testing.T) {
	for addr, ok := range map[string]bool{":10110": true, "127.0.0.1:0": true, "": true, ":10110,b=[::]:23417": false, ":20000": false, ":29999": false, ":30000": true} {
		ls, err := parseUDPAddrs(addr)
		if err != nil {
			t.Fatal(err)
		}
		if err := stationPortsClear(ls, 20000, 29999); (err == nil) != ok {
			t.Errorf("UDP_ADDR=%q: %v", addr, err)
		}
	}
}

func TestUDPPortRequests(t *testing.T) {
	s := newPortServer(t, filepath.Join(t.TempDir(), "a.db"), 20000, 29999)
	sign := func(c Claims) string {
		c.Kid = s.kid
		tok, err := signToken(s.priv, c)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	locked := personalClaims(s.kid, "ed25519:locked", time.Now())
	locked.CIDR = []string{"192.0.2.0/24"}
	for _, c := range []struct {
		name, tok, body string
		want            int
	}{
		{"no token", "", "", 401},
		{"a bad token", "ak1.x.y", "", 401},
		{"a feeder token", sign(Claims{Sub: "rx", Role: "feeder"}), "", 401},
		{"a token locked to an address", sign(locked), "", 401},
		{"a body that is not JSON", s.token("ed25519:boat"), "rotate", 400},
		{"a good request", s.token("ed25519:boat"), "", 200},
	} {
		w := s.post(c.tok, "192.0.2.1", c.body)
		if w.Code != c.want {
			t.Errorf("%s: %d %s", c.name, w.Code, w.Body)
		}
		if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Errorf("%s: headers %v", c.name, w.Header())
		}
	}

	r := httptest.NewRequest("OPTIONS", "/v1/udp-port", nil)
	r.Header.Set("Origin", "https://example.org")
	r.Header.Set("Access-Control-Request-Headers", "authorization, content-type")
	w := httptest.NewRecorder()
	httpHandler(s.Pipeline).ServeHTTP(w, r)
	if h := w.Header(); w.Code != 204 || h.Get("Access-Control-Allow-Origin") != "*" || h.Get("Access-Control-Allow-Headers") != corsHeaders {
		t.Errorf("preflight: %d %v", w.Code, h)
	}
	w = httptest.NewRecorder()
	r = httptest.NewRequest("GET", "/v1/udp-port", nil)
	r.Header.Set("Authorization", "Bearer "+s.token("ed25519:boat"))
	httpHandler(s.Pipeline).ServeHTTP(w, r)
	if w.Code != 405 {
		t.Errorf("GET: %d", w.Code)
	}

	sp := s.ports
	s.ports = nil // STATION_UDP_HOST unset
	if code, out := s.ask("ed25519:boat", "192.0.2.1", ""); code != 503 || out["error"] == "" {
		t.Errorf("feature off: %d %v", code, out)
	}
	s.ports = sp
}

func TestStationPortRange(t *testing.T) {
	if lo, hi, err := stationPortRange("udp.example.org", defaultStationPorts); err != nil || lo != 20000 || hi != 29999 {
		t.Errorf("default: %d-%d %v", lo, hi, err)
	}
	for _, c := range [][2]string{{"udp.example.org:1", "1-2"}, {"https://x", defaultStationPorts}, {"x:1", defaultStationPorts}, {"x", "20000"}, {"x", "80-90"}, {"x", "30000-20000"}, {"x", "20000-70000"}, {"x", "a-b"}} {
		if _, _, err := stationPortRange(c[0], c[1]); err == nil {
			t.Errorf("host %q, ports %q accepted", c[0], c[1])
		}
	}
}

func TestStationPortNotSaved(t *testing.T) {
	s := newPortServer(t, filepath.Join(t.TempDir(), "a.db"), 20000, 29999)
	port := s.port("ed25519:boat", "192.0.2.1", "")
	s.ports.db.Close()
	if code, out := s.ask("ed25519:boat", "192.0.2.1", `{"rotate": true}`); code != 500 || out["error"] == "" {
		t.Errorf("rotation that could not be saved: %d %v", code, out)
	}
	if got := s.port("ed25519:boat", "192.0.2.1", ""); got != port || !s.listening(port) {
		t.Errorf("the station lost port %d, has %d", port, got)
	}
}
