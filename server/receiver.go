package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Keep optional metadata opaque until a sentence actually decodes. A different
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
	if hour.Before(r.nextSweep) {
		return
	}
	r.nextSweep = hour.Add(time.Hour)
	cutoff := hour.Add(-23 * time.Hour)
	for id, report := range r.bySource {
		for len(report.Hours) > 0 && report.Hours[0].From.Before(cutoff) {
			report.Hours = report.Hours[1:]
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
	if len(raw) == 0 || raw[0] < '0' || raw[0] > '9' || json.Unmarshal(raw, &n) != nil || n > 65535 {
		return nil
	}
	return &n
}

func addSample(mean **float64, count *int, raw json.RawMessage) {
	var value float32 // the decoder reports single-precision values
	if len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &value) != nil {
		return
	}
	if *mean == nil {
		*mean = new(float64)
	}
	(*count)++
	**mean += (float64(value) - **mean) / float64(*count)
}

func (r *receivers) record(source, channel string, now time.Time, msg *catcherMessage) {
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
	rep.Hardware = hardwareFamily(msg.Hardware)
	rep.Driver = receiverCode(msg.Driver)
	rep.Version = receiverCode(msg.Version)
	// The pipeline admits arrivals in order. At most two rows belong to this hour.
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
	addSample(&h.Signal, &h.SignalSamples, msg.Signal)
	addSample(&h.PPM, &h.PPMSamples, msg.PPM)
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
	return json.Marshal(report)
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
