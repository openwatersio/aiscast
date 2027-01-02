package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/BertoldVdb/go-ais/aisnmea"
)

// Keep optional metadata opaque until the HTTP batch has been accepted. A different
// type here must never reject an otherwise usable HTTP batch, including on replay.
type catcherMessage struct {
	NMEA     []string        `json:"nmea"`
	RxTime   string          `json:"rxtime,omitempty"`
	Signal   json.RawMessage `json:"signalpower,omitempty"`
	PPM      json.RawMessage `json:"ppm,omitempty"`
	Hardware json.RawMessage `json:"hardware,omitempty"`
	Driver   json.RawMessage `json:"driver,omitempty"`
	Version  json.RawMessage `json:"version,omitempty"`
}

// Decode optional metadata once per message, even if an HTTP sender batches
// thousands of sentences under one reading.
type catcherObservation struct {
	hardware        string
	version, driver *int
	signal, ppm     *float64
	assembly        *aisnmea.NMEACodec
	sentences       []string
}

func (m *catcherMessage) observation(p *Pipeline) *catcherObservation {
	o := &catcherObservation{}
	if p.receivers != nil {
		o.hardware, o.driver, o.version = hardwareFamily(m.Hardware), receiverCode(m.Driver), receiverCode(m.Version)
		o.signal, o.ppm = reading(m.Signal), reading(m.PPM)
	}
	// A complete array must not share a sequence slot with an unfinished
	// NMEA line from a different transmission, live or on replay.
	if len(m.NMEA) > 1 && len(m.NMEA) <= 9 {
		lines := make([]string, len(m.NMEA))
		for i, line := range m.NMEA {
			lines[i] = stripTrailingFields(strings.TrimSpace(line))
		}
		if validFragments(lines, true) {
			o.assembly = aisnmea.NMEACodecNew(p.codec)
			o.sentences = lines
		}
	}
	return o
}

type receiverHour struct {
	From          time.Time `json:"from"`
	Channel       string    `json:"channel"`
	Messages      int       `json:"messages"`
	Signal        *float64  `json:"signalpower,omitempty"`
	PPM           *float64  `json:"ppm,omitempty"`
	SignalSamples int       `json:"signal_samples,omitempty"`
	PPMSamples    int       `json:"ppm_samples,omitempty"`
}

type receiverReport struct {
	Hardware string         `json:"hardware,omitempty"`
	Driver   *int           `json:"driver,omitempty"`
	Version  *int           `json:"version,omitempty"`
	Hours    []receiverHour `json:"hours"`
}

// This short-lived view is private to a publishing token. Never include it on
// Event, which travels to other people, or the public station row.
type receivers struct {
	mu        sync.Mutex
	nextSweep time.Time
	bySource  map[string]*receiverReport
}

func (r *receivers) prune(hour time.Time) {
	if hour.Add(time.Hour).Equal(r.nextSweep) {
		return
	}
	r.nextSweep = hour.Add(time.Hour)
	cutoff := hour.Add(-23 * time.Hour)
	for id, report := range r.bySource {
		for len(report.Hours) > 0 && report.Hours[0].From.Before(cutoff) {
			report.Hours = report.Hours[1:]
		}
		if n := len(report.Hours); n > 0 && report.Hours[n-1].From.After(hour) {
			// The clock moved backwards. The latest device may be from
			// the future too, so discard its label along with those rows.
			report.Hardware, report.Version, report.Driver = "", nil, nil
			for len(report.Hours) > 0 && report.Hours[len(report.Hours)-1].From.After(hour) {
				report.Hours = report.Hours[:len(report.Hours)-1]
			}
		}
		if len(report.Hours) == 0 {
			delete(r.bySource, id)
		}
	}
}

// USB product strings are free text and may contain serial numbers or operator names.
func hardwareFamily(raw json.RawMessage) string {
	var label string
	if len(raw) == 0 || len(raw) > 128 || json.Unmarshal(raw, &label) != nil {
		return ""
	}
	switch strings.ToUpper(label) {
	case "RTL-SDR", "RTLSDR", "RTL-SDR BLOG V3", "RTL-SDR BLOG V4", "BLOG V3", "BLOG V4", "RTL2832U", "RTL2838UHIDIR":
		return "RTL-SDR"
	case "AIRSPY", "AIRSPY MINI", "AIRSPY R2":
		return "Airspy"
	case "UDP", "RTLTCP", "SERIAL":
		return strings.ToUpper(label)
	}
	return ""
}

func receiverCode(raw json.RawMessage) *int {
	var n int
	if len(raw) == 0 || len(raw) > 5 || raw[0] < '0' || raw[0] > '9' || json.Unmarshal(raw, &n) != nil || n > 65535 {
		return nil
	}
	return &n
}

func reading(raw json.RawMessage) *float64 {
	var f float32
	if len(raw) == 0 || len(raw) > 64 || string(raw) == "null" || json.Unmarshal(raw, &f) != nil {
		return nil
	}
	v := float64(f)
	return &v
}

func addSample(mean **float64, count *int, value *float64) {
	if value == nil {
		return
	}
	if *mean == nil {
		*mean = new(float64)
	}
	(*count)++
	**mean += (*value - **mean) / float64(*count)
}

func (r *receivers) record(source, channel string, now time.Time, msg *catcherObservation) {
	if channel != "A" && channel != "B" {
		return
	}
	hour := now.UTC().Truncate(time.Hour)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prune(hour)
	if r.bySource == nil {
		r.bySource = map[string]*receiverReport{}
	}
	rep := r.bySource[source]
	if rep == nil {
		rep = &receiverReport{}
		r.bySource[source] = rep
	}
	rep.Hardware = msg.hardware
	rep.Driver = msg.driver
	rep.Version = msg.version
	i := len(rep.Hours) - 1
	for i >= 0 && rep.Hours[i].From.Equal(hour) && rep.Hours[i].Channel != channel {
		i--
	}
	if i < 0 || !rep.Hours[i].From.Equal(hour) {
		i = len(rep.Hours)
		rep.Hours = append(rep.Hours, receiverHour{From: hour, Channel: channel})
	}
	h := &rep.Hours[i]
	h.Messages++
	addSample(&h.Signal, &h.SignalSamples, msg.signal)
	addSample(&h.PPM, &h.PPMSamples, msg.ppm)
}

func (r *receivers) snapshot(source string) ([]byte, error) {
	// Never hold the ingest lock over network I/O.
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prune(time.Now().UTC().Truncate(time.Hour))
	report := r.bySource[source]
	if report == nil {
		report = &receiverReport{Hours: []receiverHour{}}
	}
	return json.Marshal(struct {
		MQTTJSON bool `json:"mqtt_json"`
		*receiverReport
	}{true, report})
}

func (p *Pipeline) serveReceiver(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	cl, err := p.socketClaims(r)
	if err != nil || cl == nil || !cl.may("publish") || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		http.Error(w, "station bearer token required", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	data, err := p.receivers.snapshot(stationSource(cl.Sub))
	if err != nil {
		http.Error(w, "receiver report unavailable", http.StatusInternalServerError)
		return
	}
	w.Write(data)
}
