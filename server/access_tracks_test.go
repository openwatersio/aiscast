package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const deliveryVessel = 257000001

// deliveryPipeline logs track answers from ClickHouse in memory, holding a position of deliveryVessel at each time.
func deliveryPipeline(t *testing.T, at ...time.Time) (p *Pipeline, dir string) {
	t.Helper()
	p, dir = testPipeline(t), t.TempDir()
	p.access, p.accessTracks = newAccessArchive(dir, nil), true
	ch := &memCH{}
	p.attachClickHouse(&chStore{w: ch, r: ch})
	v := newVessel()
	p.vessels[deliveryVessel] = v // known, so an empty track is an answer and not a 404
	for i, ts := range at {
		v.Lat, v.Lon = 59.9+float64(i%2)*0.001, 10.7+float64(i)*0.0001 // a zigzag, which simplifying keeps
		ch.insert(context.Background(), "", []trackPoint{newTrackPoint(deliveryVessel, ts.UTC(), v, "kystverket")})
	}
	return p, dir
}

func deliveryGet(p *Pipeline, q url.Values) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	httpHandler(p).ServeHTTP(w, httptest.NewRequest("GET", fmt.Sprintf("/v1/vessels/%d/track?%s", deliveryVessel, q.Encode()), nil))
	return w
}

func deliveryPost(p *Pipeline, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	httpHandler(p).ServeHTTP(w, r)
	return w
}

func trackCall(id int, args map[string]any) string {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": "get_vessel_track", "arguments": args}})
	return string(b)
}

// answerTimes reads the times of the positions in a body, as a client would.
func answerTimes(t *testing.T, contentType string, body []byte) (out []time.Time) {
	t.Helper()
	var times []string
	switch {
	case contentType == "application/geo+json":
		var f struct {
			Properties struct{ Times []string }
		}
		if err := json.Unmarshal(body, &f); err != nil {
			t.Fatalf("%v: %s", err, body)
		}
		times = f.Properties.Times
	case contentType == "application/gpx+xml":
		var g struct {
			Segments []struct {
				Points []struct {
					Time string `xml:"time"`
				} `xml:"trkpt"`
			} `xml:"trk>trkseg"`
		}
		if err := xml.Unmarshal(body, &g); err != nil {
			t.Fatalf("%v: %s", err, body)
		}
		for _, s := range g.Segments {
			for _, pt := range s.Points {
				times = append(times, pt.Time)
			}
		}
	default:
		var m struct {
			Result struct {
				StructuredContent struct{ Positions []struct{ Seen string } }
			}
		}
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatalf("%v: %s", err, body)
		}
		for _, pt := range m.Result.StructuredContent.Positions {
			times = append(times, pt.Seen)
		}
	}
	for _, s := range times {
		at, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, at)
	}
	return out
}

// loggedDates spells out a line's dates one by one.
func loggedDates(t *testing.T, runs []string) (out []string) {
	t.Helper()
	for _, r := range runs {
		first, last, ok := strings.Cut(r, "/")
		if !ok {
			last = first
		}
		a, err := time.Parse(time.DateOnly, first)
		b, err2 := time.Parse(time.DateOnly, last)
		if err != nil || err2 != nil || b.Before(a) {
			t.Fatalf("dates %q", runs)
		}
		for ; !a.After(b); a = a.AddDate(0, 0, 1) {
			out = append(out, a.Format(time.DateOnly))
		}
	}
	return out
}

// checkDelivery holds a logged track to what a client reads in the answer.
func checkDelivery(t *testing.T, name string, got accessTrack, times []time.Time, cutoff time.Time) {
	t.Helper()
	all, older := map[string]bool{}, map[string]bool{}
	minutes, olderMinutes := map[string]bool{}, map[string]bool{}
	for _, at := range times {
		d := at.UTC().Format(time.DateOnly)
		m := at.UTC().Format("2006-01-02T15:04")
		all[d], minutes[m] = true, true
		if at.Before(cutoff) {
			older[d], olderMinutes[m] = true, true
		}
	}
	dates := loggedDates(t, got.Dates)
	if got.Points != len(times) || got.Days != len(all) || got.OlderDays != len(older) ||
		got.Minutes != len(minutes) || got.OlderMinutes != len(olderMinutes) ||
		!slices.Equal(dates, slices.Sorted(maps.Keys(all))) || !slices.Equal(dates[:got.OlderDays], slices.Sorted(maps.Keys(older))) {
		t.Errorf("%s: logged %+v; the answer holds %d positions on %v, %v of them older, in %d minutes, %d older",
			name, got, len(times), slices.Sorted(maps.Keys(all)), slices.Sorted(maps.Keys(older)), len(minutes), len(olderMinutes))
	}
}

func rfc(at time.Time) string { return at.UTC().Format(time.RFC3339) }

// Every way a track leaves the server logs the positions and dates a client finds in the answer.
func TestAccessLogTracksMatchTheAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(20*24*time.Hour + 9*time.Hour + 30*time.Minute) // mid-morning, so the cutoff splits a date
		now := time.Now()
		cutoff := now.Add(-48 * time.Hour)
		midnight := now.Truncate(24 * time.Hour)
		at := []time.Time{
			midnight.AddDate(0, 0, -9).Add(5 * time.Hour), // and nothing on the eighth and seventh days back
			midnight.AddDate(0, 0, -6).Add(-2 * time.Minute),
			midnight.AddDate(0, 0, -6), // midnight belongs to the date it starts
			midnight.AddDate(0, 0, -5).Add(3 * time.Hour),
			cutoff.Add(-3 * time.Hour), cutoff.Add(-2 * time.Minute), cutoff, cutoff.Add(2 * time.Minute), // one date, both sides
			now.Add(-26 * time.Hour), now.Add(-3 * time.Hour), now.Add(-time.Minute),
		}
		p, dir := deliveryPipeline(t, at...)
		all := url.Values{"from": {rfc(now.AddDate(0, 0, -12))}}
		with := func(kv ...string) url.Values {
			q := maps.Clone(all)
			for i := 0; i < len(kv); i += 2 {
				q[kv[i]] = []string{kv[i+1]}
			}
			return q
		}
		type want struct {
			points, days, older int
			asked, simplified   bool
			interval            float64
		}
		cases := []struct {
			name string
			q    url.Values     // over HTTP
			mcp  map[string]any // or as a tool call
			want want
		}{
			{"simplified", all, nil, want{11, 7, 5, true, true, 60}},
			{"whole minutes", with("interval", "60"), nil, want{11, 7, 5, true, false, 60}},
			{"raw", with("interval", "0", "from", rfc(now.Add(-47*time.Hour))), nil, want{3, 2, 0, false, false, 0}},
			{"half a second", with("interval", "500ms", "from", rfc(now.Add(-47*time.Hour))), nil, want{3, 2, 0, false, false, 0.5}},
			{"finer than a read's milliseconds", with("interval", "500us", "from", rfc(now.Add(-47*time.Hour))), nil, want{3, 2, 0, false, false, 0}},
			{"sampled", with("interval", "120h"), nil, want{3, 3, 3, true, false, 432000}},
			{"limited to the newest", with("interval", "60", "limit", "5"), nil, want{5, 3, 0, true, false, 60}},
			{"limited across the cutoff", with("interval", "60", "limit", "6"), nil, want{6, 3, 1, true, false, 60}},
			{"limited by shape", with("limit", "4"), nil, want{4, 4, 2, true, true, 60}},
			{"one page back", with("to", rfc(now.AddDate(0, 0, -5))), nil, want{4, 4, 4, true, true, 60}},
			{"empty", with("to", rfc(now.AddDate(0, 0, -11))), nil, want{0, 0, 0, true, true, 60}},
			{"exactly 48 hours", with("from", rfc(cutoff)), nil, want{5, 3, 0, false, true, 4}},
			{"mcp simplified", nil, map[string]any{"from": rfc(now.AddDate(0, 0, -12))}, want{11, 7, 5, true, true, 60}},
			{"mcp every two days", nil, map[string]any{"from": rfc(now.AddDate(0, 0, -12)), "interval_minutes": 2880}, want{5, 5, 4, true, false, 172800}},
			{"mcp limited", nil, map[string]any{"from": rfc(now.AddDate(0, 0, -12)), "interval_minutes": 1, "limit": 3}, want{3, 2, 0, true, false, 60}},
			{"mcp empty", nil, map[string]any{"from": rfc(now.AddDate(0, 0, -12)), "to": rfc(now.AddDate(0, 0, -11))}, want{0, 0, 0, true, true, 60}},
		}
		type sent struct {
			name  string
			want  want
			times []time.Time
		}
		var answers []sent
		for _, c := range cases {
			if c.mcp != nil {
				c.mcp["mmsi"] = deliveryVessel
				w := deliveryPost(p, trackCall(1, c.mcp))
				if w.Code != 200 || strings.Contains(w.Body.String(), `"isError":true`) {
					t.Fatalf("%s: %d %s", c.name, w.Code, w.Body)
				}
				answers = append(answers, sent{c.name, c.want, answerTimes(t, w.Header().Get("Content-Type"), w.Body.Bytes())})
				continue
			}
			for _, format := range []string{"", "geojson", "gpx"} {
				if format != "" {
					c.q = maps.Clone(c.q)
					c.q.Set("format", format)
				}
				w := deliveryGet(p, c.q)
				if w.Code != 200 {
					t.Fatalf("%s: %d %s", c.name, w.Code, w.Body)
				}
				answers = append(answers, sent{c.name + " " + format, c.want, answerTimes(t, w.Header().Get("Content-Type"), w.Body.Bytes())})
			}
		}
		lines, _ := readAccess(t, p, dir)
		if len(lines) != len(answers) {
			t.Fatalf("%d lines for %d answers", len(lines), len(answers))
		}
		for i, a := range answers {
			if len(lines[i].Tracks) != 1 || lines[i].Incomplete {
				t.Errorf("%s: one whole answer logged: %+v", a.name, lines[i])
				continue
			}
			got := lines[i].Tracks[0]
			checkDelivery(t, a.name, got, a.times, cutoff)
			if g := (want{got.Points, got.Days, got.OlderDays, got.AskedOlder, got.Simplified, got.IntervalS}); g != a.want {
				t.Errorf("%s: logged %+v, want %+v", a.name, g, a.want)
			}
			if got.Vessel != lines[0].Tracks[0].Vessel || !clientHash.MatchString(got.Vessel) {
				t.Errorf("%s: the vessel's hash is the same on every line: %q", a.name, got.Vessel)
			}
		}
	})
}

func TestAccessTrackCount(t *testing.T) {
	cutoff := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC) // midnight, so a position on it starts a date and is recent
	east := time.FixedZone("", 9*3600)
	for _, c := range []struct {
		name        string
		at          []time.Time
		days, older int
		dates       []string
	}{
		{"none", nil, 0, 0, []string{}},
		{"on the cutoff", []time.Time{cutoff}, 1, 0, []string{"2026-12-29"}},
		{"a nanosecond before", []time.Time{cutoff.Add(-1)}, 1, 1, []string{"2026-12-28"}},
		{"either side", []time.Time{cutoff.Add(-1), cutoff}, 2, 1, []string{"2026-12-28/2026-12-29"}},
		{"gaps stay gaps", []time.Time{cutoff.AddDate(0, 0, -9), cutoff.AddDate(0, 0, -9), cutoff.AddDate(0, 0, -7), cutoff.AddDate(0, 0, -6), cutoff.AddDate(0, 0, 1)},
			4, 3, []string{"2026-12-20", "2026-12-22/2026-12-23", "2026-12-30"}},
		{"across a year", []time.Time{cutoff.AddDate(0, 0, 2), cutoff.AddDate(0, 0, 3)}, 2, 0, []string{"2026-12-31/2027-01-01"}},
		{"another zone's clock", []time.Time{time.Date(2026, 12, 28, 8, 0, 0, 0, east)}, 1, 1, []string{"2026-12-27"}},
	} {
		var points []trackPoint
		for _, at := range c.at {
			points = append(points, trackPoint{ts: at})
		}
		var got accessTrack
		got.count(points, cutoff)
		if got.Points != len(points) || got.Days != c.days || got.OlderDays != c.older || !reflect.DeepEqual(got.Dates, c.dates) {
			t.Errorf("%s: %+v", c.name, got)
		}
	}

	// Several positions in a minute are one, and the minute the cutoff splits is older.
	mid := cutoff.Add(30 * time.Second)
	var points []trackPoint
	for _, s := range []int{-31, -30, -20, -10, 5, 20, 35, 40, 600} { // from 00:00:30: 23:59, then 00:00 five times, 00:01 twice, and 00:10
		points = append(points, trackPoint{ts: mid.Add(time.Duration(s) * time.Second)})
	}
	var got accessTrack
	if got.count(points, mid); got.Minutes != 4 || got.OlderMinutes != 2 {
		t.Errorf("minutes: %+v", got)
	}
}

// What carries no track says nothing of one: refusals, unknown vessels, a HEAD, and MCP calls that fail or are not
// for a track.
func TestAccessLogTracksOnlyAnswers(t *testing.T) {
	p, dir := deliveryPipeline(t, time.Now().Add(-time.Hour))
	h := httpHandler(p)
	for target, code := range map[string]int{
		"/v1/vessels/999999999/track":                404,
		"/v1/vessels/257000001/track?format=kml":     400,
		"/v1/vessels/257000001/track?from=yesterday": 400,
		"/v1/vessels/257000001":                      200,
	} {
		if w := get(t, p, target); w.Code != code {
			t.Errorf("%s: %d, want %d", target, w.Code, code)
		}
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("HEAD", "/v1/vessels/257000001/track", nil))
	deliveryPost(p, trackCall(1, map[string]any{"mmsi": 999999999}))
	deliveryPost(p, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_vessels","arguments":{"mmsi":[257000001]}}}`)
	p.attachClickHouse(&chStore{w: &fakeCH{}, r: &stubHistory{read: func(context.Context) error { return errors.New("down") }}})
	if w := get(t, p, "/v1/vessels/257000001/track"); w.Code != 500 {
		t.Errorf("a failed read: %d", w.Code)
	}
	lines, raw := readAccess(t, p, dir)
	if len(lines) != 8 || strings.Contains(raw, "tracks") || strings.Contains(raw, "incomplete") {
		t.Errorf("%d lines:\n%s", len(lines), raw)
	}
}

// A batch is one request with an answer for each call, and names its vessels by hash alone.
func TestAccessLogTracksMCPBatch(t *testing.T) {
	now := time.Now()
	p, dir := deliveryPipeline(t, now.Add(-time.Hour))
	p.vessels[257000002] = newVessel()
	w := deliveryPost(p, "["+trackCall(1, map[string]any{"mmsi": deliveryVessel})+","+trackCall(2, map[string]any{"mmsi": 257000002})+","+
		trackCall(3, map[string]any{"mmsi": 999999999})+"]")
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	deliveryGet(p, nil)
	lines, _ := readAccess(t, p, dir)
	batch, rest := lines[0], lines[1]
	if len(batch.Tracks) != 2 || batch.Tracks[0].Vessel == batch.Tracks[1].Vessel || batch.Tracks[0].Points+batch.Tracks[1].Points != 1 {
		t.Fatalf("two answers of three calls: %+v", batch)
	}
	if v := rest.Tracks[0].Vessel; !slices.ContainsFunc(batch.Tracks, func(a accessTrack) bool { return a.Vessel == v && a.Points == 1 }) {
		t.Errorf("the vessel has another hash over HTTP: %s in %+v", v, batch.Tracks)
	}
	if b, _ := json.Marshal(batch); strings.Contains(string(b), "257000001") {
		t.Errorf("the vessel is named: %s", b)
	}
}

// brokenWriter takes n bytes and then fails, as a socket does once its caller has gone.
type brokenWriter struct {
	*httptest.ResponseRecorder
	n int
}

func (w *brokenWriter) Write(b []byte) (int, error) {
	if len(b) > w.n {
		n, _ := w.ResponseRecorder.Write(b[:w.n])
		w.n = 0
		return n, errors.New("broken pipe")
	}
	w.n -= len(b)
	return w.ResponseRecorder.Write(b)
}

func TestAccessLogTracksIncomplete(t *testing.T) {
	p, dir := deliveryPipeline(t, time.Now().Add(-time.Hour))
	h := httpHandler(p)
	for _, format := range []string{"geojson", "gpx"} {
		h.ServeHTTP(&brokenWriter{httptest.NewRecorder(), 40}, httptest.NewRequest("GET", "/v1/vessels/257000001/track?format="+format, nil))
	}
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(trackCall(1, map[string]any{"mmsi": deliveryVessel})))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	h.ServeHTTP(&brokenWriter{httptest.NewRecorder(), 40}, r)
	// Gone once the track was read, so what was written went nowhere.
	ctx, leave := context.WithCancel(context.Background())
	p.attachClickHouse(&chStore{w: &fakeCH{}, r: &stubHistory{read: func(context.Context) error { leave(); return nil }}})
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "GET", "/v1/vessels/257000001/track", nil))
	lines, _ := readAccess(t, p, dir)
	if len(lines) != 4 {
		t.Fatalf("%d lines", len(lines))
	}
	for i, l := range lines {
		if !l.Incomplete || len(l.Tracks) != 1 || l.Tracks[0].Points != 1 {
			t.Errorf("line %d: %+v", i, l)
		}
	}
}

// Off, the line is the one the server wrote before it could count tracks, byte for byte.
func TestAccessLogTracksOff(t *testing.T) {
	t.Setenv("ACCESS_TRACKS", "") // whatever the shell that runs the tests exports
	if testPipeline(t).accessTracks {
		t.Fatal("on without ACCESS_TRACKS")
	}
	t.Setenv("ACCESS_TRACKS", "1")
	if !testPipeline(t).accessTracks {
		t.Fatal("ACCESS_TRACKS=1 is off")
	}
	defer func(old []byte) { stationSalt = old }(stationSalt)
	stationSalt = []byte("aiscast-test")
	synctest.Test(t, func(t *testing.T) {
		p, dir := deliveryPipeline(t, time.Now().Add(-time.Hour), time.Now().Add(-72*time.Hour))
		p.accessTracks = false
		answers := func() string {
			q := url.Values{"from": {"1999-12-01T00:00:00Z"}}
			geojson := deliveryGet(p, q).Body.String()
			q.Set("format", "gpx")
			return geojson + deliveryGet(p, q).Body.String() +
				deliveryPost(p, trackCall(1, map[string]any{"mmsi": deliveryVessel, "from": "1999-12-01T00:00:00Z"})).Body.String()
		}
		off := answers()
		p.access.shutdown()
		if got := accessBytes(t, dir); got != trackLinesOff {
			t.Errorf("the lines changed:\n%s\nwant:\n%s", got, trackLinesOff)
		}
		p.access, p.accessTracks = newAccessArchive(t.TempDir(), nil), true
		if on := answers(); on != off {
			t.Errorf("the answers changed:\n%s\nwant:\n%s", on, off)
		}
		p.access.shutdown()
	})
}

// trackLinesOff is what the server before access_tracks.go wrote for TestAccessLogTracksOff's requests.
const trackLinesOff = `{"t":"2000-01-01T00:00:00Z","method":"GET","route":"/v1/vessels/{mmsi}/track","path":"/v1/vessels/257000001/track","query":"from=1999-12-01T00%3A00%3A00Z","status":200,"ms":0,"bytes":636,"net":"192.0.2.0/24","client":"a3952e0e3c37e5ed"}
{"t":"2000-01-01T00:00:00Z","method":"GET","route":"/v1/vessels/{mmsi}/track","path":"/v1/vessels/257000001/track","query":"format=gpx\u0026from=1999-12-01T00%3A00%3A00Z","status":200,"ms":0,"bytes":624,"net":"192.0.2.0/24","client":"a3952e0e3c37e5ed"}
{"t":"2000-01-01T00:00:00Z","method":"POST","route":"/mcp","path":"/mcp","status":200,"ms":0,"bytes":1116,"net":"192.0.2.0/24","client":"a3952e0e3c37e5ed"}
`

func accessBytes(t *testing.T, dir string) string {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "access", "v1", "*", "*", "*", "*.gz"))
	var out strings.Builder
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			t.Fatal(err)
		}
		defer fh.Close()
		zr, err := gzip.NewReader(fh)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(&out, zr); err != nil {
			t.Fatal(err)
		}
	}
	return out.String()
}

func BenchmarkTrackHandler(b *testing.B) {
	now := time.Now().Truncate(time.Second)
	points := make([]trackPoint, 5000) // the most one answer holds, over a month
	for i := range points {
		v := newVessel()
		v.Lat, v.Lon = 59.9+float64(i%2)*0.001, 10.7
		points[i] = newTrackPoint(deliveryVessel, now.Add(time.Duration(i-len(points))*9*time.Minute), v, "kystverket")
	}
	for _, on := range []bool{false, true} {
		b.Run(fmt.Sprintf("tracks=%v", on), func(b *testing.B) {
			p := testPipeline(nil)
			p.access, p.accessTracks = newAccessArchive(b.TempDir(), nil), on
			ch := &memCH{points: points}
			p.attachClickHouse(&chStore{w: ch, r: ch})
			h := p.countRequests(http.HandlerFunc(p.serveTrack)) // past the rate limits
			r := httptest.NewRequest("GET", "/v1/vessels/257000001/track?interval=60&limit=5000&from="+rfc(now.AddDate(0, -2, 0)), nil)
			r.SetPathValue("mmsi", "257000001")
			b.ReportAllocs()
			for b.Loop() {
				w := httptest.NewRecorder()
				if h.ServeHTTP(w, r); w.Code != 200 {
					b.Fatal(w.Code, w.Body)
				}
			}
			p.access.shutdown()
		})
	}
}

func BenchmarkAccessTrackCount(b *testing.B) {
	points := make([]trackPoint, 5000)
	for i := range points {
		points[i].ts = time.Unix(int64(i)*600, 0)
	}
	b.ReportAllocs()
	for b.Loop() {
		new(accessTrack).count(points, points[2500].ts)
	}
}
