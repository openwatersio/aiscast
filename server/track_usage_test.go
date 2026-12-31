package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestTrackUsageBoundaryAndOwner(t *testing.T) {
	now := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	q := trackRequest{mmsi: 123, from: now.Add(-96 * time.Hour), to: now}
	s := shape{points: []trackPoint{{ts: q.from}, {ts: q.from.Add(time.Hour)}, {ts: now.Add(-48 * time.Hour)}, {ts: now}}}
	u := measureTrack(q, s, now)
	if u.Searched != 2 || u.Points != 4 || u.OlderPoints != 2 || !slices.Equal(u.Populated, []int64{20454}) {
		t.Fatalf("usage: %+v", u)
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
func TestTrackUsageClockSlack(t *testing.T) {
	now := time.Now()
	q := trackRequest{from: now.Add(-trackWindow - time.Second), to: now}
	s := shape{points: []trackPoint{{ts: q.from}}}
	u := measureTrack(q, s, now)
	if u.Searched != 0 || u.OlderPoints != 0 || len(u.Populated) != 0 {
		t.Fatalf("48-hour map view: %+v", u)
	}
}

func TestTrackUsageRequestOwner(t *testing.T) {
	p, kid, key := accountPipeline(t)
	p.trackUsage = true
	dir := t.TempDir()
	p.access = newAccessArchive(dir, nil)
	const sub = "ed25519:me"
	feed := fleetFeed(2, sub)
	setFeed(t, p, feed, time.Now())
	stub := p.stubTracks()
	stub.read = func(context.Context) error {
		setFeed(t, p, strings.ReplaceAll(feed, ownerA, ownerB), time.Now())
		return nil
	}
	tok := signedToken(t, key, Claims{Kid: kid, Role: "personal", Sub: sub})
	url := recentTrack + "?key=" + tok
	if w := get(t, p, url); w.Code != 200 {
		t.Fatalf("track: %d %s", w.Code, w.Body)
	}
	if w := get(t, p, url+"&format=bad"); w.Code != 400 {
		t.Fatalf("bad format: %d", w.Code)
	}
	lines, _ := readAccess(t, p, dir)
	if len(lines) != 2 || lines[0].Track == nil || lines[0].TrackOwner != usageID("owner", ownerA) || lines[1].TrackOwner != usageID("owner", ownerB) {
		t.Fatalf("lost original owner: %+v", lines[0].Track)
	}
}

func TestTrackUsageGateAndRoles(t *testing.T) {
	t.Setenv("ACCESS_TRACK_USAGE", "")
	if trackUsageEnabled("dir") {
		t.Fatal("default on")
	}
	t.Setenv("ACCESS_TRACK_USAGE", "1")
	if trackUsageEnabled("") || !trackUsageEnabled("dir") {
		t.Fatal("incorrect access log gate")
	}
	p, _, _ := accountPipeline(t)
	p.auth.accountIssuer = "acct"
	setFeed(t, p, fleetFeed(1, "acct:a", "ed25519:me"), time.Now())
	for _, c := range []Claims{{Kid: "acct", Sub: "acct:a", Role: "partner"}, {Role: "personal", Sub: "ed25519:me"}} {
		if _, owner := p.effectiveWithOwner(&c, ""); owner != ownerA {
			t.Errorf("owner %q", owner)
		}
	}
	p.nodeSubs = map[string]bool{"ed25519:me": true}
	if _, owner := p.effectiveWithOwner(&Claims{Role: "personal", Sub: "ed25519:me"}, ""); owner != "" {
		t.Error("attributed promoted peer")
	}
	setFeed(t, p, fleetFeed(1, "acct:a"), time.Now().Add(-2*entitlementMaxStaleness))
	if _, owner := p.effectiveWithOwner(&Claims{Kid: "acct", Sub: "acct:a", Role: "partner"}, ""); owner != "" {
		t.Error("used stale feed")
	}
}

func TestTrackUsageAdjacentCopy(t *testing.T) {
	midnight := time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC)
	q := trackRequest{from: midnight, to: midnight.Add(time.Hour)}
	s := shape{points: []trackPoint{{ts: midnight.Add(-10 * time.Second)}, {ts: midnight.Add(time.Minute)}}}
	u := measureTrack(q, s, midnight.Add(72*time.Hour))
	if u.Searched != 1 || !slices.Equal(u.Populated, []int64{u.FirstDay - 1, u.FirstDay}) {
		t.Fatalf("copy dates: %+v", u)
	}
}

// The offline reader declares a schema. A missing field would otherwise be read as NULL.
func TestTrackUsageSQLContract(t *testing.T) {
	sql, err := os.ReadFile("../analysis/track-usage.sql")
	if err != nil {
		t.Fatal(err)
	}
	line := reflect.TypeOf(accessLine{})
	for _, field := range []string{"T", "Method", "Route", "Sub", "Status", "TrackOwner", "Track"} {
		f, ok := line.FieldByName(field)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if !ok || !strings.Contains(string(sql), "'"+name+"':") {
			t.Errorf("missing envelope column %q", field)
		}
	}
	typ := reflect.TypeOf(trackUsage{})
	for i := 0; i < typ.NumField(); i++ {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		if !regexp.MustCompile("\\b" + name + " (VARCHAR|BIGINT|INTEGER|BOOLEAN)").Match(sql) {
			t.Errorf("missing SQL column %q", name)
		}
	}
}
