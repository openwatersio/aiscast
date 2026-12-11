package main

import (
	"context"
	"crypto/mldsa"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ais "github.com/BertoldVdb/go-ais"
	"github.com/coder/websocket"
)

func TestPeerable(t *testing.T) {
	cases := []struct {
		source              string
		lowTrust, corr, syn bool
		want                bool
	}{
		{"station:ed25519:k", false, false, false, true},
		{"udp:abc", false, false, false, true},
		{"udp:abc", true, false, false, true},
		{"mmsi:368168720", true, true, false, true},
		{"station:ed25519:k", false, false, true, false},
		{"kystverket", false, false, false, false},
		{"aishub", false, false, false, false},
		{"peer:openwaters", false, false, false, false},
	}
	for _, c := range cases {
		ev := &Event{Source: c.source, LowTrust: c.lowTrust, Corroborated: c.corr, Synthesized: c.syn, Packet: ais.PositionReport{}}
		if got := peerable(ev); got != c.want {
			t.Errorf("peerable(%+v) = %v, want %v", c, got, c.want)
		}
	}
	if !peerable(&Event{Source: "station:ed25519:k", Own: true, Packet: ais.PositionReport{}}) {
		t.Error("an own-ship report is not peerable")
	}
	if got := seriesSource("peer:openwaters/station:ed25519:x", peerSource); got != "peer:openwaters" {
		t.Errorf("a restored hub station's source is %s", got)
	}
	for id, want := range map[string]string{
		"station:mldsa44:n/station:ed25519:x": "station:mldsa44:n",
		"kystverket:openwaters/2573010":       "kystverket:openwaters",
		"station:acct/with/slash":             "station:acct/with/slash",
		"station:acme-node/station:ed25519:x": "station:acme-node",
	} {
		if got := seriesSource(id, sourceKind(id)); got != want {
			t.Errorf("seriesSource(%s) = %s, want %s", id, got, want)
		}
	}
}

func TestFromHub(t *testing.T) {
	hub := peer{Name: "openwaters"}
	cases := []struct {
		ev          hubEvent
		src, tagged string
		ok          bool
	}{
		{hubEvent{Source: "station:ed25519:y", Station: "station:ed25519:y"}, "peer:openwaters", "station:ed25519:y", true},
		{hubEvent{Source: "station:mldsa44:n", Station: "station:mldsa44:n/udp:abc"}, "peer:openwaters", "station:mldsa44:n/udp:abc", true},
		{hubEvent{Source: "kystverket", Station: "kystverket/2573010"}, "kystverket:openwaters", "2573010", true},
		{hubEvent{Source: "aishub", Station: "aishub", Synthesized: true}, "aishub:openwaters", "", true},
		{hubEvent{Source: "somethingnew", Station: "somethingnew"}, "", "", false},
	}
	for _, c := range cases {
		rx, station, ok := fromHub(hub, c.ev)
		if ok != c.ok || rx.Source != c.src || station != c.tagged || rx.Synthesized != c.ev.Synthesized || ok && (rx.Buffered || !rx.Relayed || !rx.Published) {
			t.Errorf("fromHub(%+v) = %+v %q %v", c.ev, rx, station, ok)
		}
	}
}

func testNodeKey(t *testing.T) *mldsa.PrivateKey {
	t.Helper()
	k, err := mldsa.GenerateKey(mldsa.MLDSA44())
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// hubServer is a hub serving /v1/keys and /v1/stream with tokens required.
func hubServer(t *testing.T) (*Pipeline, string) {
	t.Helper()
	pub, seed := newIssuerKey()
	t.Setenv("PERSONAL_ISSUER_KEY", "p:"+seed)
	t.Setenv("ISSUER_PUBKEYS", "p:"+pub) // as a deployment lists its personal issuer, so its tokens verify
	b := testPipeline(t)
	allowAnon = false
	t.Cleanup(func() { allowAnon = true })
	srv := httptest.NewServer(httpHandler(b))
	t.Cleanup(srv.Close)
	return b, "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/stream"
}

// next waits for the first event on s that passes keep.
func next(t *testing.T, s *subscriber, keep func(*Event) bool) *Event {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-s.ch:
			if keep(ev) {
				return ev
			}
		case <-deadline:
			t.Fatal("no event")
		}
	}
}

// connectNode mints node a's token on the hub and holds a.peerOnce until the test ends.
func connectNode(t *testing.T, a *Pipeline, hub peer, key *mldsa.PrivateKey) string {
	t.Helper()
	tok, err := mintToken(t.Context(), hub, key, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel) // before the server's Close, which waits for the socket
	go a.peerOnce(ctx, hub, tok)
	return tok
}

func waitStreams(t *testing.T, p *Pipeline, tier string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for p.streams.snapshot()[[2]string{"v1", tier}] == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no %s stream", tier)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // the subscribe frame in flight
}

func TestNodeExchange(t *testing.T) {
	b, url := hubServer(t)
	a := testPipeline(t)
	allowAnon = false
	key := testNodeKey(t)
	b.nodeSubs = map[string]bool{nodeSub(key): true}
	hub := peer{Name: "openwaters", URL: url}
	bSub, aSub := b.subscribe(), a.subscribe()
	defer b.unsubscribe(bSub)
	defer a.unsubscribe(aSub)
	connectNode(t, a, hub, key)
	waitStreams(t, b, "peer")

	// A publishes its volunteer reception, under its own station, and not its Kystverket one.
	now := time.Now()
	a.Ingest(Reception{Source: "kystverket", Station: "kystverket", RecvTime: now, Body: "!AIVDM,1,1,,A,15NJ5cPP00o?8pHG8CpSWwvP2<1h,0*6E"})
	a.Ingest(Reception{Source: "station:ed25519:x", Station: "station:ed25519:x", RecvTime: now, Body: "!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23"})
	nodeStation := stationSource(nodeSub(key))
	ev := next(t, bSub, func(ev *Event) bool { return strings.HasPrefix(ev.Source, "station:") })
	if ev.Source != nodeStation || ev.Station != nodeStation+"/station:ed25519:x" || ev.MMSI != 227006760 {
		t.Errorf("the hub got %s from %s", ev.Station, ev.Source)
	}

	// The hub serves A everything but A's own: its feed under the feed's source, a volunteer's as peer:<hub>.
	b.Ingest(Reception{Source: "aishub", Station: "aishub", RecvTime: now, Body: "!AIVDM,1,1,,B,14eG;u@000o<Ev:L2bEbEQah08QS,0*4A"})
	b.Ingest(Reception{Source: "station:ed25519:y", Station: "station:ed25519:y", RecvTime: now, Body: "!AIVDM,1,1,,B,14eGkT002lo<6sfL22EC<2Qn080A,0*11"})
	got := map[string]string{}
	for len(got) < 2 {
		ev := next(t, aSub, func(ev *Event) bool { return ev.Source == "aishub:openwaters" || strings.HasPrefix(ev.Source, "peer:") })
		got[ev.Source] = ev.Station
	}
	if got["aishub:openwaters"] != "aishub:openwaters" || got["peer:openwaters"] != "peer:openwaters/station:ed25519:y" ||
		licenseOf("aishub:openwaters") != licenseOf("aishub") || attributionOf("aishub:openwaters") != attributionOf("aishub") {
		t.Errorf("A got %v", got)
	}
	select {
	case ev := <-aSub.ch:
		if strings.HasPrefix(ev.Source, "peer:") && strings.Contains(ev.Station, nodeStation) {
			t.Errorf("A got its own station back: %s", ev.Station)
		}
	case <-time.After(300 * time.Millisecond):
	}
}

// A node the hub has not listed still publishes; its subscription to everything is refused, as any personal token's is.
func TestNodeUnlisted(t *testing.T) {
	b, url := hubServer(t)
	a := testPipeline(t)
	allowAnon = false
	key := testNodeKey(t)
	bSub := b.subscribe()
	defer b.unsubscribe(bSub)
	connectNode(t, a, peer{Name: "openwaters", URL: url}, key)
	waitStreams(t, b, "personal")
	a.Ingest(Reception{Source: "station:ed25519:x", Station: "station:ed25519:x", RecvTime: time.Now(), Body: "!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23"})
	// Its stations are filed as its one station until the hub lists it.
	if ev := next(t, bSub, func(ev *Event) bool { return strings.HasPrefix(ev.Source, "station:") }); ev.Source != stationSource(nodeSub(key)) || ev.Station != ev.Source {
		t.Errorf("the hub got %s from %s", ev.Station, ev.Source)
	}
}

// A hub that is this node mints a token its own issuer keys verify.
func TestNodeSelf(t *testing.T) {
	b, url := hubServer(t)
	tok, err := mintToken(t.Context(), peer{Name: "self", URL: url}, testNodeKey(t), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.auth.verify(tok, time.Now()); err != nil {
		t.Errorf("a token this node minted does not verify here: %v", err)
	}
}

// A token's own stations are left out of its subscription unless it asks for them, and a publish with stations
// files each TAG s: as a station of the token's own.
func TestOwnStations(t *testing.T) {
	b, url := hubServer(t)
	key := testNodeKey(t)
	b.nodeSubs = map[string]bool{nodeSub(key): true}
	tok, err := mintToken(t.Context(), peer{URL: url}, key, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	dial := func(own bool) *websocket.Conn {
		c, _, err := websocket.Dial(ctx, url+"?key="+tok, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.CloseNow() })
		c.Read(ctx) // welcome
		f, _ := json.Marshal(v1Frame{Type: "subscribe", Own: &own})
		c.Write(ctx, websocket.MessageText, f)
		return c
	}
	plain, own := dial(false), dial(true)
	time.Sleep(100 * time.Millisecond)
	bSub := b.subscribe()
	defer b.unsubscribe(bSub)

	f, _ := json.Marshal(v1Frame{Type: "publish", NMEA: []string{tagLine("station:ed25519:x", time.Now(), "!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23")}})
	plain.Write(ctx, websocket.MessageText, f)
	ev := next(t, bSub, func(*Event) bool { return true })
	want := stationSource(nodeSub(key)) + "/station:ed25519:x"
	if ev.Station != want {
		t.Errorf("station %s, want %s", ev.Station, want)
	}
	read := func(c *websocket.Conn) string {
		rctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		for {
			_, m, err := c.Read(rctx)
			if err != nil {
				return ""
			}
			if strings.Contains(string(m), `"type":"event"`) {
				return string(m)
			}
		}
	}
	if m := read(own); !strings.Contains(m, "227006760") {
		t.Errorf("own=true did not get its own event: %q", m)
	}
	if m := read(plain); m != "" {
		t.Errorf("own=false got its own event: %s", m)
	}

	// The snapshot leaves the subscriber's own stations out as the live stream does.
	c, _, err := websocket.Dial(ctx, url+"?key="+tok, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	c.Read(ctx) // welcome
	no := false
	sf, _ := json.Marshal(v1Frame{Type: "subscribe", Own: &no, Snapshot: true})
	c.Write(ctx, websocket.MessageText, sf)
	if m := read(c); m != "" {
		t.Errorf("own=false snapshot got its own event: %s", m)
	}

	// An s: that is not a station id is a path inside one receiver, filed under the token's own station.
	f, _ = json.Marshal(v1Frame{Type: "publish", NMEA: []string{tagLine("n2k", time.Now(), "!AIVDM,1,1,,B,14eGkT002lo<6sfL22EC<2Qn080A,0*11")}})
	relay := dial(false) // a timed read closes the socket it reads, so a fresh one
	relay.Write(ctx, websocket.MessageText, f)
	if ev := next(t, bSub, func(*Event) bool { return true }); ev.Station != stationSource(nodeSub(key)) {
		t.Errorf("s:n2k filed as %s", ev.Station)
	}

	// A relayed UDP sender is filed as the node's relayed data, low trust, and left out of its own subscription.
	f, _ = json.Marshal(v1Frame{Type: "publish", NMEA: []string{tagLine("udp:abc", time.Now(), "!AIVDM,1,1,,A,15NJ5cPP00o?8pHG8CpSWwvP2<1h,0*6E")}})
	relay.Write(ctx, websocket.MessageText, f)
	relayed := peerSource + ":" + nodeSub(key)
	if ev := next(t, bSub, func(*Event) bool { return true }); ev.Source != relayed || ev.Station != relayed+"/udp:abc" || !ev.LowTrust {
		t.Errorf("s:udp:abc filed as %s %s, low trust %v", ev.Source, ev.Station, ev.LowTrust)
	}
	if m := read(relay); m != "" {
		t.Errorf("own=false got its relayed UDP event: %s", m)
	}

	// Revoking the node's token removes its stations with it, as for an operator-issued peer token's.
	b.auth.revoked["acme-node"] = true
	if !b.auth.revokedStation("station:acme-node/station:ed25519:x") || b.auth.revokedStation("station:acme-node/x") {
		t.Error("revoking an operator-issued node")
	}
	b.auth.revoked[nodeSub(key)] = true
	if !b.auth.revokedStation(want) || b.auth.revokedStation("station:ed25519:x") || !b.auth.revokedStation(stationSource(nodeSub(key))+"/rx1") || !b.auth.revokedStation(relayed+"/udp:abc") || !b.auth.revokedStation(relayed) || b.auth.revokedStation("peer:openwaters/udp:abc") {
		t.Error("revoking a node does not cover its stations alone")
	}
}

func TestNodeSubsTier(t *testing.T) {
	p := testPipeline(t)
	p.nodeSubs = parseNodeSubs(" mldsa44:a , mldsa44:b")
	e := p.effective(&Claims{Sub: "mldsa44:b", Role: "personal", Rate: personalRate, Area: personalArea, MMSIs: personalMMSIs}, "")
	if e.Role != "peer" || e.Rate != 0 || e.Area != 0 || e.MMSIs != 0 || !e.mayRaw() {
		t.Errorf("listed node: %+v", e)
	}
	u := p.effective(&Claims{Sub: "mldsa44:c", Role: "personal"}, "")
	if u.Role != "personal" {
		t.Errorf("unlisted token: %+v", u)
	}
	if w := welcomeFor(u, true); w.Limits.PublishPerMin == 0 {
		t.Error("an unlisted token's welcome has no publish limit")
	}
	if w := welcomeFor(p.effective(&Claims{Sub: "mldsa44:a", Role: "personal"}, ""), true); w.Limits.PublishPerMin != 0 {
		t.Errorf("a listed node's welcome advertises a publish limit: %d", w.Limits.PublishPerMin)
	}
}

func TestKeysURL(t *testing.T) {
	for in, want := range map[string]string{
		"wss://ais.openwaters.io/v1/stream": "https://ais.openwaters.io/v1/keys",
		"ws://127.0.0.1:8080/v1/stream":     "http://127.0.0.1:8080/v1/keys",
	} {
		if got, err := keysURL(in); err != nil || got != want {
			t.Errorf("keysURL(%s) = %s %v", in, got, err)
		}
	}
	if _, err := keysURL("https://x/v1/stream"); err == nil {
		t.Error("an https stream URL was accepted")
	}
}

// A hub event keeps the hub's time however late it arrives, as AISHub's minute-old rows do.
func TestHubEventTime(t *testing.T) {
	p := testPipeline(t)
	sub := p.subscribe()
	defer p.unsubscribe(sub)
	now := time.Now()
	ingest := func(age time.Duration, line string) {
		rx, station, _ := fromHub(peer{Name: "openwaters"}, hubEvent{Source: "station:ed25519:y", Station: "station:ed25519:y"})
		rx.RecvTime, rx.Body = now, tagLine(station, now.Add(-age), line)
		p.Ingest(rx)
	}
	ingest(40*time.Second, "!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23")
	if ev := next(t, sub, func(*Event) bool { return true }); now.Sub(ev.Time) < 39*time.Second {
		t.Errorf("a 40 s old hub event was stamped %s", ev.Time)
	}
	ingest(3*time.Minute, "!AIVDM,1,1,,B,14eGkT002lo<6sfL22EC<2Qn080A,0*11")
	if ev := next(t, sub, func(*Event) bool { return true }); now.Sub(ev.Time) < 179*time.Second {
		t.Errorf("a 3 minute old hub event was stamped %s", ev.Time)
	}
}
