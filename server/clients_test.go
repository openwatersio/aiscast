package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestClientProduct(t *testing.T) {
	for ua, want := range map[string]string{
		"AIS-catcher/0.61": "AIS-catcher/0.61",
		"signalk-aiscast/1.4.0 node/24.1 (linux; arm)": "signalk-aiscast/1.4.0",
		"AIS-catcher/0.61\t(linux)":                    "AIS-catcher/0.61",
		"  curl/8.7.1":                                 "curl/8.7.1",
		"Mozilla/5.0 (X11; Linux x86_64)":              "Mozilla/5.0",
		"AIS-catcher":                                  "AIS-catcher",
		"":                                             "",
		"<script>alert(1)</script>":                    "",
		"name/1\x00":                                   "",
		strings.Repeat("a", clientMax+1):               "",
		"aiscast/" + strings.Repeat("f", 40) + "-modified": "aiscast/" + strings.Repeat("f", 40) + "-modified",
	} {
		if got := clientProduct(ua); got != want {
			t.Errorf("clientProduct(%q) = %q, want %q", ua, got, want)
		}
	}
}

// Each transport notes itself and its client on the token's station, and the last one to feed is what shows.
func TestStationsShowViaAndClient(t *testing.T) {
	p := testPipeline(t)
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	now := time.Now()
	p.Ingest(Reception{Source: "udp:abc", Station: "udp:abc", RecvTime: now, Body: "!AIVDM,1,1,,A,15NJ5cPP00o?8pHG8CpSWwvP2<1h,0*6E"})
	row := func() stationRow { return rowOf(t, p.stationRows(time.Now()), "station:anon") }

	post := func(body, ua string) int {
		req, _ := http.NewRequest("POST", srv.URL+"/v1/receive", strings.NewReader(body))
		req.Header.Set("User-Agent", ua)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := post(sentence, "AIS-catcher/0.61 (Raspberry Pi; secret detail)"); code != 200 {
		t.Fatalf("receive: %d", code)
	}
	if r := row(); r.Via != "http" || r.Client != "AIS-catcher/0.61" {
		t.Errorf("after http: via %q client %q", r.Via, r.Client)
	}
	if code := post(`{"msgs":`, "curl/8.7.1"); code != 400 { // a refused post says nothing about how the station feeds
		t.Fatalf("bad envelope: %d", code)
	}
	if r := row(); r.Client != "AIS-catcher/0.61" {
		t.Errorf("a refused post changed the client to %q", r.Client)
	}
	if code := post("", "curl/8.7.1"); code != 200 { // nor does a post with no sentence in it
		t.Fatalf("empty post: %d", code)
	}
	for _, body := range []string{`{"msgs":[]}`, `{"msgs":[{"nmea":[""]}]}`} {
		if code := post(body, "curl/8.7.1"); code != 200 {
			t.Fatalf("empty envelope %s: %d", body, code)
		}
	}
	if r := row(); r.Client != "AIS-catcher/0.61" {
		t.Errorf("an empty post changed the client to %q", r.Client)
	}
	if r := rowOf(t, p.stationRows(time.Now()), "udp:abc"); r.Via != "udp" || r.Client != "" {
		t.Errorf("udp station: via %q client %q", r.Via, r.Client)
	}

	var stats struct {
		Stations struct {
			ByVia    map[string]int `json:"by_via"`
			ByClient map[string]int `json:"by_client"`
		}
	}
	res, err := http.Get(srv.URL + "/v1/stats")
	if err != nil {
		t.Fatal(err)
	}
	json.NewDecoder(res.Body).Decode(&stats)
	res.Body.Close()
	if v, c := stats.Stations.ByVia, stats.Stations.ByClient; v["http"] != 1 || v["udp"] != 1 || len(v) != 2 || c["AIS-catcher/0.61"] != 1 || len(c) != 1 {
		t.Errorf("stats: by_via %v by_client %v", v, c)
	}

	// A subscriber that never publishes leaves the station as it was; its first accepted publish frame notes it.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream", &websocket.DialOptions{HTTPHeader: http.Header{"User-Agent": {"signalk-aiscast/1.4.0"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if r := row(); r.Via != "http" {
		t.Errorf("after a connect without a publish: via %q", r.Via)
	}
	wsWriteJSON(ctx, c, map[string]any{"type": "publish", "nmea": []string{"!BSVDM,1,1,,B,13noH:00000H@P@RSPEakGK@0D33,0*43"}})
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var f struct{ Type string }
		json.Unmarshal(data, &f)
		if f.Type == "ack" {
			break
		}
	}
	if r := row(); r.Via != "ws" || r.Client != "signalk-aiscast/1.4.0" {
		t.Errorf("after ws: via %q client %q", r.Via, r.Client)
	}

	// The stream is still open when another client feeds; its next publish shows it again.
	if code := post(sentence, "AIS-catcher/0.61"); code != 200 || row().Via != "http" {
		t.Fatalf("second http post: %d, via %q", code, row().Via)
	}
	wsWriteJSON(ctx, c, map[string]any{"type": "publish", "nmea": []string{sentence}})
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var f struct{ Type string }
		json.Unmarshal(data, &f)
		if f.Type == "ack" {
			break
		}
	}
	if r := row(); r.Via != "ws" || r.Client != "signalk-aiscast/1.4.0" {
		t.Errorf("after the stream's second publish: via %q client %q", r.Via, r.Client)
	}

	m := dialMQTT(t, srv, "")
	m.send(mqttConnect, 0, connectPacket("x", "anything"))
	m.expect(mqttConnack)
	m.send(mqttPublish, 0x02, publishPacket("ais/data", 7, sentence+"\n"))
	m.expect(mqttPuback)
	if r := row(); r.Via != "mqtt" || r.Client != "Go-http-client/1.1" {
		t.Errorf("after mqtt: via %q client %q", r.Via, r.Client)
	}
}

// A node's stations are fed by the node, so they show how its token feeds.
func TestNodeStationsShowTheNodesClient(t *testing.T) {
	n := newStationNames()
	n.noteFeed("station:mldsa44:node", "ws", "aiscast/abc123")
	r := stationRow{Station: "station:mldsa44:node/station:ed25519:a", Source: "station:mldsa44:node"}
	n.decorate(&r)
	if r.Via != "ws" || r.Client != "aiscast/abc123" {
		t.Errorf("via %q client %q", r.Via, r.Client)
	}
	n.locked["station:mldsa44:node"] = true
	locked := stationRow{Station: "station:mldsa44:node", Source: "station:mldsa44:node"}
	n.decorate(&locked)
	if locked.Via != "ws" || locked.Client != "" {
		t.Errorf("a locked station has via %q client %q", locked.Via, locked.Client)
	}
	feed := stationRow{Station: "kystverket", Source: "kystverket"}
	n.decorate(&feed)
	if feed.Via != "" || feed.Client != "" {
		t.Errorf("a feed has via %q client %q", feed.Via, feed.Client)
	}
}

func TestMintRecordsWhatAsked(t *testing.T) {
	p := mintPipeline(t)
	st, err := openStore(filepath.Join(t.TempDir(), "aiscast.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if err := p.names.attach(st); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		header, value, want string
	}{
		{"User-Agent", "docker-shipfeeder/2026.10 curl/8.7.1", "docker-shipfeeder/2026.10"},
		{"Origin", "https://openwaters.io", "web"},
		{"Origin", "http://openplotter.local:3000", "web"},
		{"Origin", "null", "web"},
		{"X-Nothing", "", ""},
	} {
		k := newTestKey()
		r := httptest.NewRequest("POST", "/v1/keys", strings.NewReader(k.signed(time.Now().Unix(), false, nil, nil)))
		r.RemoteAddr = "10.8.0.1:1"
		r.Header.Set("User-Agent", "Mozilla/5.0 (a browser)") // what a page sends beside its Origin
		if c.header != "Origin" {
			r.Header.Del("User-Agent")
		}
		r.Header.Set(c.header, c.value)
		w := httptest.NewRecorder()
		p.serveKeys(w, r)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", c.header, w.Code, w.Body)
		}
		var got string
		if err := st.db.QueryRow(`SELECT minted_by FROM stations WHERE id = ?`, stationSource(k.sub())).Scan(&got); err != nil || got != c.want {
			t.Errorf("%s %q: minted_by %q (%v), want %q", c.header, c.value, got, err, c.want)
		}
		if strings.Contains(w.Body.String(), "minted") {
			t.Errorf("the answer names what asked: %s", w.Body)
		}
		// Heard, so /v1/stats counts it.
		p.stations.event(&Event{Station: stationSource(k.sub()), Source: stationSource(k.sub()), Time: time.Now(), MMSI: 1})
	}
	// A token nobody fed with is in no count.
	r := httptest.NewRequest("POST", "/v1/keys", strings.NewReader(newTestKey().signed(time.Now().Unix(), false, nil, nil)))
	r.RemoteAddr = "10.8.0.2:1"
	r.Header.Set("User-Agent", "never-fed/1")
	p.serveKeys(httptest.NewRecorder(), r)

	w := httptest.NewRecorder()
	p.serveStats(w, httptest.NewRequest("GET", "/v1/stats", nil))
	var stats struct {
		Stations struct {
			ByMint map[string]int `json:"by_mint"`
		}
	}
	json.Unmarshal(w.Body.Bytes(), &stats)
	if m := stats.Stations.ByMint; len(m) != 2 || m["docker-shipfeeder/2026.10"] != 1 || m["web"] != 3 {
		t.Errorf("by_mint: %v", m)
	}
	w = httptest.NewRecorder()
	p.serveStations(w, httptest.NewRequest("GET", "/v1/stations", nil))
	if w.Code != 200 || strings.Contains(w.Body.String(), "shipfeeder") {
		t.Errorf("/v1/stations lists what asked: %d %s", w.Code, w.Body)
	}
}

// A node's stations are one install of its software, so the counts take them once.
func TestStatsCountANodeOnce(t *testing.T) {
	p := testPipeline(t)
	p.names.noteFeed("station:mldsa44:node", "ws", "aiscast/abc123")
	p.names.noteMint([]string{"station:mldsa44:node"}, "aiscast/abc123")
	for _, id := range []string{"station:mldsa44:node/station:ed25519:a", "station:mldsa44:node/station:ed25519:b"} {
		p.stations.event(&Event{Station: id, Source: "station:mldsa44:node", Time: time.Now(), MMSI: 1})
	}
	p.names.locked["station:mldsa44:node/station:ed25519:a"] = true // the row that sorts first hides its client
	w := httptest.NewRecorder()
	p.serveStats(w, httptest.NewRequest("GET", "/v1/stats", nil))
	var stats struct {
		Stations struct {
			Total    int
			ByVia    map[string]int `json:"by_via"`
			ByClient map[string]int `json:"by_client"`
			ByMint   map[string]int `json:"by_mint"`
		}
	}
	json.Unmarshal(w.Body.Bytes(), &stats)
	if s := stats.Stations; s.Total != 2 || s.ByVia["ws"] != 1 || s.ByClient["aiscast/abc123"] != 1 || s.ByMint["aiscast/abc123"] != 1 {
		t.Errorf("stats: %+v", s)
	}

	// /metrics carries the same counts, with the clients past its bound folded into one series.
	for i := range stationClientSeries + 2 {
		id := fmt.Sprintf("station:ed25519:%02d", i)
		p.names.noteFeed(id, "http", fmt.Sprintf("rare-%02d/1", i))
		p.stations.event(&Event{Station: id, Source: id, Time: time.Now(), MMSI: 1})
	}
	p.names.noteFeed("station:ed25519:00", "http", "aiscast/abc123") // two installs: the busiest client
	var b strings.Builder
	p.writeStationMetrics(&b, time.Now())
	for _, want := range []string{
		`aiscast_stations_by_via{via="ws"} 1`,
		fmt.Sprintf(`aiscast_stations_by_via{via="http"} %d`, stationClientSeries+2),
		`aiscast_stations_by_client{client="aiscast/abc123"} 2`,
		`aiscast_stations_by_client{client="(other)"} 2`,
		`aiscast_stations_by_mint{by="aiscast/abc123"} 1`,
	} {
		if !strings.Contains(b.String(), want+"\n") {
			t.Errorf("metrics lack %s:\n%s", want, b.String())
		}
	}
	if n := strings.Count(b.String(), "aiscast_stations_by_client{"); n != stationClientSeries+1 {
		t.Errorf("%d client series, want %d and other", n, stationClientSeries)
	}
}

func TestReceiverProduct(t *testing.T) {
	for desc, want := range map[string]string{
		"AIS-catcher v0.71":                    "AIS-catcher/0.71",
		"AIS-catcher v0.71-12-gabc1234":        "AIS-catcher/0.71-12-gabc1234",
		"  AIS-catcher\tv0.70 extra":           "AIS-catcher/0.70",
		"OtherFeeder 2.1":                      "", // not a feeder this server knows
		"Marina 3":                             "",
		"mmsi 367123456":                       "",
		"AIS-catcher v1/2":                     "",
		"docker-shipfeeder 2026.10":            "docker-shipfeeder/2026.10",
		"AIS-catcher":                          "",
		"My receiver in the shed":              "",
		"Foo/1 v2":                             "",
		"AIS-catcher v":                        "",
		"":                                     "",
		"<b>x</b> v1":                          "",
		"name v1\x00":                          "",
		strings.Repeat("a", clientMax) + " v1": "",
	} {
		if got := receiverProduct(desc); got != want {
			t.Errorf("receiverProduct(%q) = %q, want %q", desc, got, want)
		}
	}
}

// AIS-catcher sends no User-Agent: its envelope's receiver description names it.
func TestEnvelopeNamesTheClient(t *testing.T) {
	p := testPipeline(t)
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	post := func(body, ua string) {
		t.Helper()
		req, _ := http.NewRequest("POST", srv.URL+"/v1/receive", strings.NewReader(body))
		req.Header.Set("User-Agent", ua) // empty sends none
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("receive %s: %d", body, res.StatusCode)
		}
	}
	client := func() string { return rowOf(t, p.stationRows(time.Now()), "station:anon").Client }
	envelope := func(receiver, nmea string) string {
		return `{"protocol":"jsonaiscatcher","receiver":` + receiver + `,"msgs":[{"rxtime":"20260901120039","nmea":["` + nmea + `"]}]}`
	}

	post(envelope(`{"description":"AIS-catcher v0.70","version":70,"engine":null}`, sentence), "")
	if got := client(); got != "AIS-catcher/0.70" {
		t.Errorf("envelope alone: client %q", got)
	}
	post(envelope(`{"description":"AIS-catcher v0.70"}`, sentence), "docker-shipfeeder/2026.10")
	if got := client(); got != "docker-shipfeeder/2026.10" { // a User-Agent that names a product wins
		t.Errorf("with a User-Agent: client %q", got)
	}
	post(envelope(`{"description":"AIS-catcher v0.71"}`, ""), "")
	if got := client(); got != "docker-shipfeeder/2026.10" { // an envelope with no sentence is not a feed
		t.Errorf("an empty envelope changed the client to %q", got)
	}
	post(envelope(`{"description":"<script>"}`, sentence), "")
	if got := client(); got != "" {
		t.Errorf("a description that is no product: client %q", got)
	}
	post(envelope(`{"description":"AIS-catcher v0.71"}`, sentence), "(custom agent)") // a User-Agent that names nothing
	if got := client(); got != "AIS-catcher/0.71" {
		t.Errorf("a refused User-Agent: client %q", got)
	}
	post(envelope(`{"description":"AIS-catcher v0.71"}`, sentence), "Mozilla/5.0 (X11)")
	if got := client(); got != "Mozilla/5.0" {
		t.Errorf("a browser User-Agent: client %q", got)
	}
	post(envelope(`{"description":"AIS-catcher v0.71"}`, sentence), "")
	// A receiver block of another shape names nothing, and the post is still taken.
	for _, receiver := range []string{`{}`, `null`, `"AIS-catcher v0.71"`, `{"description":71}`, `[1]`} {
		post(envelope(receiver, sentence), "")
		if got := client(); got != "" {
			t.Errorf("receiver %s: client %q", receiver, got)
		}
		post(envelope(`{"description":"AIS-catcher v0.71"}`, sentence), "")
	}
	post(sentence, "") // plain lines carry no envelope
	if got := client(); got != "" {
		t.Errorf("plain lines: client %q", got)
	}
}

func TestClientIDProduct(t *testing.T) {
	for id, want := range map[string]string{
		"docker-shipfeeder/2026.10":            "docker-shipfeeder/2026.10",
		"docker-shipfeeder/20261212-1430_ab_m": "docker-shipfeeder/20261212-1430_ab_m",
		"AIS-catcher/0.71":                     "AIS-catcher/0.71",
		"":                                     "",
		"mqttjs_3f2a1b9c":                      "", // a random id
		"raspberrypi-ais":                      "", // a host's name
		"boat/aft":                             "", // no version
		"mmsi/367123456":                       "", // not a feeder: a vessel's number
		"KD2ABC/1":                             "",
		"docker-shipfeeder/v1":                 "",
		"AIS-catcher/1/b":                      "",
		"/1":                                   "",
		"AIS-catcher/1 extra":                  "",
		"AIS-catcher/1\x00":                    "",
		"AIS-catcher/1" + strings.Repeat("0", clientMax): "",
	} {
		if got := clientIDProduct(id); got != want {
			t.Errorf("clientIDProduct(%q) = %q, want %q", id, got, want)
		}
	}
}

// AIS-catcher's MQTT connection sends no User-Agent: a client id set to a product and version names the client.
func TestMQTTClientIDNamesTheClient(t *testing.T) {
	p := testPipeline(t)
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	feed := func(ua, clientID string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream", &websocket.DialOptions{
			Subprotocols: []string{"mqtt"}, HTTPHeader: http.Header{"User-Agent": {ua}}, // empty sends none
		})
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		nc := websocket.NetConn(ctx, c, websocket.MessageBinary)
		m := &mqttClient{t: t, nc: nc, br: bufio.NewReader(nc), ws: c}
		body := append(mqttStr("MQTT"), 4, 0x02|0x80|0x40, 0, 0)
		body = append(body, mqttStr(clientID)...)
		body = append(append(body, mqttStr("x")...), mqttStr("anything")...)
		m.send(mqttConnect, 0, body)
		m.expect(mqttConnack)
		m.send(mqttPublish, 0x02, publishPacket("ais/data", 7, sentence+"\n"))
		m.expect(mqttPuback)
		r := rowOf(t, p.stationRows(time.Now()), "station:anon")
		if r.Via != "mqtt" {
			t.Errorf("via %q", r.Via)
		}
		return r.Client
	}
	if got := feed("", "docker-shipfeeder/2026.10"); got != "docker-shipfeeder/2026.10" {
		t.Errorf("client id alone: client %q", got)
	}
	if got := feed("", ""); got != "" { // AIS-catcher as it ships
		t.Errorf("empty client id: client %q", got)
	}
	if got := feed("", "mqttjs_3f2a1b9c"); got != "" {
		t.Errorf("a random client id: client %q", got)
	}
	if got := feed("AIS-catcher/0.72", "docker-shipfeeder/2026.10"); got != "AIS-catcher/0.72" { // a User-Agent wins
		t.Errorf("with a User-Agent: client %q", got)
	}
}
