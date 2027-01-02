package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	m.send(mqttPublish, 4, publishPacket("ais/data", 1, fmt.Sprintf(radioJSON, ts)+"\r\n"))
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
	if events[0].MMSI != 227006760 || events[0].Channel != 'A' || events[0].Time.Unix() != ts || events[0].Station != "station:anon" || len(events[1].Sentences) != 2 {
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
			if rx.Published || strings.Contains(rx.Body, "hardware") || strings.Contains(rx.Body, "uuid") || strings.Contains(rx.Body, "signalpower") || strings.Contains(rx.Body, "ipv4") {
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

func TestReceiverInvalidMessages(t *testing.T) {
	single := fmt.Sprintf(radioJSON, 1)
	for _, bad := range []string{
		"{", `{"class":"AIS","device":"AIS-catcher","nmea":[]}`,
		strings.Replace(single, "AIS-catcher", "other", 1),
		strings.Replace(single, `"AIS"`, `"TPV"`, 1),
		strings.Replace(single, "*23", "*00", 1),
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
	if w := get(token("one", "personal")); w.Code != 200 || w.Body.String() != `{"hours":[]}` {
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
	if w := get(token("other", "personal")); w.Code != 200 || w.Body.String() != `{"hours":[]}` {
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
