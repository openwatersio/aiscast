package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BertoldVdb/go-ais"
)

func rowOf(t *testing.T, rows []stationRow, id string) stationRow {
	t.Helper()
	for _, r := range rows {
		if r.Station == id {
			return r
		}
	}
	t.Fatalf("no row %s in %+v", id, rows)
	return stationRow{}
}

// One volunteer receiver is one station, whatever paths its TAG s: names. A feed's s: still names separate
// receivers, and its stations stay apart.
func TestTagSplitsFeedStationsOnly(t *testing.T) {
	p := testPipeline(t)
	now := time.Now()
	p.Ingest(Reception{Source: "station:mmsi:368168720", Station: "station:mmsi:368168720", RecvTime: now, Body: `\s:n2k*7E\!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23`})
	// Only a peer-role publish (Stations) files an s: that is a station id as a station of its own.
	p.Ingest(Reception{Source: "station:mmsi:368168720", Station: "station:mmsi:368168720", RecvTime: now, Body: tagLine("station:ed25519:x", now, "!AIVDM,1,1,,B,14eGkT002lo<6sfL22EC<2Qn080A,0*11")})
	p.Ingest(Reception{Source: "udp:abc", Station: "udp:abc", RecvTime: now, Body: `\s:n2k*7E\!AIVDM,1,1,,A,15NJ5cPP00o?8pHG8CpSWwvP2<1h,0*6E`})
	p.Ingest(Reception{Source: "kystverket", Station: "kystverket", RecvTime: now, Body: `\s:2573010*7B\!BSVDM,1,1,,B,13noH:00000H@P@RSPEakGK@0D33,0*43`})
	var ids []string
	for _, r := range p.stations.rows(now, nil) {
		ids = append(ids, r.Station)
	}
	if want := []string{"kystverket/2573010", "station:mmsi:368168720", "udp:abc"}; !slices.Equal(ids, want) {
		t.Errorf("stations %v, want %v", ids, want)
	}
}

// A station's row takes the series' figures where the series has the station: vessels, unique vessels, uptime, its
// receptions and duplicates, and its first hour when earlier than the live row's. Without them it keeps the live
// counts and has no uptime.
func TestStationRowsTakeTheSeries(t *testing.T) {
	p := testPipeline(t)
	now := time.Now()
	p.ingestPacket("s1", "s1", now, now, posReport(366000001, 41.5, -70.6))
	p.ingestPacket("s2", "s2", now, now, posReport(366000002, 41.5, -70.6))
	first := now.Truncate(time.Hour).Add(-47 * time.Hour)
	// 35 of the 47 hours before this one heard, and this one: 36 of 48
	f := &fakeSeries{counts: map[string]stationCount{"s1": {first: first, past: 35, now: true, live: 3, day: 9, unique: 2}},
		totals: map[string]stationCount{"s1": {first: first, receptions: 500, firsts: 450}}}
	p.attachClickHouse(&chStore{w: &fakeCH{}, series: f})
	p.refreshRollups(f, now)
	rows := p.stationRows(now)
	r := rowOf(t, rows, "s1")
	if r.Vessels != 3 || r.Vessels24 != 9 || r.Exclusive != 2 || r.Uptime == nil || *r.Uptime != 0.75 || r.Positions != 450 || r.Dups != 50 || !r.FirstSeen.Equal(first) {
		t.Errorf("s1 from the series: %+v", r)
	}
	if r := rowOf(t, rows, "s2"); r.Uptime != nil || r.Vessels24 != 0 || r.Positions != 1 {
		t.Errorf("s2 without the series: %+v", r)
	}
	if f.reads != 1 {
		t.Errorf("serving the list read the series: %d reads", f.reads)
	}
	// A station new since the totals' last read keeps its counts since the start, rather than reading 0, and has no
	// uptime until its first hour is known.
	f.counts["s2"] = stationCount{first: now.Truncate(time.Hour), now: true, day: 1}
	p.refreshRollups(f, now.Add(time.Minute))
	if r := rowOf(t, p.stationRows(now.Add(time.Minute)), "s2"); r.Positions != 1 || r.Uptime != nil {
		t.Errorf("s2 heard since the totals: %+v", r)
	}
}

// Own-ship candidates read back at start are claimed by their station when it is next heard, or at once when it
// already has been, so two vessels sent as own within the hour still mean no own vessel after a restart. Until then
// they decide the own vessel of a station listed from the series.
func TestOwnCandidatesSurviveRestart(t *testing.T) {
	p := testPipeline(t)
	now := time.Now()
	p.ingestPacket("heard", "heard", now, now, posReport(366000001, 41.5, -70.6))
	p.stations.restoreOwn(map[string]map[uint32]int64{"heard": {227006760: now.Unix()}, "later": {227006761: now.Unix()}})
	if own := p.stations.ownShips(); own["heard"][227006760] != now.Unix() || own["later"][227006761] != now.Unix() {
		t.Errorf("own ships before the second station reports: %v", own)
	}
	p.ingestPacket("later", "later", now, now, posReport(366000001, 41.5, -70.6))
	if own := p.stations.ownShips(); own["later"][227006761] != now.Unix() {
		t.Errorf("a restored candidate not claimed when its station reported: %v", own)
	}
}

// Until the candidates from before the start are back, no own vessel is decided: a station that sent two vessels
// as its own within the hour before the restart, and one of them since, still has none.
func TestOwnVesselWaitsForRestoredCandidates(t *testing.T) {
	p := testPipeline(t)
	now := time.Now()
	p.stations.ownPending.Store(true)
	p.Ingest(Reception{Source: "station:ed25519:k", Station: "station:ed25519:k", RecvTime: now, Body: `\s:n2k*7E\!AIVDO,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*21`})
	p.refreshOwn(now)
	if r := rowOf(t, p.stationRows(now), "station:ed25519:k"); r.MMSI != 0 {
		t.Fatalf("own vessel decided before the candidates were back: %+v", r)
	}
	// A vessel decided before the restart keeps its name meanwhile.
	p.ingestPacket("aishub", "aishub", now, now, ais.ShipStaticData{Header: ais.Header{MessageID: 5, UserID: 227006761}, Valid: true, Name: "TENDER"})
	p.stations.event(&Event{Station: "station:ed25519:z", Source: "station:ed25519:z", Time: now, MMSI: 1})
	p.names.mu.Lock()
	p.names.meta("station:ed25519:z").Own = 227006761
	p.names.mu.Unlock()
	p.refreshOwn(now)
	if r := rowOf(t, p.stationRows(now), "station:ed25519:z"); r.Name != "TENDER" {
		t.Errorf("a vessel decided before the restart lost its name while candidates were pending: %+v", r)
	}
	p.stations.restoreOwn(map[string]map[uint32]int64{"station:ed25519:k": {366000002: now.Add(-10 * time.Minute).Unix()}})
	p.refreshOwn(now)
	if r := rowOf(t, p.stationRows(now), "station:ed25519:k"); r.MMSI != 0 {
		t.Errorf("two own vessels within the hour across the restart, yet one decided: %+v", r)
	}
}

// A restart lists the stations the series heard before it within stationKeep, but never a udp: or mmsi: one. They
// take their source and last reception from the series, their ring from the usage file, and no extent, which is
// kept only for the stations heard since the start.
func TestRowsListTheSeriesStations(t *testing.T) {
	p := testPipeline(t)
	now := time.Now()
	day := now.Add(-24 * time.Hour)
	ring := &hourRing{}
	ring.add(day)
	ring.add(day)
	p.stations.restoreRings(map[string]ringState{"station:ed25519:k": ring.state()})
	p.stations.event(&Event{Station: "live", Source: "live", Time: now, MMSI: 366000001})
	p.stations.event(&Event{Station: "gone", Source: "gone", Time: now.Add(-stationKeep - time.Hour), MMSI: 366000001})
	p.stations.event(&Event{Station: "expired", Source: "expired", Time: now.Add(-stationKeep - time.Hour), MMSI: 366000001})
	counts := map[string]stationCount{
		"station:ed25519:k":  {source: "station", last: day, first: day.Add(-48 * time.Hour), receptions: 10, firsts: 7, totaled: true, uptime: 0.5},
		"kystverket/2573010": {source: "kystverket", last: day, first: day},
		"expired":            {source: "expired", last: day, first: day}, // heard live over 30 days ago, by the series since
		"udp:fed":            {source: "udp", last: day},                 // never from the series
		"mmsi:366000009":     {source: "mmsi", last: day},
		"old":                {source: "old", last: now.Add(-stationKeep - time.Hour)},
		"v1:ed25519:k":       {source: "v1", last: day}, // a volunteer before station: named it
		"totals-only":        {receptions: 5, firsts: 5, totaled: true},
	}
	rows := p.stations.rows(now, counts)
	var ids []string
	for _, r := range rows {
		ids = append(ids, r.Station)
	}
	if want := []string{"expired", "kystverket/2573010", "live", "station:ed25519:k"}; !slices.Equal(ids, want) {
		t.Fatalf("listed %v, want %v", ids, want)
	}
	k := rowOf(t, rows, "station:ed25519:k")
	if k.Source != "station:ed25519:k" || !k.LastSeen.Equal(day.UTC()) || !k.FirstSeen.Equal(day.Add(-48*time.Hour).UTC()) ||
		k.Positions != 7 || k.Dups != 3 || k.Uptime == nil || k.Events["last_7d"] != 2 || k.BBox != nil {
		t.Errorf("series station: %+v", k)
	}
	if f := rowOf(t, rows, "kystverket/2573010"); f.Source != "kystverket" || f.Uptime != nil || f.Positions != 0 {
		t.Errorf("feed receiver: %+v", f)
	}
	if l := rowOf(t, rows, "live"); l.BBox != nil {
		t.Errorf("a station with no position has an extent: %+v", l.BBox)
	}
	// /v1/stats and MCP count the same list.
	p.refreshRollups(&fakeSeries{counts: counts}, now)
	w := httptest.NewRecorder()
	p.serveStats(w, httptest.NewRequest("GET", "/v1/stats", nil))
	var stats struct {
		Stations struct{ Total int } `json:"stations"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &stats); err != nil || stats.Stations.Total != 4 {
		t.Errorf("/v1/stats total %d, %v; want the 4 listed", stats.Stations.Total, err)
	}
	// A revoked token's station leaves the list.
	p.auth = &verifier{revoked: map[string]bool{"ed25519:k": true}}
	p.refreshRollups(&fakeSeries{counts: counts}, now)
	if counts, _ := p.rollups(now); slices.ContainsFunc(p.stations.rows(now, counts), func(r stationRow) bool { return r.Station == "station:ed25519:k" }) {
		t.Error("a revoked token's station is still listed")
	}
}

// A late copy leaves last_seen alone, so it cannot age a station that is still reporting out of the list.
func TestLateEventKeepsStation(t *testing.T) {
	p := testPipeline(t)
	now := time.Now()
	p.stations.event(&Event{Station: "s1", Source: "s1", Time: now, MMSI: 366000001})
	p.stations.event(&Event{Station: "s1", Source: "s1", Time: now.Add(-stationKeep - time.Hour), MMSI: 366000002})
	p.stations.dup(&Event{Station: "s1", Source: "s1", Time: now.Add(-stationKeep - time.Hour), Packet: posReport(366000003, 41.7, -70.4)})
	if r := rowOf(t, p.stations.rows(now, nil), "s1"); !r.LastSeen.Equal(now.UTC()) {
		t.Errorf("late copy moved last_seen: %+v", r)
	}
}

// Until the series answers, a station missing from the list may be one it heard before the start, so its page is
// unavailable rather than unknown. Without ClickHouse, a station not heard since the start is unknown.
func TestUnknownStationWaitsForTheSeries(t *testing.T) {
	p := testPipeline(t)
	get := func() int {
		w := httptest.NewRecorder()
		p.serveStations(w, httptest.NewRequest("GET", "/v1/stations/kystverket/1", nil))
		return w.Code
	}
	if code := get(); code != http.StatusNotFound {
		t.Errorf("without ClickHouse: %d, want 404", code)
	}
	p.series.expected.Store(true)
	if code := get(); code != http.StatusServiceUnavailable {
		t.Errorf("before the series answers: %d, want 503", code)
	}
	if _, out, err := p.mcpGetCoverage(context.Background(), nil, mcpCoverageIn{Station: "kystverket/1"}); err != nil || !strings.Contains(out.Note, "not loaded yet") {
		t.Errorf("MCP before the series answers: %q, %v", out.Note, err)
	}
	p.refreshRollups(&fakeSeries{counts: map[string]stationCount{}}, time.Now())
	if code := get(); code != http.StatusNotFound {
		t.Errorf("once the series answers without it: %d, want 404", code)
	}
}

// A sentence carrying a payload a feed's rebuilt report already delivered is a copy of that report, most often the
// report itself, returned by a client of the stream. It earns the station nothing and reaches no subscriber again,
// whether the feed stamped the report as it arrived or a minute before, as AISHub does, and whether the report was
// built here or came built from a hub, with a channel. What the station hears itself still counts, and so does the
// same payload once the window has passed.
func TestAnEchoOfARebuiltReportEarnsNothing(t *testing.T) {
	const station = "station:ed25519:echo"
	sentence := func(p *Pipeline, mmsi uint32) string {
		return p.encoder.EncodeSentence(aisnmeaPacket('A', p.codec.EncodePacket(posReport(mmsi, 59.9, 10.7))))[0]
	}
	for _, c := range []struct {
		name          string
		stampedBefore time.Duration // how long before it arrived the feed stamped the report
		fromHub       bool
		after         time.Duration // how long after it arrived the station sent it back
		echo          bool
	}{
		{"at once", 0, false, time.Second, true},
		{"after a batch", 0, false, 30 * time.Second, true},
		{"of a report stamped a minute before", 65 * time.Second, false, 50 * time.Second, true},
		{"of a hub's report", 0, true, 30 * time.Second, true},
		{"of a hub's report at once", 0, true, time.Second, true},
		{"past the window", 0, false, echoWindow, false},
	} {
		p := testPipeline(t)
		sub := p.subscribe()
		t0 := time.Now().Add(-10 * time.Minute)
		if c.fromHub {
			p.Ingest(Reception{Source: "aishub:hub", Station: "aishub:hub", RecvTime: t0, Synthesized: true, Body: sentence(p, 257000001)})
		} else {
			p.ingestPacket("aishub", "aishub", t0.Add(-c.stampedBefore), t0, posReport(257000001, 59.9, 10.7))
		}
		ev := <-sub.ch
		p.Ingest(Reception{Source: station, Station: station, RecvTime: t0.Add(c.after), Body: ev.Sentences[0]})
		echoes, events := int64(1), int64(0)
		if !c.echo {
			echoes, events = 0, 1
		}
		if n := p.stations.events24h([]string{station}, time.Now()); n != events || int64(len(sub.ch)) != events || p.stats.echoes.Load() != echoes {
			t.Errorf("%s: the sentence earned %d events, %d reached the stream, %d echoes; want %d events and %d echoes",
				c.name, n, len(sub.ch), p.stats.echoes.Load(), events, echoes)
		}
		p.Ingest(Reception{Source: station, Station: station, RecvTime: t0.Add(c.after), Body: sentence(p, 257000002)})
		if n := p.stations.events24h([]string{station}, time.Now()); n != events+1 || p.stats.echoes.Load() != echoes {
			t.Errorf("%s: the station's own reception left it %d events and %d echoes", c.name, n, p.stats.echoes.Load())
		}
	}
}

// A station's sentence that arrives before a feed's rebuilt copy of the same report is the first copy, not an echo.
func TestAReceptionBeforeTheRebuiltReportIsNoEcho(t *testing.T) {
	const station = "station:ed25519:first"
	p := testPipeline(t)
	t0 := time.Now().Add(-10 * time.Minute)
	body := p.encoder.EncodeSentence(aisnmeaPacket('A', p.codec.EncodePacket(posReport(257000001, 59.9, 10.7))))[0]
	p.Ingest(Reception{Source: station, Station: station, RecvTime: t0, Body: body})
	p.ingestPacket("aishub", "aishub", t0, t0.Add(20*time.Second), posReport(257000001, 59.9, 10.7))
	p.Ingest(Reception{Source: station, Station: station, RecvTime: t0.Add(-time.Second), Body: p.encoder.EncodeSentence(aisnmeaPacket('B', p.codec.EncodePacket(posReport(257000001, 59.9, 10.7))))[0]})
	if n := p.stations.events24h([]string{station}, time.Now()); n != 2 || p.stats.echoes.Load() != 0 {
		t.Errorf("the station earned %d events with %d echoes, want both its sentences' and none", n, p.stats.echoes.Load())
	}
}

// A station has its flags only when the series' read of them succeeded: a failed read leaves the field out, where
// zeros would say the station had none.
func TestStationFlagsAreAbsentUntilRead(t *testing.T) {
	if r := withSeries(stationRow{}, stationCount{totaled: true}); r.Flagged != nil {
		t.Errorf("a station whose flags were not read has %+v", *r.Flagged)
	}
	r := withSeries(stationRow{}, stationCount{flagged: true, flags: stationFlags{Jumps: 2, JumpVessels: 1}})
	if r.Flagged == nil || *r.Flagged != (stationFlags{Jumps: 2, JumpVessels: 1}) {
		t.Errorf("a station whose flags were read has %+v", r.Flagged)
	}
}

// A station is flagged by the vessels it sent jumps for, when they are both several and a fair share of what it
// heard; one vessel's thousand jumps flag no one. A station first heard this week is new.
func TestStationState(t *testing.T) {
	now := time.Now()
	old, recent := now.Add(-30*24*time.Hour), now.Add(-time.Hour)
	for _, c := range []struct {
		f       stationFlags
		vessels int
		first   time.Time
		want    string
	}{
		{stationFlags{}, 100, old, "ok"},
		{stationFlags{}, 100, recent, "new"},
		{stationFlags{Jumps: 1000, JumpVessels: 1}, 20, old, "ok"},
		{stationFlags{JumpVessels: 4}, 10, old, "ok"},     // too few vessels
		{stationFlags{JumpVessels: 11}, 69000, old, "ok"}, // too small a share
		{stationFlags{JumpVessels: 5}, 100, old, "flagged"},
		{stationFlags{DisputedVessels: 6}, 50, old, "ok"},     // disputed on, which the station whose position was kept is too
		{stationFlags{JumpVessels: 5}, 20, recent, "flagged"}, // flagged before new
	} {
		if got := stationState(c.f, c.vessels, c.first, now); got != c.want {
			t.Errorf("%+v of %d vessels is %s, want %s", c.f, c.vessels, got, c.want)
		}
	}
	if r := withState(stationRow{}, true, now); r.State != "" {
		t.Errorf("a station without its flags has state %q", r.State)
	}
	if r := withState(stationRow{Flagged: &stationFlags{}, FirstSeen: recent}, false, now); r.State != "" {
		t.Errorf("a station without its first hour has state %q", r.State)
	}
	if r := withState(stationRow{Flagged: &stationFlags{JumpVessels: 5}, Vessels24: 20, FirstSeen: recent}, false, now); r.State != "flagged" {
		t.Errorf("a flagged station without its first hour has state %q", r.State)
	}
	if r := withState(stationRow{Flagged: &stationFlags{}, FirstSeen: old}, true, now); r.State != "ok" {
		t.Errorf("a station with its flags and first hour has state %q", r.State)
	}
}

// A station in BLOCKED_STATIONS is dropped before the fold, the stream, and the station list.
func TestABlockedStationIsDropped(t *testing.T) {
	t.Setenv("BLOCKED_STATIONS", "udp:bad, udp:other") // read where every pipeline is built, a replay's included
	p := testPipeline(t)
	sub := p.subscribe()
	now := time.Now()
	p.Ingest(Reception{Source: "udp:bad", Station: "udp:bad", RecvTime: now, Body: testSentence})
	p.Ingest(Reception{Source: "udp:good", Station: "udp:good", RecvTime: now, Body: testSentence})
	select {
	case ev := <-sub.ch:
		if ev.Station != "udp:good" {
			t.Errorf("the blocked station's report was emitted: %s", ev.Station)
		}
	case <-time.After(time.Second):
		t.Fatal("the other station's copy of the report was not emitted")
	}
	if n := p.stats.blocked.Load(); n != 1 {
		t.Errorf("%d messages counted blocked, want 1", n)
	}
	for _, r := range p.stations.rows(time.Now(), nil) {
		if r.Station == "udp:bad" {
			t.Error("the blocked station is listed")
		}
	}
}

// A UDP station's report goes to the AISHub feed as a token station's does, though no other source has heard the
// vessel.
func TestUDPReportsAreForwardedUncorroborated(t *testing.T) {
	l, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	f, err := newUDPFeeder(l.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	p := testPipeline(t)
	sub := p.subscribe()
	p.Ingest(Reception{Source: "udp:only", Station: "udp:only", RecvTime: time.Now(), Body: testSentence})
	select {
	case ev := <-sub.ch:
		f.send(p, ev)
	case <-time.After(time.Second):
		t.Fatal("no event")
	}
	l.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 256)
	n, _, err := l.ReadFrom(buf)
	if err != nil || !strings.HasPrefix(string(buf[:n]), "!AIVDM") {
		t.Fatalf("the feed got %q, %v", buf[:n], err)
	}
}

// A station whose every report is an impossible jump is listed, credited nothing, so its flags have a row to show on.
func TestAStationOfOnlyJumpsIsListed(t *testing.T) {
	p := testPipeline(t)
	const mmsi = 257000001
	now := time.Now().Add(-time.Minute)
	p.ingestPacket("kystverket", "kystverket", now, now, posReport(mmsi, 59.9, 10.7))
	p.ingestPacket("udp:far", "udp:far", now.Add(5*time.Second), now.Add(5*time.Second), posReport(mmsi, 20.0, 10.7))
	var row *stationRow
	for _, r := range p.stations.rows(time.Now(), map[string]stationCount{
		"udp:far": {flagged: true, flags: stationFlags{Jumps: 9, JumpVessels: 5}},
	}) {
		if r.Station == "udp:far" {
			row = &r
		}
	}
	if row == nil {
		t.Fatal("the station is not listed")
	}
	if row.State != "flagged" || row.Events["last_24h"] != 0 {
		t.Errorf("the station has state %q and %d events, want flagged and none", row.State, row.Events["last_24h"])
	}
}
