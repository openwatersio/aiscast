package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Shape and measurements from a v0.71 JSON_NMEA loopback capture. The
// header's station, channel and decoded MMSI deliberately lie.
const radioJSON = `{"class":"AIS","device":"AIS-catcher","version":71,"driver":1,"hardware":"Blog V3","channel":"B","repeat":0,"rxuxtime":%d,"signalpower":-22.5,"ppm":1.25,"mmsi":42,"station_id":99,"uuid":"secret","ipv4":42,"type":1,"nmea":["` + sentence + `"]}`

const multipartJSON = `{"class":"AIS","device":"AIS-catcher","hardware":"Serial 9999999","scaled":true,"channel":"B","type":5,"nmea":["!AIVDM,2,1,9,B,55RGLH82G=qO<DuSB20d4d58TdV2222222222216?hP7B6LB0C3VUk1p,0*17","!AIVDM,2,2,9,B,888888888888880,2*2E"]}`

func TestReceiverMQTTReplay(t *testing.T) {
	dir := t.TempDir()
	p := testPipeline(t)
	p.arch = newArchive(dir, nil)
	sub := p.subscribe()
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	m := dialMQTT(t, srv, "")
	m.send(mqttConnect, 0, connectPacket("x", "anything"))
	m.expect(mqttConnack)
	ts := time.Now().Add(-3 * time.Second).Unix()
	m.send(mqttPublish, 0, publishPacket("ais/data", 0, `{
 "hardware":"serial",
 "msgs":[]
}`))
	m.send(mqttPublish, 0, publishPacket("ais/data", 0, `[{"hardware":"serial"}]`))
	m.send(mqttPublish, 0, publishPacket("ais/data", 0, `{"msgs":[],"uuid":"secret"}`))
	m.send(mqttPublish, 0, publishPacket("ais/data", 0, "[\n"+fmt.Sprintf(radioJSON, ts)+"\n]"))
	m.send(mqttPublish, 0, publishPacket("ais/data", 0, strings.Replace(fmt.Sprintf(radioJSON, ts), sentence, `!prefix\\c:1798891185*52\\`+sentence, 1)))
	m.send(mqttPublish, 4, publishPacket("ais/data", 1, strings.Replace(fmt.Sprintf(radioJSON, ts), sentence, sentence+" ", 1)+"\r\n"))
	m.expect(mqttPubrec)
	m.send(mqttPublish, 12, publishPacket("ais/data", 1, fmt.Sprintf(radioJSON, ts)))
	m.expect(mqttPubrec)
	m.send(mqttPublish, 2, publishPacket("ais/data", 2, multipartJSON))
	m.expect(mqttPuback)
	p.closeArchives()
	var events []*Event
	for i := 0; i < 2; i++ {
		select {
		case ev := <-sub.ch:
			events = append(events, ev)
		case <-time.After(time.Second):
			t.Fatalf("missing live event %d", i)
		}
	}
	if events[0].MMSI != 227006760 || events[0].Channel != 'A' || !events[0].Time.Equal(events[0].RecvTime) || events[0].Station != "station:anon" || len(events[1].Sentences) != 2 {
		t.Fatalf("unexpected events %+v %+v", events[0], events[1])
	}
	rep := p.receivers.bySource["station:anon"]
	if len(rep.Hours) != 2 || rep.Hours[0].Messages != 1 || rep.Hours[1].Messages != 1 || rep.Hours[1].Channel != "B" || rep.Hardware != "" {
		t.Fatalf("bad measurements: %+v", rep)
	}
	raw := allReaders(t, dir)
	var count int
	rp := testPipeline(t)
	replay := rp.subscribe()
	for _, r := range raw {
		for r.next() {
			rx := r.cur
			if rx.Published || strings.Contains(rx.Body, "rxuxtime") || strings.Contains(rx.Body, "rxtime") || strings.Contains(rx.Body, "hardware") || strings.Contains(rx.Body, "uuid") || strings.Contains(rx.Body, "signalpower") || strings.Contains(rx.Body, "ipv4") {
				t.Fatalf("unexpected raw: %+v", rx)
			}
			if err := dispatch(rp, rx.Source, rx); err != nil {
				t.Fatal(err)
			}
			select {
			case ev := <-replay.ch:
				if count >= 2 || ev.ID != events[count].ID || !ev.Time.Equal(events[count].Time) || ev.Station != events[count].Station {
					t.Fatalf("replay mismatch: %+v", ev)
				}
			case <-time.After(time.Second):
				t.Fatal("missing replay event")
			}
			count++
		}
	}
	if count != 2 {
		t.Fatalf("archive count %d", count)
	}
}

func TestReceiverClockStep(t *testing.T) {
	var r receivers
	now := time.Now().UTC().Truncate(time.Hour)
	for _, ts := range []time.Time{now, now.Add(time.Hour), now} {
		r.record("station:a", "A", ts, &catcherObservation{})
	}
	rows := r.bySource["station:a"].Hours
	if len(rows) != 1 || rows[0].Messages != 2 || !rows[0].From.Equal(now) {
		t.Fatalf("out-of-order hours: %+v", rows)
	}
}

func TestReceiverInvalidMessages(t *testing.T) {
	single := fmt.Sprintf(radioJSON, 1)
	if _, ok := mqttCatcher([]byte(strings.Replace(single, sentence, sentence+" ", 1))); !ok {
		t.Fatal("a space after the checksum should be harmless")
	}
	for _, bad := range []string{
		"{", `{"msgs":null}`, `{"msgs":[],"uuid":"secret"}`, `{"msgs":1}`, `{"class":"AIS","device":"AIS-catcher","nmea":[]}`,
		strings.Replace(single, "AIS-catcher", "other", 1),
		strings.Replace(single, `"AIS"`, `"TPV"`, 1),
		strings.Replace(single, "*23", "*00", 1),
		strings.Replace(single, sentence, `!prefix\\c:1798891185*52\\`+sentence, 1),
		strings.Replace(single, "*23", `*23\n`+sentence, 1),
		strings.Replace(multipartJSON, ",2,2,9,B", ",2,1,9,B", 1),
		strings.Replace(single, sentence, sentence+`","`+sentence, 1),
	} {
		if _, ok := mqttCatcher([]byte(bad)); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestReceiverReport(t *testing.T) {
	p := testPipeline(t)
	noAuth = false
	defer func() { noAuth = true }()
	kid, priv := testIssuer(t, p)
	now := time.Now().UTC()
	token := func(subject, role string) string {
		return signedToken(t, priv, Claims{Kid: kid, Sub: subject, Role: role, Exp: now.Add(time.Hour).Unix()})
	}
	handler := httpHandler(p)
	get := func(bearer string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/v1/receiver?station=other", nil)
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	if w := get(token("one", "personal")); w.Code != 200 || w.Body.String() != `{"mqtt_json":true,"hours":[]}` {
		t.Fatalf("report before first publish: %d %s", w.Code, w.Body)
	}
	probe := httptest.NewRequest("OPTIONS", "/v1/receiver", nil)
	headers := httptest.NewRecorder()
	handler.ServeHTTP(headers, probe)
	if headers.Code != http.StatusNoContent || !strings.Contains(headers.Header().Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Fatalf("preflight %d %+v", headers.Code, headers.Header())
	}
	msg := fmt.Sprintf(radioJSON, now.Unix())
	for _, source := range []string{"station:one", "station:two"} {
		for _, body := range []string{msg, strings.Replace(msg, "-22.5", "-12.5", 1), strings.Replace(strings.Replace(msg, "1.25", "null", 1), "-22.5", `"bad"`, 1)} {
			if !p.ingestCatcher(source, []byte(`{"msgs":[`+body+`]}`), now) {
				t.Fatal("unexpected HTTP rejection")
			}
		}
	}
	for _, subject := range []string{"one", "two"} {
		w := get(token(subject, "personal"))
		var report receiverReport
		if w.Code != 200 || w.Header().Get("Cache-Control") != "private, no-store" || w.Header().Get("Access-Control-Allow-Origin") != "*" || json.Unmarshal(w.Body.Bytes(), &report) != nil || len(report.Hours) != 1 || report.Hardware != "RTL-SDR" || *report.Version != 71 {
			t.Fatalf("bad response: %d %s", w.Code, w.Body)
		}
		h := report.Hours[0]
		if h.Messages != 3 || h.Channel != "A" || h.PPMSamples != 2 || h.SignalSamples != 2 || *h.Signal != -17.5 || *h.PPM != 1.25 {
			t.Fatalf("bad report %+v", h)
		}
	}
	for _, bearer := range []string{"", "bogus", token("one", "partner")} {
		if w := get(bearer); w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthorized: %d %s", w.Code, w.Body)
		}
	}
	if w := get(token("other", "personal")); w.Code != 200 || w.Body.String() != `{"mqtt_json":true,"hours":[]}` {
		t.Errorf("another station: %d %s", w.Code, w.Body)
	}
	p.receivers.prune(now.Truncate(time.Hour).Add(24 * time.Hour))
	if len(p.receivers.bySource) != 0 {
		t.Fatal("expired records retained")
	}
}

// One MQTT publication must not bypass the per-sentence limit by packaging
// several fragments together or leave an incomplete transmission in the assembler.
func TestReceiverMultipartLimit(t *testing.T) {
	p := testPipeline(t)
	old := publishLimit
	publishLimit = newLimiter("publish", 1)
	defer func() { publishLimit = old }()
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	m := dialMQTT(t, srv, "")
	m.send(mqttConnect, 0, connectPacket("x", "anything"))
	m.expect(mqttConnack)
	m.send(mqttPublish, 2, publishPacket("ais/data", 1, multipartJSON))
	m.expect(mqttPuback)
	if len(p.pending) != 0 || p.stats.events.Load() != 0 || len(p.receivers.bySource) > 0 {
		t.Fatal("a partial over-budget message reached the pipeline")
	}
}

func TestReceiverJSONIsolation(t *testing.T) {
	const source = "station:."
	now := time.Now().UTC()
	m, ok := mqttCatcher([]byte(multipartJSON))
	if !ok {
		t.Fatal("bad fixture")
	}
	want := testPipeline(t)
	sub := want.subscribe()
	want.ingestMQTTCatcher(source, now, m)
	first := <-sub.ch
	p := testPipeline(t)
	p.arch = newArchive(t.TempDir(), nil)
	old := Reception{Source: source, Station: source, RecvTime: now, Body: "!AIVDM,2,1,9,B,53GQrVH2HFaLD4Hv221@4h5HE86222222222220l1P;4840Ht0000000,0*17", Published: true}
	p.Ingest(old)
	if len(p.pending) != 1 {
		t.Fatal("expected unfinished message")
	}
	http := testPipeline(t)
	http.Ingest(old)
	httpEvents := http.subscribe()
	batch := jsonaiscatcher{Msgs: []catcherMessage{{NMEA: []string{m.NMEA[0] + "\r\n", m.NMEA[1] + "\r\n"}}}}
	raw, _ := json.Marshal(batch)
	if !http.ingestCatcher(source, raw, now.Add(time.Millisecond)) {
		t.Fatal("bad HTTP fixture")
	}
	live := p.subscribe()
	p.ingestMQTTCatcher(source, now.Add(time.Millisecond), m)
	p.closeArchives()
	rp := testPipeline(t)
	rp.receivers = nil
	replayed := rp.subscribe()
	for _, r := range allReaders(t, p.arch.dir) {
		for r.next() {
			if err := dispatch(rp, r.source, r.cur); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, sub := range []*subscriber{live, replayed, httpEvents} {
		select {
		case ev := <-sub.ch:
			if ev.ID != first.ID || ev.MMSI != first.MMSI || ev.Station != source || len(ev.Sentences) != 2 || ev.Sentences[0] != m.NMEA[0] || ev.Sentences[1] != m.NMEA[1] {
				t.Fatalf("bad assembly: %+v", ev)
			}
		case <-time.After(time.Second):
			t.Fatal("missing event")
		}
	}
}

func TestReceiverModerationAndTime(t *testing.T) {
	now := time.Now().UTC()
	for _, blocked := range []bool{false, true} {
		p := testPipeline(t)
		p.blocked = map[string]bool{"station:s": blocked}
		sub := p.subscribe()
		s := strings.Replace(fmt.Sprintf(radioJSON, now.Unix()), sentence, "!AIVDM,1,1,,2,13HOI:0P0000VOHLCnHQKwvL05Ip,0*50", 1)
		s = strings.Replace(s, `"rxuxtime":`, `"rxtime":"16000101000000","rxuxtime":`, 1)
		m, ok := mqttCatcher([]byte(s))
		if !ok {
			t.Fatal("bad fixture")
		}
		p.ingestMQTTCatcher("station:s", now, m)
		if blocked {
			if len(p.receivers.bySource) != 0 || p.stats.blocked.Load() != 1 {
				t.Error("blocked station retained")
			}
		} else {
			ev := <-sub.ch
			if !ev.Time.Equal(now) || ev.Channel != 'B' || p.receivers.bySource["station:s"].Hours[0].Channel != "B" {
				t.Fatalf("bad event: %+v", ev)
			}
		}
		m, ok = mqttCatcher([]byte(strings.Replace(s, `"16000101000000"`, "123", 1)))
		if !ok || m.RxTime != "" {
			t.Fatalf("non-string timestamp not ignored: %+v", m)
		}
		m, ok = mqttCatcher([]byte(strings.Replace(s, "16000101000000", "invalid", 1)))
		if !ok || m.RxTime != "" {
			t.Fatalf("invalid timestamp not ignored: %+v", m)
		}
	}
}

func TestReceiverMetadataPerMessage(t *testing.T) {
	p := testPipeline(t)
	m := catcherMessage{Signal: json.RawMessage(`"` + strings.Repeat("x", 512<<10) + `"`), PPM: json.RawMessage("1.5")}
	o := m.observation(p)
	if o.signal != nil || o.ppm == nil || *o.ppm != 1.5 {
		t.Fatalf("bad readings: %+v", o)
	}
	m.PPM = json.RawMessage("5")
	for range 100 {
		p.receivers.record("station:s", "B", time.Now(), o)
	}
	if *p.receivers.bySource["station:s"].Hours[0].PPM != 1.5 {
		t.Fatal("metadata re-read")
	}
}

func TestReceiverArchiveSubjects(t *testing.T) {
	if dispatch(testPipeline(t), "", Reception{Station: "udp:other"}) == nil {
		t.Fatal("unidentified source accepted")
	}
	for _, subject := range []string{".", "..", "../other", "a/b", "a:.", "/"} {
		for _, legacy := range []bool{false, true} {
			p := testPipeline(t)
			now := time.Now().UTC()
			source := stationSource(subject)
			p.arch = newArchive(t.TempDir(), nil)
			if legacy {
				p.arch.keyFn = func(src string, t time.Time) string {
					return filepath.Join(licenseOf(src), strings.ReplaceAll(src, ":", "/"), t.Format("2006/01/02/15")+".gz")
				}
			} else if !strings.HasPrefix(p.arch.key(source, now), "CC0-1.0/station/~") {
				t.Errorf("unescaped %q", subject)
			}
			m, ok := mqttCatcher([]byte(multipartJSON))
			if !ok {
				t.Fatal("bad fixture")
			}
			p.ingestMQTTCatcher(source, now, m)
			p.closeArchives()
			rp := testPipeline(t)
			sub := rp.subscribe()
			for _, r := range allReaders(t, p.arch.dir) {
				for r.next() {
					if err := dispatch(rp, r.source, r.cur); err != nil {
						t.Fatal(err)
					}
				}
			}
			select {
			case ev := <-sub.ch:
				if ev.Source != source || ev.Station != source {
					t.Errorf("bad station on replay: %+v", ev)
				}
			default:
				t.Fatalf("missing replay for %s legacy=%v", subject, legacy)
			}
		}
	}
}

func TestReceiverArchiveHourCollision(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	short, long := "station:harbour", "station:harbour:2027:01:02:12.gz"
	for _, order := range [][]string{{short, long}, {long, short}} {
		for _, legacy := range []bool{false, true} {
			p := testPipeline(t)
			p.arch = newArchive(t.TempDir(), nil)
			if legacy {
				if err := os.MkdirAll(filepath.Join(p.arch.dir, p.arch.key(short, now)), 0755); err != nil {
					t.Fatal(err)
				}
			}
			for _, src := range order {
				p.Ingest(Reception{Source: src, Station: src, RecvTime: now, Body: sentence, Published: true})
			}
			p.closeArchives()
			readers := allReaders(t, p.arch.dir)
			if len(readers) != 2 {
				t.Fatalf("got %d readers", len(readers))
			}
			for _, r := range readers {
				if !r.next() {
					t.Fatal("empty hour")
				}
			}
		}
	}
}

func TestReceiverTaggedHTTPIsolation(t *testing.T) {
	now := time.Now().UTC()
	const source = "station:test"
	const tag = "\\c:123*69\\"
	p := testPipeline(t)
	p.arch = newArchive(t.TempDir(), nil)
	p.Ingest(Reception{Source: source, Station: source, RecvTime: now, Body: "!AIVDM,2,1,9,B,53GQrVH2HFaLD4Hv221@4h5HE86222222222220l1P;4840Ht0000000,0*17", Published: true})
	m, ok := mqttCatcher([]byte(multipartJSON))
	if !ok {
		t.Fatal("fixture")
	}
	lines := []string{tag + m.NMEA[0], tag + m.NMEA[1]}
	body, _ := json.Marshal(jsonaiscatcher{Msgs: []catcherMessage{{NMEA: lines}}})
	live := p.subscribe()
	p.ingestCatcher(source, body, now.Add(time.Millisecond))
	p.closeArchives()
	rp := testPipeline(t)
	replay := rp.subscribe()
	for _, r := range allReaders(t, p.arch.dir) {
		for r.next() {
			if err := dispatch(rp, r.source, r.cur); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, s := range []*subscriber{live, replay} {
		select {
		case ev := <-s.ch:
			if ev.MMSI != 371580000 || len(ev.Sentences) != 2 || ev.Sentences[0] != lines[0] || ev.Sentences[1] != lines[1] {
				t.Fatalf("mixed event: %+v", ev)
			}
		default:
			t.Fatal("no event")
		}
	}
}
