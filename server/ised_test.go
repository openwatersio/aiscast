package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeISED answers the replacement HTML search: one boat with a record, one with none, one the service
// errors on.
func fakeISED(t *testing.T) (string, *atomic.Int64) {
	t.Helper()
	requests := &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/mmsi-ismm/forms/public/ship/view/search-results" || r.URL.Query().Get("lang") != "en" {
			t.Errorf("request %s, want the English replacement search", r.URL.String())
		}
		if r.Header.Get("Accept") != "text/html" || r.Header.Get("User-Agent") == "" {
			t.Errorf("headers: Accept=%q User-Agent=%q", r.Header.Get("Accept"), r.Header.Get("User-Agent"))
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Query().Get("mmsi") {
		case "316061185":
			fmt.Fprint(w, `<html><body><section id="searchResultsPanel"><p id="searchResultsCount">1 record found</p><table id="searchResults"><thead><tr><th>MMSI</th><th>Vessel name</th><th>Vessel identification number</th><th>Call sign</th></tr></thead><tbody><tr><td><a href="/mmsi-ismm/forms/public/ship/view?mmsi=316061185&amp;lang=en"> 316061185 </a></td><td> RUBY&#39;S STAR </td><td></td><td> CFN5678 </td></tr></tbody></table></section><section id="emptySearchResultsPanel" hidden></section></body></html>`)
		case "316999991", "316999992", "316999993", "316999994":
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			fmt.Fprint(w, `<html><body><section id="searchResultsPanel"><p id="searchResultsCount">No records found</p><table id="searchResults"><thead><tr><th>MMSI</th><th>Vessel name</th><th>Vessel identification number</th><th>Call sign</th></tr></thead><tbody></tbody></table></section><section id="emptySearchResultsPanel" hidden></section></body></html>`)
		}
	}))
	t.Cleanup(srv.Close)
	return strings.Replace(isedEndpoint, "https://ised-isde.canada.ca", srv.URL, 1), requests
}

func TestISEDRoundsAndServe(t *testing.T) {
	p := storePipeline(t)
	url, requests := fakeISED(t)
	isedPause = 0
	now := time.Now().UTC()

	// Two Canadian vessels and one American, which the rounds must never ask about.
	p.ingestPacket("kystverket", "kystverket", now, now, posReport(316061185, 49.3, -123.1))
	p.ingestPacket("kystverket", "kystverket", now, now, staticCallSign(316061185, "RUBYS STAR", ""))
	p.ingestPacket("kystverket", "kystverket", now, now, staticCallSign(316000002, "NO RECORD BOAT", ""))
	p.ingestPacket("kystverket", "kystverket", now, now, staticCallSign(366000777, "AMERICAN BOAT", ""))
	// A shorter Canadian identity can enter through live position processing, but the registry form
	// accepts nine-digit ship MMSIs and the numeric record no longer has its leading zeroes.
	p.ingestPacket("kystverket", "kystverket", now, now, posReport(3160001, 49.3, -123.1))
	mustFlush(t, p)
	// A Canadian base station is not a vessel and must never cost a registry ask.
	if _, err := p.store.db.Exec(`UPDATE vessels SET kind = 'base' WHERE mmsi = 316000002`); err != nil {
		t.Fatal(err)
	}
	p.ingestPacket("kystverket", "kystverket", now, now, staticCallSign(316000003, "NO RECORD BOAT", ""))
	mustFlush(t, p)
	// Historical import writes the same vessel-record shape directly; keep its shorter group identity
	// out of the registry queue too.
	if _, err := p.store.db.Exec(`INSERT INTO vessels (mmsi, name, kind, flag, seen, first_seen) VALUES (31600001, 'GROUP', 'vessel', 'CA', ?, ?); INSERT INTO ised (mmsi, name, callsign, checked_at) VALUES (31600001, 'STALE GROUP', 'CGROUP', 1)`, now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var shortIdentities int
	if err := p.store.db.QueryRow(`SELECT count(*) FROM vessels WHERE mmsi IN (3160001, 31600001)`).Scan(&shortIdentities); err != nil || shortIdentities != 2 {
		t.Fatalf("short Canadian identity fixtures: %d, %v", shortIdentities, err)
	}

	if n := p.backfillISED(now, url, time.Minute); n != 2 {
		t.Fatalf("checked %d vessels, want 2", n)
	}
	if got := requests.Load(); got != 2 {
		t.Errorf("asked %d times, want 2: the US vessel must stay out", got)
	}
	// Both answers are stored, so the next round asks nothing.
	if n := p.backfillISED(now, url, time.Minute); n != 0 || requests.Load() != 2 {
		t.Errorf("re-asked within the season: n=%d requests=%d", n, requests.Load())
	}
	// After the recheck window both are due again, and the fleet gauge stays a count, not a tally.
	if n := p.backfillISED(now.Add(isedRecheck+time.Hour), url, time.Minute); n != 2 {
		t.Errorf("recheck round checked %d, want 2", n)
	}
	if g := p.ised.ships.Load(); g != 1 {
		t.Errorf("ships gauge %d after a recheck, want 1", g)
	}

	type props struct {
		Properties struct {
			Particulars *particulars         `json:"particulars"`
			Provenance  map[string]string    `json:"provenance"`
			Sources     map[string]sourceRef `json:"sources"`
		} `json:"properties"`
	}
	var f props
	json.Unmarshal(get(t, p, "/v1/vessels/316061185").Body.Bytes(), &f)
	m := f.Properties.Particulars
	if m == nil || m.RegisteredName != "RUBY'S STAR" || m.CallSign != "CFN5678" || m.Registry != "Canada" {
		t.Errorf("particulars: %+v", m)
	}
	if f.Properties.Provenance["registered_name"] != "ised" || f.Properties.Provenance["callsign"] != "ised" ||
		// The literal, not the constant it is served from: a per-vessel query must fail here, since the
		// page reads only the language parameter.
		f.Properties.Sources["ised"].URL != "https://ised-isde.canada.ca/mmsi-ismm/forms/public/ship/view/search-criteria?lang=en" {
		t.Errorf("provenance %v sources %+v", f.Properties.Provenance, f.Properties.Sources)
	}
	// A no-record answer serves nothing, and stays answered.
	f = props{}
	json.Unmarshal(get(t, p, "/v1/vessels/316000003").Body.Bytes(), &f)
	if f.Properties.Sources["ised"].Credit != "" {
		t.Errorf("a no-record vessel got the registry: %+v", f.Properties.Sources)
	}
	if err := p.loadISEDStats(); err != nil || p.ised.ships.Load() != 1 {
		t.Errorf("stats from boot: %d, %v", p.ised.ships.Load(), err)
	}
	if got := p.isedOf(31600001); len(got) != 0 {
		t.Errorf("served legacy non-ship registration: %+v", got)
	}
}

func TestISEDReadsColumnsByHeader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<section id="searchResultsPanel"><p id="searchResultsCount">1 record found</p><table id="searchResults"><thead><tr><th>Call sign</th><th>Status</th><th>MMSI</th><th>Vessel name</th></tr></thead><tbody><tr><td></td><td>Active</td><td> 316061185 </td><td> RUBY&#39;S   STAR </td></tr></tbody></table></section><section id="emptySearchResultsPanel" hidden></section>`)
	}))
	t.Cleanup(srv.Close)
	ship, err := fetchISED(t.Context(), srv.URL, 316061185)
	if err != nil || ship.Name != "RUBY'S STAR" || ship.CallSign != "" {
		t.Fatalf("ship %+v, err %v", ship, err)
	}
}

func TestISEDRejectsRedirect(t *testing.T) {
	miss := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<section id="searchResultsPanel"><p id="searchResultsCount">No records found</p><table id="searchResults"><thead><tr><th>MMSI</th><th>Vessel name</th><th>Call sign</th></tr></thead><tbody></tbody></table></section><section id="emptySearchResultsPanel" hidden></section>`)
	}))
	t.Cleanup(miss.Close)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, miss.URL, http.StatusFound)
	}))
	t.Cleanup(redirect.Close)
	if _, err := fetchISED(t.Context(), redirect.URL, 316061185); err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("redirect accepted as a registry answer: %v", err)
	}
}

// These independently authored fixtures reproduce the result structure verified against live hit and
// miss responses on 2026-12-15, without copying the government page around it.
func TestISEDReadsObservedResponses(t *testing.T) {
	for _, tc := range []struct {
		name, file, vessel string
		mmsi               uint32
	}{
		{"hit", "testdata/ised_hit.html", "RUBY'S STAR", 316061185},
		{"miss", "testdata/ised_miss.html", "", 316000002},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := os.ReadFile(tc.file)
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write(body)
			}))
			defer srv.Close()
			ship, err := fetchISED(t.Context(), srv.URL, tc.mmsi)
			if err != nil || ship.Name != tc.vessel {
				t.Fatalf("ship %+v, err %v", ship, err)
			}
		})
	}
}

func TestISEDDecodesResponseCharset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=iso-8859-1")
		fmt.Fprint(w, `<section id="searchResultsPanel"><p id="searchResultsCount">1 record found</p><table id="searchResults"><thead><tr>`+
			`<th>MMSI</th><th>Vessel name</th><th>Call sign</th></tr></thead><tbody><tr>`+
			"<td>316061185</td><td>\xc9TOILE</td><td>CFN5678</td></tr></tbody></table></section>"+
			`<section id="emptySearchResultsPanel" hidden></section>`)
	}))
	t.Cleanup(srv.Close)
	ship, err := fetchISED(t.Context(), srv.URL, 316061185)
	if err != nil || ship.Name != "ÉTOILE" {
		t.Fatalf("ship %+v, err %v", ship, err)
	}

	utf8Body := strings.Repeat("<!-- navigation -->", 100) +
		`<section id="searchResultsPanel"><p id="searchResultsCount">1 record found</p>` +
		`<table id="searchResults"><thead><tr><th>MMSI</th><th>Vessel name</th><th>Call sign</th>` +
		`</tr></thead><tbody><tr><td>316061185</td><td>ÉTOILE</td><td></td></tr></tbody></table>` +
		`</section><section id="emptySearchResultsPanel" hidden></section>`
	srvUTF8 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, utf8Body)
	}))
	t.Cleanup(srvUTF8.Close)
	ship, err = fetchISED(t.Context(), srvUTF8.URL, 316061185)
	if err != nil || ship.Name != "ÉTOILE" {
		t.Fatalf("undeclared UTF-8 ship %+v, err %v", ship, err)
	}

	srvBadUTF8 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<section id="searchResultsPanel"><p id="searchResultsCount">1 record found</p>`+
			`<table id="searchResults"><thead><tr><th>MMSI</th><th>Vessel name</th><th>Call sign</th>`+
			"</tr></thead><tbody><tr><td>316061185</td><td>\xc9TOILE</td><td></td></tr></tbody></table>"+
			`</section><section id="emptySearchResultsPanel" hidden></section>`)
	}))
	t.Cleanup(srvBadUTF8.Close)
	if _, err := fetchISED(t.Context(), srvBadUTF8.URL, 316061185); err == nil || !strings.Contains(err.Error(), "invalid bytes") {
		t.Fatalf("malformed declared UTF-8 error %v", err)
	}
}

func TestISEDRejectsAmbiguousHTML(t *testing.T) {
	const header = `<thead><tr><th>MMSI</th><th>Vessel name</th><th>Call sign</th></tr></thead>`
	const open = `<section id="searchResultsPanel">`
	const close = `</section>`
	const complete = `<section id="emptySearchResultsPanel" hidden></section>`
	empty := open + `<p id="searchResultsCount">No records found</p><table id="searchResults">` +
		header + `<tbody></tbody></table>` + close + complete
	hit := open + `<p id="searchResultsCount">1 record found</p><table id="searchResults">` +
		header + `<tbody><tr><td>316061185</td><td>RUBY'S STAR</td><td></td></tr></tbody></table>` + close
	for name, body := range map[string]string{
		"maintenance page": `<html><body>maintenance</body></html>`,
		"partial page":     open + `<p id="searchResultsCount">1 record found</p><table id="searchResults">` + header + `<tbody><tr><td>316061185</td><td>RUBY'S STAR</td><td>CFN`,
		"wrong MMSI":       open + `<p id="searchResultsCount">1 record found</p><table id="searchResults">` + header + `<tbody><tr><td>316000001</td><td>OTHER</td><td>CFN0001</td></tr></tbody></table>` + close + complete,
		"duplicate MMSI":   open + `<p id="searchResultsCount">2 records found</p><table id="searchResults">` + header + `<tbody><tr><td>316061185</td><td>RUBY'S STAR</td><td></td></tr><tr><td>316061185</td><td>OTHER</td><td>CFA1234</td></tr></tbody></table>` + close + complete,
		"empty name":       open + `<p id="searchResultsCount">1 record found</p><table id="searchResults">` + header + `<tbody><tr><td>316061185</td><td></td><td>CFN5678</td></tr></tbody></table>` + close + complete,
		"false empty":      open + `<p id="searchResultsCount">1 record found</p><table id="searchResults">` + header + `<tbody></tbody></table>` + close + complete,
		"duplicate result": empty + hit + complete,
		"early completion": complete + hit,
		"row in header":    strings.Replace(empty, `<tbody></tbody>`, `<tr><td>316061185</td><td>RUBY'S STAR</td><td>CFN5678</td></tr><tbody></tbody>`, 1),
		"row in footer":    strings.Replace(empty, `</table>`, `<tfoot><tr><td>316061185</td><td>RUBY'S STAR</td><td>CFN5678</td></tr></tfoot></table>`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprint(w, body)
			}))
			defer srv.Close()
			if _, err := fetchISED(t.Context(), srv.URL, 316061185); err == nil {
				t.Fatal("ambiguous response accepted as a registry answer")
			}
		})
	}
}

func TestISEDContradictionIsServiceFailure(t *testing.T) {
	body := `<section id="searchResultsPanel"><p id="searchResultsCount">No records found</p>` +
		`<table id="searchResults"><thead><tr><th>MMSI</th><th>Vessel name</th><th>Call sign</th></tr></thead>` +
		`<tbody><tr><td>316061185</td><td></td><td></td></tr></tbody></table></section>` +
		`<section id="emptySearchResultsPanel" hidden></section>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	_, err := fetchISED(t.Context(), srv.URL, 316061185)
	if err == nil {
		t.Fatal("contradictory response accepted")
	}
	if _, recordSpecific := err.(*isedRecordError); recordSpecific {
		t.Fatalf("contradictory response classified as one bad record: %v", err)
	}
}

func TestISEDResponseSizeLimit(t *testing.T) {
	const prefix = `<section id="searchResultsPanel"><p id="searchResultsCount">1 record found</p>` +
		`<table id="searchResults"><thead><tr><th>MMSI</th><th>Vessel name</th><th>Call sign</th>` +
		`</tr></thead><tbody><tr><td>316061185</td><td>RUBY'S STAR</td><td></td></tr></tbody></table>` +
		`</section><section id="emptySearchResultsPanel" hidden></section>`
	padded := func(size int) string {
		return prefix + `<!--` + strings.Repeat("x", size-len(prefix)-len(`<!---->`)) + `-->`
	}
	for _, tc := range []struct {
		name      string
		size      int
		wantError bool
	}{
		{"at limit", 1 << 20, false},
		{"over limit", (1 << 20) + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprint(w, padded(tc.size))
			}))
			defer srv.Close()
			_, err := fetchISED(t.Context(), srv.URL, 316061185)
			if tc.wantError && (err == nil || !strings.Contains(err.Error(), "response exceeds")) {
				t.Fatalf("oversized response error %v", err)
			}
			if !tc.wantError && err != nil {
				t.Fatalf("response at limit: %v", err)
			}
		})
	}
}

func TestISEDRecordErrorsDoNotStarveRound(t *testing.T) {
	p := storePipeline(t)
	requests := &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/html")
		mmsi := r.URL.Query().Get("mmsi")
		name := ""
		if mmsi == "316061185" {
			name = "RUBY'S STAR"
		}
		fmt.Fprintf(w, `<section id="searchResultsPanel"><p id="searchResultsCount">1 record found</p><table id="searchResults"><thead><tr><th>MMSI</th><th>Vessel name</th><th>Call sign</th></tr></thead><tbody><tr><td>%s</td><td>%s</td><td></td></tr></tbody></table></section><section id="emptySearchResultsPanel" hidden></section>`, mmsi, name)
	}))
	t.Cleanup(srv.Close)
	isedPause = 0
	now := time.Now().UTC()
	p.ingestPacket("kystverket", "kystverket", now, now, posReport(316061185, 49.3, -123.1))
	p.ingestPacket("kystverket", "kystverket", now, now, staticCallSign(316061185, "RUBYS STAR", ""))
	for i := 1; i <= isedRecordFailuresPerRound+1; i++ {
		p.ingestPacket("kystverket", "kystverket", now, now, staticCallSign(316000000+uint32(i), "BAD RECORD", ""))
	}
	mustFlush(t, p)
	if n := p.backfillISED(now, srv.URL, time.Minute); n != 0 {
		t.Fatalf("first round checked %d vessels, want the record-error cap before the valid vessel", n)
	}
	if got := requests.Load(); got != int64(isedRecordFailuresPerRound) {
		t.Fatalf("first round made %d asks, want the cap %d", got, isedRecordFailuresPerRound)
	}
	if n := p.backfillISED(now, srv.URL, time.Minute); n != 1 {
		t.Fatalf("second round checked %d vessels, want the valid vessel after the deferred records", n)
	}
	if got := requests.Load(); got != int64(isedRecordFailuresPerRound+2) {
		t.Fatalf("two rounds made %d asks, want deferred records skipped and 2 new asks", got)
	}
}

func TestISEDRecordErrorLimitIsRoundWide(t *testing.T) {
	p := storePipeline(t)
	requests := &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/html")
		mmsi := r.URL.Query().Get("mmsi")
		n, _ := strconv.ParseUint(mmsi, 10, 32)
		if n%2 == 0 {
			fmt.Fprint(w, `<section id="searchResultsPanel"><p id="searchResultsCount">No records found</p><table id="searchResults"><thead><tr><th>MMSI</th><th>Vessel name</th><th>Call sign</th></tr></thead><tbody></tbody></table></section><section id="emptySearchResultsPanel" hidden></section>`)
			return
		}
		fmt.Fprintf(w, `<section id="searchResultsPanel"><p id="searchResultsCount">1 record found</p><table id="searchResults"><thead><tr><th>MMSI</th><th>Vessel name</th><th>Call sign</th></tr></thead><tbody><tr><td>%s</td><td></td><td></td></tr></tbody></table></section><section id="emptySearchResultsPanel" hidden></section>`, mmsi)
	}))
	t.Cleanup(srv.Close)
	oldLimit, oldPause := isedRecordFailuresPerRound, isedPause
	isedRecordFailuresPerRound, isedPause = 3, 0
	t.Cleanup(func() { isedRecordFailuresPerRound, isedPause = oldLimit, oldPause })
	now := time.Now().UTC()
	for i := uint32(1); i <= 6; i++ {
		p.ingestPacket("kystverket", "kystverket", now.Add(-time.Duration(i)*time.Second), now, staticCallSign(316000000+i, "VESSEL", ""))
	}
	mustFlush(t, p)
	if n := p.backfillISED(now, srv.URL, time.Minute); n != 2 {
		t.Fatalf("checked %d valid records before round-wide malformed-record limit, want 2", n)
	}
	if got := requests.Load(); got != 5 {
		t.Fatalf("made %d requests, want stop at the third malformed record after 5 total", got)
	}
}

// Repeated service failures end the round rather than hammering a down registry: exactly the cutoff
// number of asks, and the vessels behind them wait for the next round.
func TestISEDFailuresEndRound(t *testing.T) {
	p := storePipeline(t)
	url, requests := fakeISED(t)
	isedPause = 0
	now := time.Now().UTC()
	// Four failing vessels heard recently, and a good one heard earlier, so the round meets the
	// failures first and must stop before reaching it.
	p.ingestPacket("kystverket", "kystverket", now.Add(-time.Hour), now.Add(-time.Hour), staticCallSign(316061185, "RUBYS STAR", ""))
	for _, mmsi := range []uint32{316999991, 316999992, 316999993, 316999994} {
		p.ingestPacket("kystverket", "kystverket", now, now, staticCallSign(mmsi, "BOOM BOAT", ""))
	}
	mustFlush(t, p)
	if n := p.backfillISED(now, url, time.Minute); n != 0 {
		t.Errorf("checked %d, want 0", n)
	}
	if got := requests.Load(); got != int64(isedFailuresInARow) {
		t.Errorf("made %d asks, want exactly the cutoff %d", got, isedFailuresInARow)
	}
	if p.ised.failures.Load() != int64(isedFailuresInARow) {
		t.Errorf("failures %d, want %d", p.ised.failures.Load(), isedFailuresInARow)
	}
}

func TestISEDRecountsAfterPartialRound(t *testing.T) {
	t.Run("failure cutoff", func(t *testing.T) {
		p := storePipeline(t)
		url, requests := fakeISED(t)
		isedPause = 0
		now := time.Now().UTC()
		p.ingestPacket("kystverket", "kystverket", now, now, posReport(316061185, 49.3, -123.1))
		p.ingestPacket("kystverket", "kystverket", now, now, staticCallSign(316061185, "RUBYS STAR", ""))
		for _, mmsi := range []uint32{316999991, 316999992, 316999993} {
			p.ingestPacket("kystverket", "kystverket", now.Add(-time.Minute), now.Add(-time.Minute), staticCallSign(mmsi, "BOOM BOAT", ""))
		}
		mustFlush(t, p)
		if n := p.backfillISED(now, url, time.Minute); n != 1 {
			t.Fatalf("checked %d vessels, want 1 before the cutoff", n)
		}
		if got := requests.Load(); got != 4 {
			t.Fatalf("made %d asks, want one success and three failures", got)
		}
		if got := p.ised.ships.Load(); got != 1 {
			t.Fatalf("ships gauge %d after partial round, want 1", got)
		}
	})

	t.Run("budget expiry", func(t *testing.T) {
		p := storePipeline(t)
		url, requests := fakeISED(t)
		oldPause := isedPause
		isedPause = time.Hour
		t.Cleanup(func() { isedPause = oldPause })
		now := time.Now().UTC()
		p.ingestPacket("kystverket", "kystverket", now, now, posReport(316061185, 49.3, -123.1))
		p.ingestPacket("kystverket", "kystverket", now, now, staticCallSign(316061185, "RUBYS STAR", ""))
		p.ingestPacket("kystverket", "kystverket", now.Add(-time.Minute), now.Add(-time.Minute), staticCallSign(316000003, "NO RECORD", ""))
		mustFlush(t, p)
		if n := p.backfillISED(now, url, 5*time.Second); n != 1 {
			t.Fatalf("checked %d vessels, want 1 before budget expiry", n)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("made %d asks, want only the first before budget expiry", got)
		}
		if got := p.ised.ships.Load(); got != 1 {
			t.Fatalf("ships gauge %d after budget expiry, want 1", got)
		}
	})
}
