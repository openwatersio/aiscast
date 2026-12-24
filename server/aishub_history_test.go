package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestAISHubHistoryFrom(t *testing.T) {
	t.Setenv("AISHUB_HISTORY_FROM", "")
	want := time.Date(2025, 8, 21, 0, 0, 0, 0, time.UTC)
	if got, err := aishubHistoryFrom(); err != nil || !got.Equal(want) {
		t.Fatalf("default from = %s, %v, want %s", got, err, want)
	}
	t.Setenv("AISHUB_HISTORY_FROM", "2026-01-02")
	if got, err := aishubHistoryFrom(); err != nil || got.Format("2006-01-02") != "2026-01-02" {
		t.Fatalf("configured from = %s, %v", got, err)
	}
	for _, bad := range []string{"2026-11-31", "yesterday", "2026-1-2", "2026-01-02T00:00:00Z"} {
		t.Setenv("AISHUB_HISTORY_FROM", bad)
		if got, err := aishubHistoryFrom(); err == nil {
			t.Errorf("%q accepted as %s", bad, got)
		}
	}
}

func TestAISHubHistoryNeedsAnExplicitOne(t *testing.T) {
	for value, want := range map[string]bool{"": false, "0": false, "false": false, "off": false, "1": true} {
		t.Setenv("AISHUB_HISTORY", value)
		if got := upstreamOn("AISHUB_HISTORY"); got != want {
			t.Errorf("AISHUB_HISTORY=%q enabled=%v, want %v", value, got, want)
		}
	}
}

// withAISHubCatalog points the listing at a fake server and a small pinned catalog for one test.
func withAISHubCatalog(t *testing.T, api, resolve, tsv string) {
	t.Helper()
	wasAPI, wasResolve, wasCatalog := aishubHistoryAPI, aishubHistoryResolve, aishubHistoryCatalog
	catalog, err := parseAISHubHistoryCatalog(tsv)
	if err != nil {
		t.Fatal(err)
	}
	aishubHistoryAPI, aishubHistoryResolve, aishubHistoryCatalog = api, resolve, catalog
	t.Cleanup(func() { aishubHistoryAPI, aishubHistoryResolve, aishubHistoryCatalog = wasAPI, wasResolve, wasCatalog })
}

const (
	sha1ID    = "1111111111111111111111111111111111111111111111111111111111111111"
	sha2ID    = "2222222222222222222222222222222222222222222222222222222222222222"
	shaBadID  = "ef49c103bdf91125dc2d3ac41ebcf1c575cfc19962fc34dafd4210acbf76eec8"
	otherID   = "3333333333333333333333333333333333333333333333333333333333333333"
	smallPins = "2025-08-21_ais.parquet\t16488512\t" + sha1ID + "\n" +
		"2025-08-22_ais.parquet\t64487424\t" + shaBadID + "\n" +
		"2025-08-25_ais.parquet\t1234\t" + sha2ID + "\n"
)

func lfsEntry(path string, size int64, oid string) string {
	return fmt.Sprintf(`{"type":"file","path":%q,"oid":"pointer","size":133,"lfs":{"oid":%q,"size":%d}}`, path, oid, size)
}

// aishubListing serves entries as one page and lists with the small catalog pinned.
func aishubListing(t *testing.T, tsv string, entries ...string) ([]historyFile, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "["+strings.Join(entries, ",")+"]")
	}))
	t.Cleanup(srv.Close)
	withAISHubCatalog(t, srv.URL, srv.URL+"/resolve", tsv)
	return aishubHistoryList(context.Background())
}

func TestAISHubHistoryListsEveryPageAndKeepsGaps(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("cursor") {
		case "":
			w.Header().Set("Link", "<"+srv.URL+"?cursor=next>; rel=\"next\"")
			fmt.Fprint(w, "["+lfsEntry("2025-08-21_ais.parquet", 16488512, sha1ID)+`,
				{"type":"file","path":"README.md","oid":"readme","size":10}]`)
		case "next":
			fmt.Fprint(w, "["+lfsEntry("2025-08-25_ais.parquet", 1234, sha2ID)+","+lfsEntry("2025-08-22_ais.parquet", 64487424, shaBadID)+"]")
		default:
			http.Error(w, "unexpected cursor", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	withAISHubCatalog(t, srv.URL, srv.URL+"/resolve", smallPins)

	files, err := aishubHistoryList(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 {
		t.Fatalf("files: %+v", files)
	}
	byName := map[string]historyFile{}
	for _, f := range files {
		byName[f.name] = f
	}
	if f := byName["2025-08-21_ais.parquet"]; f.etag != sha1ID || f.size != 16488512 || f.url != srv.URL+"/resolve/2025-08-21_ais.parquet" {
		t.Errorf("LFS metadata: %+v", f)
	}
	if _, ok := byName["2025-08-23_ais.parquet"]; ok {
		t.Error("a missing day was fabricated")
	}
	if f, ok := byName["2025-08-22_ais.parquet"]; !ok || !f.knownBad {
		t.Errorf("a listed corrupt file was hidden or not marked known bad: %+v", f)
	}
	if files[0].name != "2025-08-21_ais.parquet" || files[2].name != "2025-08-25_ais.parquet" {
		t.Errorf("files are not in day order: %+v", files)
	}
}

func TestAISHubHistoryListingFailureReturnsNoPartialCatalog(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "next" {
			http.Error(w, "broken page", http.StatusBadGateway)
			return
		}
		w.Header().Set("Link", "<"+srv.URL+"?cursor=next>; rel=\"next\"")
		fmt.Fprint(w, "["+lfsEntry("2025-08-21_ais.parquet", 16488512, sha1ID)+"]")
	}))
	defer srv.Close()
	withAISHubCatalog(t, srv.URL, srv.URL+"/resolve", smallPins)
	if files, err := aishubHistoryList(context.Background()); err == nil || len(files) != 0 {
		t.Fatalf("partial catalog returned: files=%+v err=%v", files, err)
	}
}

func TestAISHubHistoryRejectsDuplicateFiles(t *testing.T) {
	one := lfsEntry("2025-08-21_ais.parquet", 16488512, sha1ID)
	if files, err := aishubListing(t, smallPins, one, one); err == nil || files != nil {
		t.Fatalf("duplicate catalog returned: files=%+v err=%v", files, err)
	}
}

func TestAISHubHistoryRejectsADifferentCatalog(t *testing.T) {
	a := lfsEntry("2025-08-21_ais.parquet", 16488512, sha1ID)
	b := lfsEntry("2025-08-22_ais.parquet", 64487424, shaBadID)
	c := lfsEntry("2025-08-25_ais.parquet", 1234, sha2ID)
	for _, tc := range []struct {
		name    string
		entries []string
		want    string
	}{
		{"missing path", []string{a, b}, "missing 2025-08-25_ais.parquet"},
		{"extra path", []string{a, b, c, lfsEntry("2025-08-26_ais.parquet", 5, otherID)}, "unexpected 2025-08-26_ais.parquet"},
		{"second object for a date", []string{a, b, c, lfsEntry("copy/2025-08-21_ais.parquet", 16488512, sha1ID)}, "unexpected copy/2025-08-21_ais.parquet"},
		{"replaced path", []string{a, b, lfsEntry("2025-08-26_ais.parquet", 1234, sha2ID)}, "missing 2025-08-25_ais.parquet"},
		{"changed size", []string{a, b, lfsEntry("2025-08-25_ais.parquet", 1235, sha2ID)}, "2025-08-25_ais.parquet is 1235 bytes"},
		{"changed oid", []string{a, lfsEntry("2025-08-22_ais.parquet", 64487424, otherID), c}, "2025-08-22_ais.parquet is 64487424 bytes " + otherID},
		{"not an LFS object", []string{a, b, `{"type":"file","path":"2025-08-25_ais.parquet","oid":"pointer","size":1234}`}, "2025-08-25_ais.parquet is 1234 bytes pointer"},
		{"nothing listed", nil, "missing 2025-08-21_ais.parquet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files, err := aishubListing(t, smallPins, tc.entries...)
			if err == nil || files != nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("different catalog accepted or misreported: files=%+v err=%v, want %q", files, err, tc.want)
			}
		})
	}
}

func TestAISHubHistoryCatalogParsesOnlyWholeLines(t *testing.T) {
	for name, tsv := range map[string]string{
		"empty":         "",
		"short line":    "2025-08-21_ais.parquet\t1\n",
		"bad name":      "day.parquet\t1\t" + sha1ID + "\n",
		"bad size":      "2025-08-21_ais.parquet\tx\t" + sha1ID + "\n",
		"bad oid":       "2025-08-21_ais.parquet\t1\tABC\n",
		"repeated path": "2025-08-21_ais.parquet\t1\t" + sha1ID + "\n2025-08-21_ais.parquet\t1\t" + sha1ID + "\n",
	} {
		if _, err := parseAISHubHistoryCatalog(tsv); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The committed catalog is the pinned revision as listed on 2026-12-18: 290 daily files with published gaps.
func TestAISHubHistoryPinnedCatalog(t *testing.T) {
	var total int64
	var before, overlap int
	first, last := "9999", ""
	for name, pin := range aishubHistoryCatalog {
		total += pin.size
		day := name[:10]
		if day < "2026-08-20" {
			before++
		} else {
			overlap++
		}
		first, last = min(first, day), max(last, day)
	}
	if len(aishubHistoryCatalog) != 290 || total != 65054579550 || before != 220 || overlap != 70 || first != "2025-08-21" || last != "2026-10-28" {
		t.Errorf("catalog: %d files, %d bytes, %d before, %d overlap, %s through %s", len(aishubHistoryCatalog), total, before, overlap, first, last)
	}
	for name, oid := range aishubHistoryKnownBad {
		if pin, ok := aishubHistoryCatalog[name]; !ok || pin.oid != oid {
			t.Errorf("known-bad %s is not in the catalog at that hash: %+v", name, pin)
		}
	}
}

func TestAISHubHistoryUsesImmutableRevision(t *testing.T) {
	if !strings.Contains(aishubHistoryAPI, aishubHistoryRevision) || !strings.Contains(aishubHistoryResolve, aishubHistoryRevision) || strings.Contains(aishubHistoryResolve, "/main/") {
		t.Fatalf("mutable catalog or download URL: %q %q", aishubHistoryAPI, aishubHistoryResolve)
	}
}

func TestAISHubHistoryReadUsesParquetAndIgnoresProviderErrors(t *testing.T) {
	q := aishubHistoryRead(historyFile{url: "https://example.test/day.parquet"})
	for _, want := range []string{"'Parquet'", "Too frequent requests", "input_format_skip_unknown_fields = 1", "max_http_get_redirects = 5"} {
		if want == "Too frequent requests" {
			if strings.Contains(q, want) {
				t.Errorf("provider error column became data: %s", q)
			}
			continue
		}
		if !strings.Contains(q, want) {
			t.Errorf("read lacks %q: %s", want, q)
		}
	}
}

func aishubHistoryFixture(rows ...string) string {
	return "MMSI,TSTAMP,LATITUDE,LONGITUDE,COG,SOG,HEADING,NAVSTAT,IMO,NAME,CALLSIGN,TYPE,A,B,C,D,DRAUGHT,DEST,ETA\n" + strings.Join(rows, "\n") + "\n"
}

func TestAISHubHistoryReadsParquetFormat1Fixture(t *testing.T) {
	url := os.Getenv("CLICKHOUSE_TEST_URL")
	if url == "" {
		t.Skip("CLICKHOUSE_TEST_URL is not set")
	}
	b, err := os.ReadFile("testdata/aishub-history-format1.parquet")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db := fmt.Sprintf("aiscast_test_%d", time.Now().UnixNano())
	conn, err := openClickHouse(ctx, strings.TrimRight(url, "/")+"/"+db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.conn.Exec(ctx, "DROP DATABASE "+db); conn.conn.Close() })

	from := "format('Parquet', " + sqlString(aishubHistoryColumns) + ", base64Decode(" + sqlString(base64.StdEncoding.EncodeToString(b)) + "))"
	rows, err := conn.conn.Query(ctx, aishubHistorySelect(from))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type result struct {
		mmsi                              uint32
		ts                                time.Time
		lat6, lon6                        int32
		sog10, cog10, heading             uint16
		navstat                           uint8
		name, callsign                    string
		imo                               uint32
		shipType                          uint8
		length, beam, draught, bow, stern uint16
		port, starboard                   uint8
		destination, eta                  string
	}
	var got []result
	for rows.Next() {
		var r result
		if err := rows.Scan(&r.mmsi, &r.ts, &r.lat6, &r.lon6, &r.sog10, &r.cog10, &r.heading, &r.navstat,
			&r.name, &r.callsign, &r.imo, &r.shipType, &r.length, &r.beam, &r.draught, &r.destination,
			&r.bow, &r.stern, &r.port, &r.starboard, &r.eta); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("rows: %+v", got)
	}
	if r := got[0]; r.mmsi != 240932000 || r.ts.Format(time.RFC3339) != "2025-08-21T12:16:05Z" || r.lat6 != 23507988 || r.lon6 != 14207886 ||
		r.sog10 != 344 || r.cog10 != 3080 || r.heading != 310 || r.imo != 9141871 || r.length != 100 || r.beam != 17 ||
		r.draught != 25 || r.bow != 25 || r.stern != 75 || r.port != 2 || r.starboard != 15 || r.eta != "08-21 15:55" {
		t.Errorf("decoded format=1 row: %+v", r)
	}
	if r := got[1]; r.cog10 != 3600 || r.heading != 511 || r.imo != 0 || r.eta != "" {
		t.Errorf("format=1 sentinels: %+v", r)
	}
}

func TestAISHubHistoryLoadsDirtyRowsMatchesOverlapAndReruns(t *testing.T) {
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

	day := time.Date(2026, 8, 19, 0, 0, 0, 0, time.UTC)
	liveAt := day.Add(12*time.Hour + 58*time.Second)
	live := trackPoint{mmsi: 367567110, ts: liveAt, txAt: liveAt, txDisc: 91,
		lat6: int32(math.Round(42.36017 * 600000)), lon6: int32(math.Round(-71.02771 * 600000)),
		sog10: 9, cog10: 3450, heading: 90, navStatus: 0, source: "aishub", station: "aishub", recv: liveAt.Add(time.Minute)}
	liveBadClock := trackPoint{mmsi: 367567116, ts: day.Add(17 * time.Hour), txAt: day.Add(17 * time.Hour), txDisc: 92,
		lat6: int32(math.Round(42.3 * 600000)), lon6: int32(math.Round(-70.7 * 600000)), sog10: 10, cog10: 900,
		heading: 90, navStatus: 0, source: "kystverket", station: "kystverket", recv: day.Add(41 * time.Hour), clockBad: true}
	if err := conn.insert(ctx, "live", []trackPoint{live, liveBadClock}); err != nil {
		t.Fatal(err)
	}

	fixture := aishubHistoryFixture(
		"367567110,2026-08-19 12:00:00.000,42.35990,-71.02800,360,102.3,511,15,8678968,  CETACEA  ,WDG7421,70,100,20,8,7,7.4, BOSTON ,08-20 14:30",
		"367567110,2026-08-19 12:00:30.000,42.36017,-71.02771,345,0.9,90,0,8678968,CETACEA,WDG7421,70,100,20,8,7,7.4,BOSTON,08-20 14:30",
		"367567110,2026-08-19 12:00:30.000,42.36017,-71.02771,345,0.9,90,0,8678968,CETACEA,WDG7421,70,100,20,8,7,7.4,BOSTON,08-20 14:30",
		"367567111,2026-08-19 13:00:00.000,91,181,90,5,100,0,9123456,NO POSITION,NOPOS,60,20,5,3,2,3.1,NOWHERE,08-20 10:00",
		"555555555,2026-08-19 13:01:00.000,42,-70,90,5,100,0,9123456,DEFAULT,DEFAULT,60,20,5,3,2,3.1,NOWHERE,08-20 10:00",
		"367567112,2026-08-20 00:00:01.000,42,-70,90,5,100,0,9123456,NEXT DAY,NEXT,60,20,5,3,2,3.1,NOWHERE,08-20 10:00",
		"367567113,2026-08-19 14:00:00.000,42.1,-70.5,361,-1,4095,99,12.5,ABCDEFGHIJKLMNOPQRSTUV,CALLSIGN9,256,512,1.5,64,-1,99,ABCDEFGHIJKLMNOPQRSTUV,not-an-eta",
		"367567114,2026-08-19 15:00:00.000,\\N,\\N,\\N,\\N,\\N,\\N,\\N,\\N,\\N,\\N,\\N,\\N,\\N,\\N,\\N,\\N,\\N",
		"367567115,2026-08-19 16:00:00.000,42.2,-70.6,359.96,102.26,359,14,5,BOUNDARY,BOUNDARY,100,1,1,1,1,1,BOUNDARY,02-31 12:00",
		"367567116,2026-08-19 17:00:20.000,42.3,-70.7,90,1,90,0,9123456,CLOCK TEST,CLOCK,70,10,10,2,2,1,CLOCK,08-20 12:00",
	)
	s := aishubHistory(day)
	s.read = func(f historyFile) string {
		if strings.Contains(f.name, "corrupt") {
			return "SELECT broken input"
		}
		return aishubHistorySelect("format('CSVWithNames', " + sqlString(aishubHistoryColumns) + ", " + sqlString(fixture) + ")")
	}
	etag := "one"
	s.list = func(context.Context) ([]historyFile, error) {
		return []historyFile{
			{name: "2026-08-19_ais.parquet", day: day, size: int64(len(fixture)), etag: etag},
			{name: "2026-08-19_corrupt.parquet", day: day, size: 4, etag: "bad", knownBad: true},
		}, nil
	}
	stats := newHistoryStats([]historySource{s})
	if err := conn.loadHistory(ctx, s, stats); err != nil {
		t.Fatal(err)
	}
	if stats.loaded[s.name].Load() != 1 || stats.failed[s.name].Load() != 1 {
		t.Fatalf("partial load: loaded=%d failed=%d", stats.loaded[s.name].Load(), stats.failed[s.name].Load())
	}

	type gotRow struct {
		mmsi         uint32
		heading      uint16
		navstat      uint8
		accepted     bool
		off          int32
		sog10, cog10 uint16
	}
	rows, err := conn.conn.Query(ctx, "SELECT mmsi, heading, navstat, accepted, tx_off, sog10, cog10 FROM "+db+".receptions WHERE source = 'aishub:history' ORDER BY mmsi, ts")
	if err != nil {
		t.Fatal(err)
	}
	var got []gotRow
	for rows.Next() {
		var r gotRow
		if err := rows.Scan(&r.mmsi, &r.heading, &r.navstat, &r.accepted, &r.off, &r.sog10, &r.cog10); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	rows.Close()
	if len(got) != 5 {
		t.Fatalf("rows: %+v", got)
	}
	if got[0].sog10 != 1023 || got[0].cog10 != 3600 || got[0].heading != 511 || got[0].navstat != 15 {
		t.Errorf("AIS sentinels: %+v", got[0])
	}
	if got[1].accepted || got[1].off != 28000 {
		t.Errorf("overlap was not matched to live AISHub: %+v", got[1])
	}
	if got[2].heading != 511 || got[2].navstat != 15 {
		t.Errorf("out-of-range heading/status: %+v", got[2])
	}
	if got[3].sog10 != 1023 || got[3].cog10 != 3600 {
		t.Errorf("values that round to sentinels: %+v", got[3])
	}
	if !got[4].accepted {
		t.Errorf("bad-clock live row absorbed historical position: %+v", got[4])
	}

	var complete bool
	var read, unplaced, repeated, kept, matched uint64
	if err := conn.conn.QueryRow(ctx, "SELECT complete, read, unplaced, repeated, kept, matched FROM "+db+".history_loads FINAL WHERE source = 'aishub:history' AND file = '2026-08-19_ais.parquet'").
		Scan(&complete, &read, &unplaced, &repeated, &kept, &matched); err != nil {
		t.Fatal(err)
	}
	if !complete || read != 10 || unplaced != 4 || repeated != 1 || kept != 5 || matched != 1 {
		t.Errorf("history_loads: complete=%v read=%d unplaced=%d repeated=%d kept=%d matched=%d", complete, read, unplaced, repeated, kept, matched)
	}

	var name, callsign, destination, eta string
	var imo uint32
	var shipType uint8
	var bow, stern uint16
	var port, starboard uint8
	var draught uint16
	q := "SELECT name, callsign, imo, ship_type, to_bow, to_stern, to_port, to_starboard, draught10, destination, eta FROM " + db +
		".statics FINAL WHERE source = 'aishub:history' AND mmsi = 367567110 ORDER BY first_ts LIMIT 1"
	if err := conn.conn.QueryRow(ctx, q).Scan(&name, &callsign, &imo, &shipType, &bow, &stern, &port, &starboard, &draught, &destination, &eta); err != nil {
		t.Fatal(err)
	}
	if name != "CETACEA" || callsign != "WDG7421" || imo != 8678968 || shipType != 70 || bow != 100 || stern != 20 || port != 8 || starboard != 7 || draught != 74 || destination != "BOSTON" || eta != "08-20 14:30" {
		t.Errorf("static state: %q %q %d %d %d/%d/%d/%d %d %q %q", name, callsign, imo, shipType, bow, stern, port, starboard, draught, destination, eta)
	}
	if err := conn.conn.QueryRow(ctx, "SELECT name, callsign, imo, ship_type, draught10, destination, eta FROM "+db+".statics FINAL WHERE source = 'aishub:history' AND mmsi = 367567113").
		Scan(&name, &callsign, &imo, &shipType, &draught, &destination, &eta); err != nil {
		t.Fatal(err)
	}
	if name != "ABCDEFGHIJKLMNOPQRST" || callsign != "CALLSIG" || imo != 0 || shipType != 0 || draught != 0 || destination != "ABCDEFGHIJKLMNOPQRST" || eta != "" {
		t.Errorf("malformed statics were not bounded: %q %q %d %d %d %q %q", name, callsign, imo, shipType, draught, destination, eta)
	}
	if err := conn.conn.QueryRow(ctx, "SELECT imo, ship_type, eta FROM "+db+".statics FINAL WHERE source = 'aishub:history' AND mmsi = 367567115").
		Scan(&imo, &shipType, &eta); err != nil {
		t.Fatal(err)
	}
	if imo != 0 || shipType != 0 || eta != "" {
		t.Errorf("invalid IMO/type/ETA survived: %d %d %q", imo, shipType, eta)
	}
	var corruptComplete bool
	var corruptRead uint64
	if err := conn.conn.QueryRow(ctx, "SELECT complete, read FROM "+db+".history_loads FINAL WHERE source = 'aishub:history' AND file = '2026-08-19_corrupt.parquet'").
		Scan(&corruptComplete, &corruptRead); err != nil {
		t.Fatal(err)
	}
	if corruptComplete || corruptRead != 0 {
		t.Errorf("corrupt attempt: complete=%v read=%d", corruptComplete, corruptRead)
	}

	if err := conn.loadHistory(ctx, s, stats); err != nil || stats.loaded[s.name].Load() != 1 || stats.failed[s.name].Load() != 1 {
		t.Errorf("unchanged files retried: loads=%d failures=%d err=%v", stats.loaded[s.name].Load(), stats.failed[s.name].Load(), err)
	}
	etag = "two"
	if err := conn.loadHistory(ctx, s, stats); err != nil {
		t.Fatal(err)
	}
	var count uint64
	if err := conn.conn.QueryRow(ctx, "SELECT count() FROM "+db+".receptions WHERE source = 'aishub:history'").Scan(&count); err != nil || count != 5 {
		t.Errorf("changed file did not replace its day: count=%d err=%v", count, err)
	}

	fixture = aishubHistoryFixture()
	etag = "empty"
	failures := stats.failed[s.name].Load()
	if err := conn.loadHistory(ctx, s, stats); err != nil {
		t.Fatal(err)
	}
	if stats.failed[s.name].Load() != failures+1 {
		t.Errorf("empty replacement was not reported failed")
	}
	if err := conn.conn.QueryRow(ctx, "SELECT count() FROM "+db+".receptions WHERE source = 'aishub:history'").Scan(&count); err != nil || count != 5 {
		t.Errorf("empty replacement erased the loaded day: count=%d err=%v", count, err)
	}

	// A file whose rows are all valid vessels without a usable position (not available, (0, 0), or not
	// finite) has no receptions to give: it is rejected before it deletes the loaded day or its statics.
	fixture = aishubHistoryFixture(
		"367567110,2026-08-19 12:00:00.000,91,181,90,5,100,0,8678968,CETACEA,WDG7421,70,100,20,8,7,7.4,BOSTON,08-20 14:30",
		"367567111,2026-08-19 13:00:00.000,0,0,90,5,100,0,9123456,NULL ISLAND,NOPOS,60,20,5,3,2,3.1,NOWHERE,08-20 10:00",
	)
	etag = "unplaced"
	failures = stats.failed[s.name].Load()
	if err := conn.loadHistory(ctx, s, stats); err != nil {
		t.Fatal(err)
	}
	if stats.failed[s.name].Load() != failures+1 {
		t.Errorf("all-unplaced replacement was not reported failed")
	}
	if err := conn.conn.QueryRow(ctx, "SELECT count() FROM "+db+".receptions WHERE source = 'aishub:history'").Scan(&count); err != nil || count != 5 {
		t.Errorf("all-unplaced replacement erased the loaded day: count=%d err=%v", count, err)
	}
	if err := conn.conn.QueryRow(ctx, "SELECT count() FROM "+db+".statics FINAL WHERE source = 'aishub:history' AND mmsi = 367567110 AND name = 'CETACEA'").Scan(&count); err != nil || count != 1 {
		t.Errorf("all-unplaced replacement erased the loaded day's statics: count=%d err=%v", count, err)
	}
	var unplacedComplete bool
	var unplacedRead, unplacedCount uint64
	if err := conn.conn.QueryRow(ctx, "SELECT complete, read, unplaced FROM "+db+".history_loads FINAL WHERE source = 'aishub:history' AND file = '2026-08-19_ais.parquet'").
		Scan(&unplacedComplete, &unplacedRead, &unplacedCount); err != nil {
		t.Fatal(err)
	}
	if unplacedComplete || unplacedRead != 2 || unplacedCount != 2 {
		t.Errorf("all-unplaced attempt: complete=%v read=%d unplaced=%d", unplacedComplete, unplacedRead, unplacedCount)
	}
}

// A bad-clock live copy at the same millisecond keeps its byte: the positions view groups a transmission by time
// and byte before it drops the bad ones, so a historical row that reused the byte would vanish with it.
func TestAISHubHistoryLeavesTheByteOfABadClockCopy(t *testing.T) {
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

	day := time.Date(2026, 8, 19, 0, 0, 0, 0, time.UTC)
	at := day.Add(12 * time.Hour)
	lat6, lon6 := int32(math.Round(42*600000)), int32(math.Round(-70*600000))
	taken := discOf(eventID(fmt.Sprint("aishub:history", 367567110, at.UnixMilli(), lat6, lon6)))
	live := trackPoint{mmsi: 367567110, ts: at, txAt: at, txDisc: taken, lat6: lat6 + 100000, lon6: lon6, sog10: 10, cog10: 900, heading: 90,
		source: "kystverket", station: "kystverket", recv: at.Add(41 * time.Hour), clockBad: true, implausible: true}
	if err := conn.insert(ctx, "live", []trackPoint{live}); err != nil {
		t.Fatal(err)
	}
	var liveAccepted bool
	if err := conn.conn.QueryRow(ctx, "SELECT accepted FROM "+db+".receptions WHERE source = 'kystverket'").Scan(&liveAccepted); err != nil || !liveAccepted {
		t.Fatalf("the bad-clock copy must be an accepted row for this test to mean anything: accepted=%v err=%v", liveAccepted, err)
	}

	fixture := aishubHistoryFixture("367567110,2026-08-19 12:00:00.000,42,-70,90,5,100,0,9123456,BOAT,CALL,60,20,5,3,2,3.1,NOWHERE,08-20 10:00")
	s := aishubHistory(day)
	s.read = func(historyFile) string {
		return aishubHistorySelect("format('CSVWithNames', " + sqlString(aishubHistoryColumns) + ", " + sqlString(fixture) + ")")
	}
	s.list = func(context.Context) ([]historyFile, error) {
		return []historyFile{{name: "2026-08-19_ais.parquet", day: day, size: 1, etag: "one"}}, nil
	}
	if err := conn.loadHistory(ctx, s, newHistoryStats([]historySource{s})); err != nil {
		t.Fatal(err)
	}
	var disc uint8
	var accepted bool
	if err := conn.conn.QueryRow(ctx, "SELECT tx_disc, accepted FROM "+db+".receptions WHERE source = 'aishub:history'").Scan(&disc, &accepted); err != nil {
		t.Fatal(err)
	}
	if disc == taken || !accepted {
		t.Errorf("historical row took the bad-clock copy's byte %d or was not accepted: tx_disc=%d accepted=%v", taken, disc, accepted)
	}
}
