package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BertoldVdb/go-ais"
)

func TestVesselSitemap(t *testing.T) {
	p := storePipeline(t)
	heardAgo(p, 257000003, "THIRD", 60, 5, time.Minute)
	heardAgo(p, 257000001, "FIRST", 60, 5, time.Hour)
	heardAgo(p, 257000002, "SECOND", 60, 5, 2*time.Hour)
	heardAgo(p, 257000004, "LONG GONE", 60, 5, time.Minute)
	heardAgo(p, 257000006, "BUOY", 60, 5, time.Minute)
	heardAgo(p, 257000007, "NOWHERE", 60, 5, time.Minute)
	// Not a ship's MMSI: a transmitter left at its default, a search-and-rescue aircraft's range,
	// and a navigation aid's, which net buoys sending as vessels use.
	heardAgo(p, 1, "DATAHUB", 60, 5, time.Minute)
	heardAgo(p, 111257001, "RESCUE", 60, 5, time.Minute)
	heardAgo(p, 994257001, "NET 1", 60, 5, time.Minute)
	// A ship's range, but no country's MID: a test unit left at its default.
	heardAgo(p, 200000008, "TEST", 60, 5, time.Minute)
	// Nameless: heard only by position.
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	p.ingestPacket("kystverket", "kystverket", at, at, posReport(257000005, 60, 5))
	mustFlush(t, p)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := p.store.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Placed a year ago: its page still answers and may be indexed, so it is still listed.
	exec("UPDATE vessels SET pos_at = ? WHERE mmsi = 257000004", unixMs(time.Now().Add(-365*24*time.Hour)))
	exec("UPDATE vessels SET kind = 'aton' WHERE mmsi = 257000006")
	exec("UPDATE vessels SET has_pos = 0 WHERE mmsi = 257000007")

	var index struct {
		PageSize int           `json:"page_size"`
		Pages    []sitemapPage `json:"pages"`
	}
	w := get(t, p, "/sitemap/vessels")
	if w.Code != 200 {
		t.Fatalf("index: %d %s", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &index); err != nil {
		t.Fatal(err)
	}
	if index.PageSize != sitemapPageSize || len(index.Pages) != 1 || index.Pages[0].Prefix != "257" || index.Pages[0].Vessels != 4 {
		t.Fatalf("index = %+v, want one page, Norway's 257, of the four named ships placed", index)
	}

	var page struct{ Vessels []sitemapVessel }
	w = get(t, p, "/sitemap/vessels?prefix=257")
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatalf("prefix 257: %d %s", w.Code, w.Body)
	}
	var got []string
	for _, v := range page.Vessels {
		got = append(got, v.Name)
	}
	if strings.Join(got, ",") != "FIRST,SECOND,THIRD,LONG GONE" {
		t.Fatalf("prefix 257 = %v, want FIRST SECOND THIRD LONG GONE in MMSI order", got)
	}
	// The index's lastmod is its page's newest.
	newest := time.Now().Add(-time.Hour).Truncate(time.Second)
	exec("UPDATE vessels SET page_at = ? WHERE mmsi IN (257000001, 257000004)", unixMs(newest.Add(-2*time.Hour)))
	exec("UPDATE vessels SET page_at = ? WHERE mmsi = 257000002", unixMs(newest))
	exec("UPDATE vessels SET page_at = ? WHERE mmsi = 257000003", unixMs(newest.Add(-time.Hour)))
	p.store.sitemap = sitemapMemo{}
	if err := json.Unmarshal(get(t, p, "/sitemap/vessels").Body.Bytes(), &index); err != nil {
		t.Fatal(err)
	}
	if want := newest.UTC().Format(time.RFC3339); index.Pages[0].LastMod != want {
		t.Errorf("lastmod = %s, want the newest vessel's, %s", index.Pages[0].LastMod, want)
	}

	// A prefix inside a page, or one with no vessels, is not a page: listing it would list vessels twice.
	for _, q := range []string{"prefix=2570", "prefix=366"} {
		if w := get(t, p, "/sitemap/vessels?"+q); w.Code != 404 {
			t.Errorf("%s: %d, want 404", q, w.Code)
		}
	}
	// Not an MMSI's digits, and the row-numbered pages from before.
	for _, q := range []string{"prefix=", "prefix=2", "prefix=25", "prefix=111", "prefix=800", "prefix=25x", "prefix=2570000011", "page=1"} {
		if w := get(t, p, "/sitemap/vessels?"+q); w.Code != 400 {
			t.Errorf("%s: %d, want 400", q, w.Code)
		}
	}
}

// A page is a country's MID, split into longer prefixes only where it outgrows the limit, and each vessel
// keeps its page whatever enters or leaves the list before it.
func TestVesselSitemapPrefixes(t *testing.T) {
	p := storePipeline(t)
	for _, mmsi := range []uint32{235000001, 235000002, 244100001, 244200001, 244200002, 257000001, 366000001} {
		heardAgo(p, mmsi, fmt.Sprintf("V%d", mmsi), 60, 5, time.Minute)
	}
	prefixes := func(splitAt int) string {
		t.Helper()
		pages, err := p.store.sitemapPages(splitAt)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, pg := range pages {
			out = append(out, fmt.Sprintf("%s:%d", pg.Prefix, pg.Vessels))
		}
		return strings.Join(out, " ")
	}
	if got := prefixes(10); got != "235:2 244:3 257:1 366:1" {
		t.Errorf("pages splitting above 10 = %s, want one per MID", got)
	}
	// 244 holds three: it splits by its fourth digit, and 2442 holds two and splits on to its MMSIs' own digits.
	if got := prefixes(1); got != "235000001:1 235000002:1 2441:1 244200001:1 244200002:1 257:1 366:1" {
		t.Errorf("pages splitting above 1 = %s", got)
	}
	// An arrival before a vessel does not move it: 257000001 stays in 257.
	heardAgo(p, 230000001, "NEW", 60, 5, time.Minute)
	if got := prefixes(3); got != "230:1 235:2 244:3 257:1 366:1" {
		t.Errorf("pages splitting above 3 after an arrival = %s", got)
	}
	vessels, err := p.store.sitemapVessels("244", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(vessels) != 2 || vessels[0].MMSI != 244100001 || vessels[1].MMSI != 244200001 {
		t.Fatalf("prefix 244 at most 2 = %+v, want 244100001 and 244200001", vessels)
	}
}

func TestVesselSitemapMemo(t *testing.T) {
	p := storePipeline(t)
	heardAgo(p, 257000001, "FIRST", 60, 5, time.Minute)
	now := time.Now()
	before, _, err := p.store.sitemapAnswer("", now)
	if err != nil {
		t.Fatal(err)
	}
	heardAgo(p, 366000002, "SECOND", 60, 5, time.Minute)
	kept, _, _ := p.store.sitemapAnswer("", now.Add(sitemapMemoFor-time.Second))
	if string(kept) != string(before) {
		t.Errorf("answer rebuilt inside the memo: %s, want %s", kept, before)
	}
	// A page the kept list does not name yet is not one, until the list is rebuilt.
	if _, found, _ := p.store.sitemapAnswer("366", now.Add(sitemapMemoFor-time.Second)); found {
		t.Errorf("prefix 366 found before the list of pages names it")
	}
	fresh, _, _ := p.store.sitemapAnswer("", now.Add(sitemapMemoFor))
	if string(fresh) == string(before) {
		t.Errorf("answer kept past the memo: %s", fresh)
	}
	if _, found, _ := p.store.sitemapAnswer("366", now.Add(sitemapMemoFor+time.Second)); !found {
		t.Errorf("prefix 366 not found once the rebuilt list names it")
	}
}

// A vessel's lastmod moves when its identity or size changes, from any writer, and not with each report
// or each voyage.
func TestVesselPageAt(t *testing.T) {
	p := storePipeline(t)
	const mmsi = 257000001
	start := time.Now().Add(-time.Hour).Truncate(time.Second)
	// write runs a write and returns the window of wall-clock milliseconds it ran in, after the last one's.
	write := func(f func()) writeWindow {
		t.Helper()
		time.Sleep(2 * time.Millisecond)
		w := writeWindow{from: time.Now().UnixMilli()}
		f()
		w.to = time.Now().UnixMilli()
		return w
	}
	hear := func(after time.Duration, pkt ais.Packet) writeWindow {
		t.Helper()
		return write(func() {
			at := start.Add(after)
			p.ingestPacket("kystverket", "kystverket", at, at, pkt)
			mustFlush(t, p)
		})
	}
	exec := func(q string) writeWindow {
		t.Helper()
		return write(func() {
			if _, err := p.store.db.Exec(q, mmsi); err != nil {
				t.Fatal(err)
			}
		})
	}
	pageAt := func() int64 {
		t.Helper()
		var n int64
		if err := p.store.db.QueryRow("SELECT page_at FROM vessels WHERE mmsi = ?", mmsi).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// A day passes, as far as the debounce can tell. page_at is not a column the triggers watch.
	dayLater := func() int64 {
		t.Helper()
		if _, err := p.store.db.Exec("UPDATE vessels SET page_at = page_at - 2 * 86400000 WHERE mmsi = ?", mmsi); err != nil {
			t.Fatal(err)
		}
		return pageAt()
	}
	static := shipStatic(mmsi, "FIRST").(ais.ShipStaticData)

	if w, got := hear(0, posReport(mmsi, 60.95, 5.1)), pageAt(); !w.has(got) {
		t.Fatalf("new vessel's page_at = %d, want its write's %v", got, w)
	}
	// Its first name brings it into the sitemap, a minute after the record took it.
	if w, got := hear(time.Minute, static), pageAt(); !w.has(got) {
		t.Fatalf("after its first name: %d, want %v", got, w)
	}
	old := dayLater()
	hear(2*time.Minute, posReport(mmsi, 60.96, 5.1))
	// Across 61°N at about six knots.
	hear(30*time.Minute, posReport(mmsi, 61.01, 5.1))
	hear(31*time.Minute, static)
	static.MaximumStaticDraught = 9.8
	static.Eta = ais.FieldETA{Month: 9, Day: 21, Hour: 6}
	hear(32*time.Minute, static)
	if got := pageAt(); got != old {
		t.Errorf("after moves, the same static report, and a new draught and ETA: %d, want %d still", got, old)
	}
	// Destination is the crew's free text for the voyage, typed anew each trip.
	static.Destination = "SEBMA"
	hear(33*time.Minute, static)
	if got := pageAt(); got != old {
		t.Errorf("after a new destination: %d, want %d still", got, old)
	}
	static.CallSign = "LAJB9"
	if w, got := hear(34*time.Minute, static), pageAt(); !w.has(got) {
		t.Errorf("after a new call sign: %d, want %v", got, w)
	}
	// Inside the day, another version of the static data does not move it again.
	bound := pageAt()
	static.CallSign = "LAJB7"
	hear(35*time.Minute, static)
	if got := pageAt(); got != bound {
		t.Errorf("after a second call sign inside the day: %d, want %d still", got, bound)
	}
	// Writers that leave seen alone: the import filling a blank, the kind migration.
	dayLater()
	if w, got := exec("UPDATE vessels SET callsign = 'LAJB8' WHERE mmsi = ?"), pageAt(); !w.has(got) {
		t.Errorf("after a call sign changed without a report: %d, want %v", got, w)
	}
	dayLater()
	if w, got := exec("UPDATE vessels SET kind = 'gear', flag = '' WHERE mmsi = ?"), pageAt(); !w.has(got) {
		t.Errorf("after a new kind: %d, want %v", got, w)
	}
}

// A record the previous rule's trigger is still in takes this build's rule when it is opened: destination
// no longer moves page_at.
func TestOpenStoreReplacesPageTrigger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "aiscast.db")
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"INSERT INTO vessels (mmsi, name, destination, seen, first_seen) VALUES (257000001, 'OLD', 'NOOSL', 5000, 1000)",
		"DROP TRIGGER vessels_page_update",
		`CREATE TRIGGER vessels_page_update AFTER UPDATE OF destination ON vessels
			WHEN NEW.destination IS NOT OLD.destination
			BEGIN UPDATE vessels SET page_at = 9000 WHERE mmsi = NEW.mmsi; END`,
		"UPDATE vessels SET page_at = 5000 WHERE mmsi = 257000001",
	} {
		if _, err := st.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	st.close()
	if st, err = openStore(path); err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if _, err := st.db.Exec("UPDATE vessels SET destination = 'SEBMA' WHERE mmsi = 257000001"); err != nil {
		t.Fatal(err)
	}
	var pageAt int64
	if err := st.db.QueryRow("SELECT page_at FROM vessels WHERE mmsi = 257000001").Scan(&pageAt); err != nil || pageAt != 5000 {
		t.Errorf("page_at after a new destination = %d (%v), want 5000 still", pageAt, err)
	}
}

// writeWindow is the wall-clock milliseconds a write ran in.
type writeWindow struct{ from, to int64 }

func (w writeWindow) has(ms int64) bool { return ms >= w.from && ms <= w.to }

// A record from before page_at gains it, set to each vessel's seen, and the triggers that keep it.
func TestOpenStoreAddsPageAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "aiscast.db")
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"INSERT INTO vessels (mmsi, name, seen, first_seen) VALUES (257000001, 'OLD', 5000, 1000)",
		"DROP TRIGGER vessels_page_insert",
		"DROP TRIGGER vessels_page_update",
		"ALTER TABLE vessels DROP COLUMN page_at",
	} {
		if _, err := st.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	st.close()
	if st, err = openStore(path); err != nil {
		t.Fatal(err)
	}
	defer st.close()
	var pageAt int64
	if err := st.db.QueryRow("SELECT page_at FROM vessels WHERE mmsi = 257000001").Scan(&pageAt); err != nil || pageAt != 5000 {
		t.Errorf("page_at = %d (%v), want seen, 5000", pageAt, err)
	}
	before := time.Now().UnixMilli()
	if _, err := st.db.Exec("UPDATE vessels SET name = 'NEW' WHERE mmsi = 257000001"); err != nil {
		t.Fatal(err)
	}
	if err := st.db.QueryRow("SELECT page_at FROM vessels WHERE mmsi = 257000001").Scan(&pageAt); err != nil || pageAt < before {
		t.Errorf("page_at after a rename = %d (%v), want the time of the write, from %d", pageAt, err, before)
	}
}

// A vessel's ENI is part of what its page shows, so its first appearance and each change move lastmod under the
// same once-a-day rule as the rest of its identity.
func TestVesselPageAtFollowsENI(t *testing.T) {
	p := storePipeline(t)
	const mmsi = 257000001
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	p.ingestPacket("kystverket", "kystverket", at, at, shipStatic(mmsi, "FIRST"))
	mustFlush(t, p)
	pageAt := func() int64 {
		t.Helper()
		var n int64
		if err := p.store.db.QueryRow("SELECT page_at FROM vessels WHERE mmsi = ?", mmsi).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// set writes the ENI after a day has passed, as far as the debounce can tell, when later is true.
	set := func(eni string, later bool) (before int64, w writeWindow) {
		t.Helper()
		if later {
			if _, err := p.store.db.Exec("UPDATE vessels SET page_at = page_at - 2 * 86400000 WHERE mmsi = ?", mmsi); err != nil {
				t.Fatal(err)
			}
		}
		before = pageAt()
		time.Sleep(2 * time.Millisecond)
		w.from = time.Now().UnixMilli()
		if _, err := p.store.db.Exec("UPDATE vessels SET eni = ? WHERE mmsi = ?", eni, mmsi); err != nil {
			t.Fatal(err)
		}
		w.to = time.Now().UnixMilli()
		return before, w
	}
	if _, w := set("02103547", true); !w.has(pageAt()) {
		t.Errorf("after its first ENI: %d, want %v", pageAt(), w)
	}
	bound := pageAt()
	set("04812030", false)
	if got := pageAt(); got != bound {
		t.Errorf("after a second ENI inside the day: %d, want %d still", got, bound)
	}
	if _, w := set("02103547", true); !w.has(pageAt()) {
		t.Errorf("after a changed ENI: %d, want %v", pageAt(), w)
	}
	if before, _ := set("02103547", true); pageAt() != before {
		t.Errorf("after the same ENI again: %d, want %d still", pageAt(), before)
	}
}

// A vessel's first position can bring its page into the sitemap, so it moves page_at at once, as a first
// name does, and the index's lastmod for the vessel's file moves with it.
func TestVesselPageAtFollowsFirstPosition(t *testing.T) {
	p := storePipeline(t)
	const mmsi = 257000001
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	p.ingestPacket("kystverket", "kystverket", at, at, shipStatic(mmsi, "FIRST"))
	mustFlush(t, p)
	pageAt := func() int64 {
		t.Helper()
		var n int64
		if err := p.store.db.QueryRow("SELECT page_at FROM vessels WHERE mmsi = ?", mmsi).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Named inside the day, as the import of an archive's static report would leave it.
	before := pageAt()
	time.Sleep(2 * time.Millisecond)
	from := time.Now().UnixMilli()
	if _, err := p.store.db.Exec("UPDATE vessels SET has_pos = 1, pos_at = ? WHERE mmsi = ?", unixMs(at.Add(-90*24*time.Hour)), mmsi); err != nil {
		t.Fatal(err)
	}
	if got := pageAt(); got < from || got == before {
		t.Errorf("page_at after a first position = %d, want the write's time, from %d", got, from)
	}
	// A later position does not move it.
	bound := pageAt()
	if _, err := p.store.db.Exec("UPDATE vessels SET pos_at = ? WHERE mmsi = ?", unixMs(at), mmsi); err != nil {
		t.Fatal(err)
	}
	if got := pageAt(); got != bound {
		t.Errorf("page_at after a later position = %d, want %d still", got, bound)
	}
}

// Becoming a vessel, or gaining a flag, can bring a page into the sitemap too, so neither waits out the day.
func TestVesselPageAtFollowsEntry(t *testing.T) {
	p := storePipeline(t)
	const mmsi = 257000001
	heardAgo(p, mmsi, "FIRST", 60, 5, time.Hour)
	pageAt := func() int64 {
		t.Helper()
		var n int64
		if err := p.store.db.QueryRow("SELECT page_at FROM vessels WHERE mmsi = ?", mmsi).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, step := range []struct{ out, in string }{
		{"UPDATE vessels SET kind = 'gear' WHERE mmsi = ?", "UPDATE vessels SET kind = 'vessel' WHERE mmsi = ?"},
		{"UPDATE vessels SET flag = '' WHERE mmsi = ?", "UPDATE vessels SET flag = 'NO' WHERE mmsi = ?"},
	} {
		if _, err := p.store.db.Exec(step.out, mmsi); err != nil {
			t.Fatal(err)
		}
		// Inside the day, so only the entry exception can move it.
		before := pageAt()
		time.Sleep(2 * time.Millisecond)
		from := time.Now().UnixMilli()
		if _, err := p.store.db.Exec(step.in, mmsi); err != nil {
			t.Fatal(err)
		}
		if got := pageAt(); got < from || got == before {
			t.Errorf("%s: page_at = %d, want the write's time, from %d", step.in, got, from)
		}
	}
}
