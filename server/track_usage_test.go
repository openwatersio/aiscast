package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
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
	for _, typ := range []reflect.Type{reflect.TypeOf(trackUsage{}), reflect.TypeOf(usageMinutes{})} {
		for i := 0; i < typ.NumField(); i++ {
			name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
			if !regexp.MustCompile("\\b" + name + " (VARCHAR|BIGINT|INTEGER|BOOLEAN|STRUCT)").Match(sql) {
				t.Errorf("missing SQL column %q", name)
			}
		}
	}
	if f, _ := line.FieldByName("MCPTracks"); !strings.Contains(string(sql), "'mcp_tracks':") || f.Tag.Get("json") != "mcp_tracks,omitempty" {
		t.Error("missing envelope column mcp_tracks")
	}
}

func TestTrackUsageCountMinutes(t *testing.T) {
	cutoff := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration, still bool, lat float64) trackPoint {
		return trackPoint{ts: cutoff.Add(d), still: still, lat6: int32(lat * 600000), lon6: 6000000}
	}
	got := countMinutes([]trackPoint{
		at(-time.Hour, false, 59), at(-time.Hour+20*time.Second, false, 59.5), // one minute under way
		at(-50*time.Minute, true, 59), at(-40*time.Minute, true, 59), // one half hour in one place
		at(-35*time.Minute, true, 60), // and another place in it
		at(-29*time.Minute, true, 59), // the next half hour
		at(0, false, 59), at(time.Minute, false, 59),
	}, cutoff)
	if got != (trackMinutes{recent: 2, older: 4}) {
		t.Fatalf("%+v", got)
	}
	// A window the line cuts is counted once, on the side it starts on.
	cut := []trackPoint{at(20*time.Second, false, 59), at(50*time.Second, false, 59), // one minute, older
		at(5*time.Minute, true, -33.3), at(20*time.Minute, true, -33.3), // one half hour, older
		at(40*time.Minute, true, -33.3)} // the next, recent
	if got := countMinutes(cut, cutoff.Add(30*time.Second)); got != (trackMinutes{recent: 1, older: 2}) {
		t.Fatalf("across the line: %+v", got)
	}
}

// A caller that asks for few positions over a long range covers all of it and is returned little.
func TestTrackUsageMinutesAndMCP(t *testing.T) {
	p, kid, key := accountPipeline(t)
	setFeed(t, p, fleetFeed(2, "ed25519:me"), time.Now())
	ch := &memCH{}
	p.attachClickHouse(&chStore{w: ch, r: ch})
	v := newVessel()
	v.Lat, v.Lon = 59.9, 10.7
	p.vessels[257000001] = v
	now := time.Now()
	for _, age := range []time.Duration{90 * time.Hour, 80 * time.Hour, 70 * time.Hour, 3 * time.Hour, 2 * time.Hour} {
		ch.insert(context.Background(), "", []trackPoint{newTrackPoint(257000001, now.Add(-age).UTC(), v, "aishub")})
	}
	dir := t.TempDir()
	p.access = newAccessArchive(dir, nil)
	tok := signedToken(t, key, Claims{Kid: kid, Role: "personal", Sub: "ed25519:me"})
	from := now.Add(-96 * time.Hour).UTC().Format(time.RFC3339)
	to := now.UTC().Format(time.RFC3339)
	h := httpHandler(p)
	post := func(w http.ResponseWriter, body string) {
		r := httptest.NewRequest("POST", "/mcp?key="+tok, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		h.ServeHTTP(w, r)
	}
	call := func(mmsi int) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"get_vessel_track","arguments":{"mmsi":%d,"from":%q,"to":%q,"limit":1}}}`, mmsi%100, mmsi, from, to)
	}

	off := httptest.NewRecorder()
	post(off, call(257000001))
	p.trackUsage = true
	on := httptest.NewRecorder()
	post(on, call(257000001))
	if on.Code != 200 || on.Body.String() != off.Body.String() {
		t.Fatalf("answer changed: %d %s\n%s", on.Code, on.Body, off.Body)
	}
	get(t, p, "/v1/vessels/257000001/track?interval=1m&limit=1&from="+from+"&key="+tok)
	post(httptest.NewRecorder(), "["+call(257000001)+","+call(999999999)+"]")
	const coverage = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_coverage","arguments":{}}}`
	post(httptest.NewRecorder(), coverage)
	post(cutTrackWrite{httptest.NewRecorder()}, call(257000001))
	invalid := strings.Replace(call(257000002), `"limit":1`, `"limit":"bad"`, 1)
	mixed := httptest.NewRecorder()
	post(mixed, "["+invalid+","+call(999999999)+","+call(257000001)+"]")
	if mixed.Code != 200 || strings.Count(mixed.Body.String(), `"isError":true`) != 2 {
		t.Fatalf("mixed batch: %d %s", mixed.Code, mixed.Body)
	}

	post(httptest.NewRecorder(), invalid)
	post(httptest.NewRecorder(), "["+invalid+","+coverage+"]")
	lines, raw := readAccess(t, p, dir)
	if len(lines) != 9 || lines[0].MCPTracks != nil || lines[0].TrackOwner != "" || strings.Contains(raw, "59.9") {
		t.Fatalf("%d lines: %s", len(lines), raw)
	}
	owner := usageID("owner", ownerA)
	mcp, viaHTTP := lines[1], lines[2].Track
	if mcp.TrackOwner != owner || mcp.Track != nil || len(mcp.MCPTracks) != 1 || viaHTTP == nil || lines[2].TrackOwner != owner {
		t.Fatalf("%+v %+v", mcp, lines[2])
	}
	// One position back either way, of the five in the range: simplified keeps the oldest, a limit the newest.
	for u, want := range map[*trackUsage]usageMinutes{
		mcp.MCPTracks[0]: {ReturnedOlder: 1, CoveredRecent: 2, CoveredOlder: 3},
		viaHTTP:          {ReturnedRecent: 1, CoveredRecent: 2, CoveredOlder: 3},
	} {
		if u.Vessel != usageID("vessel", "257000001") || u.Points != 1 || u.Minutes == nil || *u.Minutes != want {
			t.Fatalf("%+v %+v", u, u.Minutes)
		}
	}
	batch := lines[3].MCPTracks
	failed := slices.Index(batch, nil)
	if len(batch) != 2 || failed < 0 || batch[1-failed] == nil || batch[1-failed].Incomplete || lines[3].TrackOwner != owner {
		t.Fatalf("batch: %+v", batch)
	}
	if other := lines[4]; other.TrackOwner != "" || other.MCPTracks != nil {
		t.Fatalf("another tool: %+v", other)
	}
	if cut := lines[5].MCPTracks; len(cut) != 1 || !cut[0].Incomplete {
		t.Fatalf("cut short: %+v", cut)
	}
	calls := lines[6].MCPTracks
	if len(calls) != 3 || lines[6].TrackOwner != owner {
		t.Fatalf("mixed batch: %+v", lines[6])
	}
	if delivered := slices.DeleteFunc(calls, func(u *trackUsage) bool { return u == nil }); len(delivered) != 1 || delivered[0].Vessel != mcp.MCPTracks[0].Vessel {
		t.Fatalf("delivered: %+v", delivered)
	}
	for _, rejected := range lines[7:] {
		if rejected.Status != 200 || rejected.TrackOwner != owner || len(rejected.MCPTracks) != 1 || rejected.MCPTracks[0] != nil {
			t.Fatalf("schema rejection: %+v", rejected)
		}
	}
}

// Off, nothing asks the read to count.
func TestTrackUsageOffReadsPlain(t *testing.T) {
	p, _ := trackPipeline(t)
	if ctx, c := p.coverTrack(context.Background(), time.Now().Add(-72*time.Hour), time.Now()); c != nil || ctx.Value(trackCoverKey{}) != nil {
		t.Fatal("counting with track usage off")
	}
}

// Covered is positions_1m's own count on every way a track is read, and counting changes no position.
func TestClickHouseCountsTrackMinutes(t *testing.T) {
	url := os.Getenv("CLICKHOUSE_TEST_URL")
	if url == "" {
		t.Skip("CLICKHOUSE_TEST_URL is not set")
	}
	ctx := context.Background()
	db := fmt.Sprintf("aiscast_test_%d", time.Now().UnixNano())
	conn, err := openClickHouse(ctx, strings.TrimRight(url, "/")+"/"+db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.conn.Exec(ctx, "DROP DATABASE "+db); conn.conn.Close() })
	now := time.Now().UTC()
	// A report every 20 s: half an hour under way, half an hour moored, then another hour under way, both four
	// days ago and three hours ago.
	var pts []trackPoint
	for _, start := range []time.Time{now.Add(-96 * time.Hour).Truncate(time.Hour), now.Add(-3 * time.Hour).Truncate(time.Hour)} {
		for i := range 360 {
			still := i >= 90 && i < 180
			lat := 59 + float64(i)/10000
			if still {
				lat = 59.5
			}
			ts := start.Add(time.Duration(i) * 20 * time.Second)
			pts = append(pts, trackPoint{mmsi: 257000001, ts: ts, txAt: ts, recv: ts, lat6: int32(lat * 600000), lon6: 6420000,
				sog10: 100, cog10: 3600, heading: 511, navStatus: 15, source: "aishub", station: "aishub", still: still})
		}
	}
	if err := conn.insert(ctx, "minutes", pts); err != nil {
		t.Fatal(err)
	}
	// South and west, still in two places, and reports either side of the 48-hour line in one minute and one half
	// hour, which count once.
	line := now.Add(-trackWindow)
	var south []trackPoint
	for i, r := range []struct {
		at    time.Time
		lat   float64
		still bool
	}{
		{line.Truncate(time.Minute).Add(time.Millisecond), -33.3, false},
		{line.Truncate(time.Minute).Add(time.Minute - time.Millisecond), -33.3, false},
		{line.Truncate(30 * time.Minute).Add(time.Millisecond), -33.4, true},
		{line.Truncate(30 * time.Minute).Add(30*time.Minute - time.Millisecond), -33.4, true},
		{line.Truncate(30 * time.Minute).Add(2 * time.Millisecond), -33.5, true},
		{line.Add(time.Hour), -33.3, false}, // a recent minute
	} {
		south = append(south, trackPoint{mmsi: 257000002, ts: r.at, txAt: r.at, txDisc: uint8(i), recv: r.at, lat6: int32(r.lat * 600000),
			lon6: int32(-70.6 * 600000), sog10: 100, cog10: 3600, heading: 511, navStatus: 15, source: "aishub", station: "aishub", still: r.still})
	}
	if err := conn.insert(ctx, "south", south); err != nil {
		t.Fatal(err)
	}
	for _, step := range []time.Duration{0, time.Second, time.Minute, time.Hour} {
		for _, from := range []time.Time{line.Add(-time.Hour), line.Add(-40 * 24 * time.Hour)} {
			cover := &trackCover{cutoff: line}
			got, err := conn.history(context.WithValue(ctx, trackCoverKey{}, cover), 257000002, from, now, step, 100, now)
			if err != nil {
				t.Fatal(err)
			}
			returned := countMinutes(got, line)
			if cover.covered != (trackMinutes{recent: 1, older: 3}) || returned.recent > cover.covered.recent || returned.older > cover.covered.older {
				t.Errorf("across the line, step %v from %v: covered %+v, returned %+v of %d", step, from, cover.covered, returned, len(got))
			}
		}
	}

	from := now.Add(-100 * time.Hour)
	for _, c := range []struct {
		name  string
		from  time.Time
		step  time.Duration
		limit int
	}{
		{"positions_1m, every minute", from, time.Minute, 5000},
		{"positions_1m, newest few", from, time.Minute, 3},
		{"positions_1m, every 12 hours", from, 12 * time.Hour, 5000},
		{"positions_1m, a step minutes do not divide", from, 90 * time.Second, 5000},
		{"view, every position", from, 0, 5000},
		{"view, newest few", from, 0, 3},
		{"view, recent, every hour", now.Add(-4 * time.Hour), time.Hour, 5000},
		{"view, recent, every 2 seconds", now.Add(-4 * time.Hour), 2 * time.Second, 50000},
		{"nothing heard", now.Add(-200 * time.Hour), time.Minute, 10},
	} {
		to := now
		if c.name == "nothing heard" {
			to = c.from.Add(time.Hour)
		}
		cutoff := usageCutoff(c.from, now)
		var recent, older uint64
		line := max(cutoff.UnixMilli(), 0)
		if err := conn.conn.QueryRow(ctx, "SELECT countIf(toInt64(toUnixTimestamp(slot)) * 1000 >= ?), countIf(toInt64(toUnixTimestamp(slot)) * 1000 < ?) FROM "+db+
			".positions_1m FINAL WHERE mmsi = 257000001 AND ts >= ? AND ts <= ?", line, line, c.from, to).Scan(&recent, &older); err != nil {
			t.Fatal(err)
		}
		plain, err := conn.history(ctx, 257000001, c.from, to, c.step, c.limit, now)
		if err != nil {
			t.Fatal(c.name, err)
		}
		cover := &trackCover{cutoff: cutoff}
		got, err := conn.history(context.WithValue(ctx, trackCoverKey{}, cover), 257000001, c.from, to, c.step, c.limit, now)
		if err != nil {
			t.Fatal(c.name, err)
		}
		// Each stretch is 30 minutes under way, one half hour moored, and 60 under way.
		if c.name == "positions_1m, newest few" && cover.covered != (trackMinutes{91, 91}) {
			t.Errorf("%s: covered %+v, want 91 and 91", c.name, cover.covered)
		}
		if !cover.counted || cover.covered != (trackMinutes{int(recent), int(older)}) {
			t.Errorf("%s: covered %+v, positions_1m holds %d recent and %d older", c.name, cover, recent, older)
		}
		returned := countMinutes(got, cutoff)
		if returned.recent > int(recent) || returned.older > int(older) || (len(got) > 0 && returned == (trackMinutes{})) {
			t.Errorf("%s: returned %+v of %d and %d", c.name, returned, recent, older)
		}
		// Uncut and at least a minute apart at most, the answer carries every one.
		if c.limit >= 5000 && c.step <= 2*time.Second && returned != (trackMinutes{int(recent), int(older)}) {
			t.Errorf("%s: returned %+v, want all %d and %d", c.name, returned, recent, older)
		}
		for i := range got {
			got[i].still = false
		}
		if !slices.Equal(got, plain) {
			t.Errorf("%s: counting changed the positions: %d, %d", c.name, len(got), len(plain))
		}
	}

	// A count ClickHouse refuses costs the count, never the answer: here over a view without moving.
	if err := conn.exec(ctx, strings.Replace(chPositionsView(false), ", f.9 AS moving", "", 1)); err != nil {
		t.Fatal(err)
	}
	cover := &trackCover{cutoff: usageCutoff(from, now)}
	got, err := conn.history(context.WithValue(ctx, trackCoverKey{}, cover), 257000001, from, now, 0, 5000, now)
	if err != nil || len(got) != len(pts) || cover.counted {
		t.Fatalf("refused count: %v, %d positions, %+v", err, len(got), cover)
	}
}
