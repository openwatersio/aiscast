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
	if got := aishubHistoryFrom(); !got.Equal(want) {
		t.Fatalf("default from = %s, want %s", got, want)
	}
	t.Setenv("AISHUB_HISTORY_FROM", "2026-01-02")
	if got := aishubHistoryFrom(); got.Format("2006-01-02") != "2026-01-02" {
		t.Fatalf("configured from = %s", got)
	}
}

func TestAISHubHistoryListsEveryPageAndKeepsGaps(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("cursor") {
		case "":
			w.Header().Set("Link", "<"+srv.URL+"?cursor=next>; rel=\"next\"")
			fmt.Fprint(w, `[
				{"type":"file","path":"2025-08-21_ais.parquet","oid":"pointer-1","size":133,"lfs":{"oid":"sha-1","size":16488512}},
				{"type":"file","path":"README.md","oid":"readme","size":10}
			]`)
		case "next":
			fmt.Fprint(w, `[
				{"type":"file","path":"2025-08-25_ais.parquet","oid":"pointer-2","size":133,"lfs":{"oid":"sha-2","size":1234}},
				{"type":"file","path":"2025-08-22_ais.parquet","oid":"pointer-bad","size":64487424,"lfs":{"oid":"sha-bad","size":64487424}}
			]`)
		default:
			http.Error(w, "unexpected cursor", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	wasAPI, wasResolve, wasExpected := aishubHistoryAPI, aishubHistoryResolve, aishubHistoryExpected
	aishubHistoryAPI, aishubHistoryResolve = srv.URL, srv.URL+"/resolve"
	aishubHistoryExpected = struct {
		files, before, overlap int
		first, last            string
	}{3, 3, 0, "2025-08-21", "2025-08-25"}
	defer func() {
		aishubHistoryAPI, aishubHistoryResolve, aishubHistoryExpected = wasAPI, wasResolve, wasExpected
	}()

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
	if f := byName["2025-08-21_ais.parquet"]; f.etag != "sha-1" || f.size != 16488512 || f.url != srv.URL+"/resolve/2025-08-21_ais.parquet" {
		t.Errorf("LFS metadata: %+v", f)
	}
	if _, ok := byName["2025-08-23_ais.parquet"]; ok {
		t.Error("a missing day was fabricated")
	}
	if _, ok := byName["2025-08-22_ais.parquet"]; !ok {
		t.Error("a listed corrupt file was hidden instead of being left to fail visibly")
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
		fmt.Fprint(w, `[{"type":"file","path":"2025-08-21_ais.parquet","oid":"one","size":1}]`)
	}))
	defer srv.Close()
	was := aishubHistoryAPI
	aishubHistoryAPI = srv.URL
	defer func() { aishubHistoryAPI = was }()
	if files, err := aishubHistoryList(context.Background()); err == nil || len(files) != 0 {
		t.Fatalf("partial catalog returned: files=%+v err=%v", files, err)
	}
}

func TestAISHubHistoryRejectsDuplicateFiles(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[
			{"type":"file","path":"2025-08-21_ais.parquet","oid":"one","size":1},
			{"type":"file","path":"2025-08-21_ais.parquet","oid":"one","size":1}
		]`)
	}))
	defer srv.Close()
	was := aishubHistoryAPI
	aishubHistoryAPI = srv.URL
	defer func() { aishubHistoryAPI = was }()
	if files, err := aishubHistoryList(context.Background()); err == nil || files != nil {
		t.Fatalf("duplicate catalog returned: files=%+v err=%v", files, err)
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
}
