package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func TestTrackUsageBoundaryAndOwner(t *testing.T) {
	now := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	a := &account{id: "owner"}
	c := &entitlementCache{}
	c.snapshot.Store(&entitlementSnapshot{owners: map[string]*account{"a": a, "b": a}, validUntil: now.Add(time.Second)})
	p := &Pipeline{auth: &verifier{entitlements: c}}
	q := trackRequest{mmsi: 123, from: now.Add(-96 * time.Hour), to: now}
	s := shape{points: []trackPoint{{ts: q.from}, {ts: q.from.Add(time.Hour)}, {ts: now.Add(-48 * time.Hour)}, {ts: now}}}
	measure := func(key string, at time.Time) *trackUsage {
		return p.measureTrack(&Claims{Role: "personal", Sub: key}, q, s, at)
	}
	u := measure("a", now)
	if u.Searched != 2 || u.Points != 4 || u.OlderPoints != 2 || !slices.Equal(u.Populated, []int64{20454}) {
		t.Fatalf("usage: %+v", u)
	}
	if u.Owner == "" || u.Owner == a.id || u.Owner != measure("b", now).Owner || u.Owner == u.Vessel || measure("c", now).Owner != "" || measure("a", now.Add(time.Minute)).Owner != "" {
		t.Fatal("incorrect owner attribution")
	}
}

type cutTrackWrite struct{ *httptest.ResponseRecorder }

func (w cutTrackWrite) Write(b []byte) (int, error) { return 1, io.ErrShortWrite }

func TestTrackUsageArchive(t *testing.T) {
	p, ch := trackPipeline(t)
	dir := t.TempDir()
	p.access = newAccessArchive(dir, nil)
	day := time.Now().UTC().Truncate(24 * time.Hour).Add(-6 * 24 * time.Hour)
	v := newVessel()
	v.Lat, v.Lon = 59.9, 10.7
	for _, delta := range []time.Duration{time.Hour, 2 * time.Hour, 49 * time.Hour} {
		ch.insert(context.Background(), "", []trackPoint{newTrackPoint(257000001, day.Add(delta), v, "aishub")})
	}
	base := "/v1/vessels/257000001/track?from=" + day.Format(time.RFC3339) + "&to=" + day.Add(72*time.Hour).Format(time.RFC3339) + "&interval=1m"
	before := get(t, p, base)
	p.trackUsage = true
	after := get(t, p, base)
	if after.Code != 200 || after.Body.String() != before.Body.String() {
		t.Fatalf("response changed: %d %s", after.Code, after.Body)
	}
	var geo trackFeature
	if err := json.Unmarshal(after.Body.Bytes(), &geo); err != nil {
		t.Fatal(err)
	}
	var gpx struct {
		Times []string `xml:"trk>trkseg>trkpt>time"`
	}
	if err := xml.Unmarshal(get(t, p, base+"&format=gpx").Body.Bytes(), &gpx); err != nil {
		t.Fatal(err)
	}
	get(t, p, base+"&limit=1")
	get(t, p, base+"&format=invalid")
	httpHandler(p).ServeHTTP(cutTrackWrite{httptest.NewRecorder()}, httptest.NewRequest("GET", base, nil))
	lines, _ := readAccess(t, p, dir)
	if len(lines) != 6 || lines[0].Track != nil || lines[4].Track != nil || lines[5].Track == nil || !lines[5].Track.Incomplete {
		t.Fatalf("unexpected coverage: %+v", lines)
	}
	for i, times := range [][]string{geo.Properties.Times, gpx.Times} {
		u := lines[i+1].Track
		var days []int64
		for _, stamp := range times {
			at, err := time.Parse(time.RFC3339Nano, stamp)
			if err != nil {
				t.Fatal(err)
			}
			days = append(days, at.Unix()/86400)
		}
		if u == nil || u.Incomplete || u.Searched != 4 || u.StepMS != 60000 || u.OlderPoints != 3 || len(times) != 3 || !slices.Equal(u.Populated, slices.Compact(days)) {
			t.Fatalf("format %d: %+v times %v", i, u, times)
		}
	}
	if u := lines[3].Track; u == nil || !u.More || u.Points != 1 || len(u.Populated) != 1 {
		t.Fatalf("page: %+v", u)
	}
}
