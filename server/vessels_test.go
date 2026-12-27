package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BertoldVdb/go-ais"
)

func TestUpdateVesselStalePosition(t *testing.T) {
	p := testPipeline(t)
	t0 := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	pos := func(at time.Time, lat float64) *Event {
		return &Event{Time: at, Source: "local", MMSI: 1, Type: "PositionReport", Packet: ais.PositionReport{
			Header: ais.Header{UserID: 1}, Latitude: ais.FieldLatLonFine(lat), Longitude: 10, Cog: 90, Sog: 5, TrueHeading: 511, NavigationalStatus: 0}}
	}
	p.updateVessel(pos(t0, 50))

	// late report from a slow source: older time, different position, and a name (ExtendedClassB carries one)
	late := &Event{Time: t0.Add(-90 * time.Second), Source: "aishub", MMSI: 1, Type: "ExtendedClassBPositionReport", Packet: ais.ExtendedClassBPositionReport{
		Header: ais.Header{UserID: 1}, Latitude: 49, Longitude: 10, Cog: 180, Sog: 1, TrueHeading: 511, Name: "LATE"}}
	p.updateVessel(late)

	v := p.vessels[1]
	if v.Lat != 50 || v.Cog != 90 || v.Sog != 5 || !v.Seen.Equal(t0) || v.Source != "local" {
		t.Fatalf("stale event overwrote cache: %+v", v)
	}
	if v.Name != "LATE" {
		t.Fatalf("static field from stale event not folded: %+v", v)
	}
	if late.Lat != 49 || late.Name != "LATE" {
		t.Fatalf("stale event not stamped with own position/name: lat=%v name=%q", late.Lat, late.Name)
	}

	// within 1 s counts as fresh (sources stamp whole seconds)
	p.updateVessel(pos(t0.Add(-500*time.Millisecond), 50.1))
	if p.vessels[1].Lat != 50.1 {
		t.Fatalf("sub-second-older event should apply: %+v", p.vessels[1])
	}
}

func TestStaleEventNotBroadcast(t *testing.T) {
	p := testPipeline(t)
	sub := p.subscribe()
	t0 := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	report := func(lat float64) ais.Packet {
		return ais.PositionReport{Header: ais.Header{MessageID: 1, UserID: 257000002}, Valid: true,
			Latitude: ais.FieldLatLonFine(lat), Longitude: 10, Cog: 360, Sog: 102.3, TrueHeading: 511, NavigationalStatus: 15}
	}
	p.ingestPacket("kystverket", "kystverket", t0, t0, report(50))
	if len(sub.ch) != 1 {
		t.Fatalf("fresh event not broadcast: %d", len(sub.ch))
	}
	<-sub.ch

	// a slow source's copy of an already-superseded report: archived and folded, never streamed
	before := p.stats.stale.Load()
	p.ingestPacket("aishub", "aishub", t0.Add(-90*time.Second), t0.Add(-90*time.Second), report(49))
	if len(sub.ch) != 0 || p.stats.stale.Load() != before+1 {
		t.Fatalf("stale event broadcast: events=%d stale=%d→%d", len(sub.ch), before, p.stats.stale.Load())
	}
}

// quantStep is the AIS lat/lon resolution: 1/10000 minute, i.e. 1/600000 of a degree. A round trip through
// ais.FieldLatLonFine loses at most one step (49.48 comes back as 49.479998333).
const quantStep = 1.0 / 600000

func posAt(t *testing.T, v *vessel, lat, lon float64) bool {
	t.Helper()
	return v.HasPos && absF(v.Lat-lat) < 2*quantStep && absF(v.Lon-lon) < 2*quantStep
}

func absF(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

func posReport(mmsi uint32, lat, lon float64) ais.Packet {
	return ais.PositionReport{Header: ais.Header{MessageID: 1, UserID: mmsi}, Valid: true,
		Latitude: ais.FieldLatLonFine(lat), Longitude: ais.FieldLatLonFine(lon),
		Cog: 360, Sog: 102.3, TrueHeading: 511, NavigationalStatus: 15}
}

// The implausibility check is not limited to UDP: the upstream aggregates carry bad positions too.
func TestImplausibleJumpFromAnySource(t *testing.T) {
	for i, src := range []string{"aishub", "aisstream", "kystverket"} {
		p := testPipeline(t)
		mmsi := uint32(257003000 + i)
		t0 := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
		p.ingestPacket(src, src, t0, t0, posReport(mmsi, 49.48, 0.13))

		before := p.stats.implausible.Load()
		ev := &Event{Time: t0.Add(3 * time.Second), Source: src, MMSI: mmsi, Type: "PositionReport",
			Packet: posReport(mmsi, -0.52, 0.13)} // 3,002 nm away
		p.updateVessel(ev)
		if !ev.Implausible {
			t.Errorf("%s: 3,000 nm in 3 s not flagged implausible", src)
		}
		if !posAt(t, p.vessels[mmsi], 49.48, 0.13) {
			t.Errorf("%s: implausible position folded into the cache: %+v", src, p.vessels[mmsi])
		}
		p.emit(ev) // emit counts it and withholds it from subscribers
		if p.stats.implausible.Load() != before+1 {
			t.Errorf("%s: implausible not counted", src)
		}
	}
}

func sarReport(mmsi uint32, lat, lon float64) ais.Packet {
	return ais.StandardSearchAndRescueAircraftReport{Header: ais.Header{MessageID: 9, UserID: mmsi}, Valid: true,
		Latitude: ais.FieldLatLonFine(lat), Longitude: ais.FieldLatLonFine(lon), Cog: 360, Sog: 1023}
}

// A SAR aircraft flies faster than any vessel. After a gap in its reports, the next one is a long way on: at 200 kn it
// is not a jump, and the track carries on from it. A teleport is still one.
func TestSARAircraftIsHeldToAnAircraftsSpeed(t *testing.T) {
	p := testPipeline(t)
	const mmsi = 111232031
	t0 := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	p.ingestPacket("udp", "udp", t0, t0, sarReport(mmsi, 53.3, -1.85))

	// 5 minutes on, 16.7 nm north: 200 kn
	ev := &Event{Time: t0.Add(5 * time.Minute), Source: "udp", MMSI: mmsi, Type: "StandardSearchAndRescueAircraftReport",
		Packet: sarReport(mmsi, 53.578, -1.85)}
	p.updateVessel(ev)
	if ev.Implausible {
		t.Fatal("a SAR aircraft at 200 kn flagged implausible")
	}
	if !posAt(t, p.vessels[mmsi], 53.578, -1.85) {
		t.Fatalf("aircraft position not taken: %+v", p.vessels[mmsi])
	}

	// 3 seconds on, 3,000 nm south: still a jump
	ev = &Event{Time: t0.Add(5*time.Minute + 3*time.Second), Source: "udp", MMSI: mmsi, Type: "StandardSearchAndRescueAircraftReport",
		Packet: sarReport(mmsi, 3.578, -1.85)}
	p.updateVessel(ev)
	if !ev.Implausible {
		t.Error("a SAR aircraft 3,000 nm in 3 s not flagged implausible")
	}

	// a vessel at the same 200 kn is still a jump
	p.ingestPacket("udp", "udp", t0, t0, posReport(232000001, 53.3, -1.85))
	ev = &Event{Time: t0.Add(5 * time.Minute), Source: "udp", MMSI: 232000001, Type: "PositionReport",
		Packet: posReport(232000001, 53.578, -1.85)}
	p.updateVessel(ev)
	if !ev.Implausible {
		t.Error("a vessel at 200 kn not flagged implausible")
	}
}

// A jump shorter than implausibleJumpNM is left alone however fast it implies: at second-level spacing two
// sources reporting the same vessel disagree by metres, and 100 m in 1 s already implies 117 kn.
func TestShortJumpNotImplausible(t *testing.T) {
	p := testPipeline(t)
	t0 := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	p.ingestPacket("kystverket", "kystverket", t0, t0, posReport(4242, 69.9, 20.1))
	ev := &Event{Time: t0.Add(time.Second), Source: "barentswatch", MMSI: 4242, Type: "PositionReport",
		Packet: posReport(4242, 69.909472, 20.163188)}
	p.updateVessel(ev)
	if ev.Implausible {
		t.Errorf("cross-source jitter of %.2f nm flagged implausible", nm(69.9, 20.1, 69.909472, 20.163188))
	}
}

// (0,0) is a GPS default, not a fix. It is a valid coordinate, so the 91/181 range test passes it.
func TestNullIslandIsNotAPosition(t *testing.T) {
	p := testPipeline(t)
	t0 := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)

	// a vessel already tracked keeps the position it had
	p.ingestPacket("aisstream", "aisstream", t0, t0, posReport(257000001, 49.48, 0.13))
	p.ingestPacket("aisstream", "aisstream", t0.Add(time.Minute), t0.Add(time.Minute), posReport(257000001, 0, 0))
	if !posAt(t, p.vessels[257000001], 49.48, 0.13) {
		t.Errorf("null island folded into the cache: %+v", p.vessels[257000001])
	}
	// a vessel seen only at (0,0) has no position at all, so it never reaches /v1/vessels
	p.ingestPacket("aishub", "aishub", t0, t0, posReport(257000002, 0, 0))
	if v := p.vessels[257000002]; v.HasPos {
		t.Errorf("vessel known only at (0,0) has a position: lat=%v lon=%v", v.Lat, v.Lon)
	}
	// the meridian and the equator on their own are ordinary water: Greenwich is on longitude 0
	p.ingestPacket("aishub", "aishub", t0, t0, posReport(257000003, 51.5, 0))
	if !posAt(t, p.vessels[257000003], 51.5, 0) {
		t.Errorf("Greenwich position rejected: %+v", p.vessels[257000003])
	}
}

func TestStaticParticulars(t *testing.T) {
	p := testPipeline(t)
	now := time.Now()
	p.ingestPacket("kystverket", "kystverket", now, now, ais.PositionReport{Header: ais.Header{MessageID: 1, UserID: 257000009}, Valid: true,
		NavigationalStatus: 0, Latitude: 60, Longitude: 5, Sog: 10, Cog: 90, TrueHeading: 511})
	p.ingestPacket("kystverket", "kystverket", now, now, ais.ShipStaticData{Header: ais.Header{MessageID: 5, UserID: 257000009}, Valid: true,
		Name: "STATIC STAR", Type: 70, ImoNumber: 9319466, CallSign: "LAJB7", Destination: "NOOSL",
		Eta: ais.FieldETA{Month: 9, Day: 19, Hour: 6, Minute: 0}, MaximumStaticDraught: 5.2,
		Dimension: ais.FieldDimension{A: 100, B: 50, C: 10, D: 12}})
	v := p.vessels[257000009]
	if v.IMO != 9319466 || v.CallSign != "LAJB7" || v.Destination != "NOOSL" || v.Draught != 5.2 || v.Length != 150 || v.Beam != 22 || v.ETA.Month != 9 {
		t.Fatalf("particulars not folded: %+v", v)
	}
	props := v.feature(257000009).Properties
	if props.Flag != "NO" || props.IMO != 9319466 || props.ETA != "09-19 06:00" || props.Length != 150 || props.Draught != 5.2 {
		t.Errorf("feature: %+v", props)
	}
	// an ETA without a time keeps the date; an ETA with no month is not folded over a known one
	p.ingestPacket("kystverket", "kystverket", now.Add(time.Second), now.Add(time.Second), ais.ShipStaticData{Header: ais.Header{MessageID: 5, UserID: 257000009}, Valid: true,
		Name: "STATIC STAR", Type: 70, Eta: ais.FieldETA{Month: 9, Day: 20, Hour: 24, Minute: 60}})
	if got := etaString(p.vessels[257000009].ETA); got != "09-20" {
		t.Errorf("date-only eta: %q", got)
	}
	p.ingestPacket("kystverket", "kystverket", now.Add(2*time.Second), now.Add(2*time.Second), ais.ShipStaticData{Header: ais.Header{MessageID: 5, UserID: 257000009}, Valid: true, Name: "STATIC STAR", Type: 70})
	if v := p.vessels[257000009]; v.ETA.Day != 20 || v.IMO != 9319466 || v.Destination != "NOOSL" {
		t.Errorf("empty static wiped particulars: %+v", v)
	}
	// a later message with a length but no beam keeps the beam, and the reverse keeps the length
	p.ingestPacket("kystverket", "kystverket", now.Add(3*time.Second), now.Add(3*time.Second), ais.ShipStaticData{Header: ais.Header{MessageID: 5, UserID: 257000009}, Valid: true,
		Name: "STATIC STAR", Type: 70, Dimension: ais.FieldDimension{A: 120, B: 40}})
	if v := p.vessels[257000009]; v.Length != 160 || v.Beam != 22 || v.Dim.A != 120 || v.Dim.B != 40 || v.Dim.C+v.Dim.D != 22 {
		t.Errorf("partial dimensions wiped a value: length %d beam %d dim %+v", v.Length, v.Beam, v.Dim)
	}
	p.ingestPacket("kystverket", "kystverket", now.Add(4*time.Second), now.Add(4*time.Second), ais.ShipStaticData{Header: ais.Header{MessageID: 5, UserID: 257000009}, Valid: true,
		Name: "STATIC STAR", Type: 70, Dimension: ais.FieldDimension{C: 11, D: 12}})
	if v := p.vessels[257000009]; v.Length != 160 || v.Beam != 23 || v.Dim != (ais.FieldDimension{A: 120, B: 40, C: 11, D: 12}) {
		t.Errorf("partial dimensions wiped a value: length %d beam %d dim %+v", v.Length, v.Beam, v.Dim)
	}
	// the feature carries the four offsets, a zero one included once its total is known
	p.ingestPacket("kystverket", "kystverket", now.Add(5*time.Second), now.Add(5*time.Second), ais.ShipStaticData{Header: ais.Header{MessageID: 5, UserID: 257000009}, Valid: true,
		Name: "STATIC STAR", Type: 70, Dimension: ais.FieldDimension{A: 0, B: 160}})
	b, _ := json.Marshal(p.vessels[257000009].feature(257000009).Properties)
	for _, want := range []string{`"to_bow":0`, `"to_stern":160`, `"to_port":11`, `"to_starboard":12`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("feature lacks %s: %s", want, b)
		}
	}
	// type 24 part B carries the call sign and dimensions of a class B vessel
	p.ingestPacket("kystverket", "kystverket", now, now, ais.StaticDataReport{Header: ais.Header{MessageID: 24, UserID: 257000010}, Valid: true, PartNumber: true,
		ReportB: ais.StaticDataReportB{Valid: true, ShipType: 36, CallSign: "LG1234", Dimension: ais.FieldDimension{A: 6, B: 6, C: 2, D: 2}}})
	if v := p.vessels[257000010]; v.CallSign != "LG1234" || v.Length != 12 || v.Beam != 4 || v.ShipType != 36 {
		t.Errorf("type 24 B: %+v", v)
	}
}

func TestFlagOf(t *testing.T) {
	for mmsi, want := range map[uint32]string{257000001: "NO", 230000001: "FI", 538005000: "MH", 366999999: "US", 992571234: "NO",
		825712345: "NO", 111257001: "NO", 2570001: "NO", 25700001: "NO", 243000001: "HU", 271000001: "TR", 218000001: "DE", 306000001: "CW", 501000001: "TF", 303000001: "US", 608000001: "SH", 970123456: "", 199000000: "", 900000000: ""} {
		if got := flagOf(mmsi); got != want {
			t.Errorf("flagOf(%d) = %q, want %q", mmsi, got, want)
		}
	}
}

func TestValidMMSI(t *testing.T) {
	for mmsi, want := range map[uint32]bool{
		// ships, coast stations, groups, SAR aircraft, handhelds, craft, aids to navigation, SART/MOB/EPIRB
		257000001: true, 2573104: true, 2190047: true, 25700001: true, 111257005: true, 825701381: true, 982570310: true,
		992576072: true, 970123456: true, 974018432: true,
		// unique numbers outside the M.585 formats name one transmitter, so they stay
		109080372: true, 199000000: true, 900000000: true,
		// the edges of the MID range in the zero-padded formats
		2_000_000: true, 7_999_999: true, 20_000_000: true, 79_999_999: true,
		1_999_999: false, 8_000_000: false, 19_999_999: false, 80_000_000: false, 99_999_999: false,
		// no room for a MID
		0: false, 1: false, 2: false, 1111: false, 3638: false, 1234567: false, 12345678: false,
		// defaults
		100_000_000: false, 111_111_111: false, 123_456_789: false, 555_555_555: false, 987_654_321: false, 999_999_999: false,
		// past nine digits, which the 30-bit field allows
		1_000_000_000: false, 1<<30 - 1: false,
	} {
		if got := validMMSI(mmsi); got != want {
			t.Errorf("validMMSI(%d) = %v, want %v", mmsi, got, want)
		}
	}
}

// A message under an MMSI many transmitters share is counted and kept out of the cache, the record, history,
// and the stream, while the vessels around it go on as before.
func TestInvalidMMSIStaysOffTheMap(t *testing.T) {
	p, written := recordingPipeline(t)
	st, err := openStore(filepath.Join(t.TempDir(), "aiscast.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.close() })
	if err := p.attachStore(st); err != nil {
		t.Fatal(err)
	}
	sub := p.subscribe()
	now := time.Now().Truncate(time.Second)
	for _, mmsi := range []uint32{0, 123456789, 1234567} {
		p.ingestPacket("aisstream", "aisstream", now, now, posReport(mmsi, 59.9, 10.7))
		p.ingestPacket("aisstream", "aisstream", now, now, shipStatic(mmsi, "DATAHUB"))
	}
	p.ingestPacket("kystverket", "kystverket", now, now, posReport(257000001, 59.9, 10.7))
	mustFlush(t, p)
	if got := p.stats.invalidMMSI.Load(); got != 6 {
		t.Errorf("invalid MMSI messages counted %d, want 6", got)
	}
	// They skip dedupe, so crediting them would let a station repeat one line into the feeder tier.
	for range 3 {
		p.ingestPacket("station:k", "station:k", now, now, posReport(0, 59.9, 10.7))
	}
	if got := p.stations.events24h([]string{"station:k"}, now); got != 0 {
		t.Errorf("a station is credited with %d messages under MMSI 0, want 0", got)
	}
	// AISHub repeats a row on every snapshot, and the cache that says whether it is news never holds these MMSIs,
	// so the decoder skips the rows rather than send the same one again each time.
	before := p.stats.invalidMMSI.Load()
	for range 2 {
		snap := `[[{"MMSI":123456789,"TIME":"` + fmt.Sprint(now.Add(-time.Minute).Unix()) + `","LONGITUDE":3022815,"LATITUDE":31476144}]]`
		if n, err := p.aishubSnapshot([]byte(snap), now); err != nil || n != 0 {
			t.Errorf("AISHub snapshot with a default MMSI: %d events, %v", n, err)
		}
	}
	if got := p.stats.invalidMMSI.Load(); got != before {
		t.Errorf("AISHub snapshot rows counted %d times", got-before)
	}
	if n := len(sub.ch); n != 1 {
		t.Errorf("%d events streamed, want only the valid vessel's", n)
	}
	if n := p.vesselCount(); n != 1 {
		t.Errorf("cache holds %d vessels, want 1", n)
	}
	for _, mmsi := range []uint32{0, 123456789, 1234567} {
		if _, ok, _ := st.get(mmsi); ok {
			t.Errorf("record has a row for %d", mmsi)
		}
	}
	for _, pt := range written() {
		if pt.mmsi != 257000001 {
			t.Errorf("history got a copy for %d", pt.mmsi)
		}
	}
}

// A UDP sender claiming a default MMSI as its own keeps its address, so senders sharing the default are not
// merged into one station.
func TestUDPSenderKeepsItsAddressForADefaultOwnShip(t *testing.T) {
	p := testPipeline(t)
	sub := p.subscribe()
	now := time.Now()
	p.Ingest(Reception{Source: "udp:boat", Station: "udp:boat", RecvTime: now, Body: ownSentence(p, posReport(123456789, 41.5, -70.6))})
	p.Ingest(Reception{Source: "udp:boat", Station: "udp:boat", RecvTime: now, Body: testSentence})
	ev := <-sub.ch
	if ev.Source != "udp:boat" || ev.Station != "udp:boat" {
		t.Errorf("relabeled by a default own-ship MMSI: source %q station %q", ev.Source, ev.Station)
	}
}

func TestDerivedKind(t *testing.T) {
	// The cases the web client's copy of the rule is tested against too.
	b, err := os.ReadFile("testdata/derived_kinds.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			MMSI         uint32
			Name         string
			ShipType     uint8
			Length, Beam uint16
			NavStatus    uint8
			Want         string
		}
	}
	if err := json.Unmarshal(b, &fixture); err != nil || len(fixture.Cases) == 0 {
		t.Fatalf("fixture: %v", err)
	}
	for _, c := range fixture.Cases {
		v := newVessel()
		v.Name, v.ShipType, v.Length, v.Beam, v.NavStatus = c.Name, c.ShipType, c.Length, c.Beam, c.NavStatus
		if got := derivedKind(c.MMSI, v); got != c.Want {
			t.Errorf("%d %q type %d %dx%d nav %d: %s, want %s", c.MMSI, c.Name, c.ShipType, c.Length, c.Beam, c.NavStatus, got, c.Want)
		}
	}
}

// netBuoyStatic is an HSD-NET buoy's static report as heard: its name and battery level, a 10 m square hull around
// the antenna, and no ship type.
func netBuoyStatic(mmsi uint32, name string) ais.Packet {
	return ais.ShipStaticData{Header: ais.Header{MessageID: 5, UserID: mmsi}, Valid: true, Name: name,
		Dimension: ais.FieldDimension{A: 5, B: 5, C: 5, D: 5}}
}

// A buoy is gear once its static data arrives, and shows no flag; a beacon is sar while it says AIS-SART active; a
// ship on a beacon's number stays a vessel; and a kind a message sets wins, so an aid stays aton when a feed rebuilds
// its report as a vessel's, in the cache, the record, and the lookup.
func TestKindFromWhatAStationSays(t *testing.T) {
	p := storePipeline(t)
	now := time.Now().Truncate(time.Second)
	// A row the record already holds as a vessel becomes gear, and loses its flag, when its static data arrives.
	if _, err := p.store.db.Exec(`INSERT INTO vessels (mmsi, name, kind, flag, seen, first_seen) VALUES (254301782, 'X', 'vessel', 'MC', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	p.ingestPacket("aishub", "aishub", now, now, posReport(254301782, 44.13, -125.03))
	mustFlush(t, p)
	if k := p.vessels[254301782].Kind; k != "vessel" {
		t.Errorf("a buoy before its static data is %q, want vessel", k)
	}
	p.ingestPacket("aishub", "aishub", now.Add(time.Second), now.Add(time.Second), netBuoyStatic(254301782, "HSD-NET-84%"))
	beacon := posReport(970123456, 59.9, 10.7).(ais.PositionReport)
	beacon.NavigationalStatus = 14
	p.ingestPacket("kystverket", "kystverket", now, now, beacon)
	p.ingestPacket("aishub", "aishub", now, now, posReport(972168869, 10.1, 107.2))
	p.ingestPacket("aishub", "aishub", now.Add(time.Second), now.Add(time.Second), shipStatic(972168869, "TRU0NG HUY A2"))
	p.ingestPacket("kystverket", "kystverket", now, now, posReport(979123456, 59.92, 10.72))
	p.ingestPacket("barentswatch", "barentswatch", now, now, ais.AidsToNavigationReport{Header: ais.Header{MessageID: 21, UserID: 992576072}, Valid: true,
		Type: 30, Name: "AQUACULTURE 1", Latitude: 59.91, Longitude: 10.71, Timestamp: 60})
	p.ingestPacket("aishub", "aishub", now.Add(time.Minute), now.Add(time.Minute), posReport(992576072, 59.91, 10.71))
	p.ingestPacket("aishub", "aishub", now.Add(time.Minute), now.Add(time.Minute), netBuoyStatic(992576072, "AQUACULTURE BUOY 1"))
	mustFlush(t, p)
	want := map[uint32]string{254301782: "gear", 970123456: "sar", 972168869: "vessel", 979123456: "gear", 992576072: "aton"}
	for m, k := range want {
		if got := p.vessels[m].Kind; got != k {
			t.Errorf("cache kind of %d = %q, want %q", m, got, k)
		}
		if rec, _, _ := p.store.get(m); rec.v.Kind != k {
			t.Errorf("record kind of %d = %q, want %q", m, rec.v.Kind, k)
		}
	}
	var flag string
	if err := p.store.db.QueryRow(`SELECT flag FROM vessels WHERE mmsi = 254301782`).Scan(&flag); err != nil || flag != "" {
		t.Errorf("gear's stored flag %q (%v), want none", flag, err)
	}
	if w := get(t, p, "/v1/vessels/254301782"); strings.Contains(w.Body.String(), `"flag"`) || !strings.Contains(w.Body.String(), `"kind":"gear"`) {
		t.Errorf("gear's lookup: %s", w.Body)
	}
	if r := mcpRow(254301782, p.vessels[254301782], now); r.Flag != "" {
		t.Errorf("gear's MCP row has flag %q", r.Flag)
	}
	if mcpMatch("", nil, "MC", 254301782, p.vessels[254301782]) {
		t.Error("gear matches a flag filter by the MID it picked")
	}
	if w := get(t, p, "/v1/vessels/992576072"); !strings.Contains(w.Body.String(), `"flag":"NO"`) {
		t.Errorf("the aid keeps its flag: %s", w.Body)
	}
	if w := get(t, p, "/v1/vessels?mmsi=970123456,254301782&kind=sar,gear"); !strings.Contains(w.Body.String(), "970123456") || !strings.Contains(w.Body.String(), "254301782") {
		t.Errorf("kind=sar,gear does not find the beacon and the buoy: %s", w.Body)
	}
	// The beacon number's next report says it is under way, no longer active: a vessel again, in the cache and the record.
	underWay := posReport(970123456, 59.9, 10.7).(ais.PositionReport)
	underWay.NavigationalStatus = 0
	p.ingestPacket("kystverket", "kystverket", now.Add(time.Minute), now.Add(time.Minute), underWay)
	mustFlush(t, p)
	if k := p.vessels[970123456].Kind; k != "vessel" {
		t.Errorf("the beacon number after an ordinary report: cache %q, want vessel", k)
	}
	if rec, _, _ := p.store.get(970123456); rec.v.Kind != "vessel" {
		t.Errorf("the beacon number after an ordinary report: record %q, want vessel", rec.v.Kind)
	}
	// Back after the cache forgot it, the aid's first report a rebuilt one with a buoy's name: the cache takes it for
	// gear, the record keeps the aid and its flag, and its lookup answers aton.
	forget(p)
	later := now.Add(time.Hour)
	p.ingestPacket("aishub", "aishub", later, later, netBuoyStatic(992576072, "AQUACULTURE BUOY 1"))
	mustFlush(t, p)
	if err := p.store.db.QueryRow(`SELECT kind || ' ' || flag FROM vessels WHERE mmsi = 992576072`).Scan(&flag); err != nil || flag != "aton NO" {
		t.Errorf("the aid's record after a rebuilt report = %q (%v), want aton NO", flag, err)
	}
	if w := get(t, p, "/v1/vessels/992576072"); !strings.Contains(w.Body.String(), `"kind":"aton"`) {
		t.Errorf("the aid's lookup: %s", w.Body)
	}
	// The buoy back after the sweep, its position before its static data: the cache does not know it yet, and the row
	// keeps gear and no flag.
	p.ingestPacket("aishub", "aishub", later, later, posReport(254301782, 44.13, -125.03))
	mustFlush(t, p)
	if err := p.store.db.QueryRow(`SELECT kind || ' ' || flag FROM vessels WHERE mmsi = 254301782`).Scan(&flag); err != nil || flag != "gear " {
		t.Errorf("the buoy's row after a position report = %q (%v), want gear and no flag", flag, err)
	}
}

// Gear's MMSI is whatever its maker or owner chose, so no register's facts are served for it: here a buoy on a
// Canadian number that ISED once answered for.
func TestGearHasNoRegisterFacts(t *testing.T) {
	p := storePipeline(t)
	now := time.Now().Truncate(time.Second)
	if _, err := p.store.db.Exec(`INSERT INTO ised (mmsi, name, callsign, checked_at) VALUES (316123456, 'ATLANTIC STAR', 'CFA1234', 1)`); err != nil {
		t.Fatal(err)
	}
	p.ingestPacket("aishub", "aishub", now, now, posReport(316123456, 44.6, -63.5))
	p.ingestPacket("aishub", "aishub", now.Add(time.Second), now.Add(time.Second), netBuoyStatic(316123456, "HSD-NET-71%"))
	mustFlush(t, p)
	if w := get(t, p, "/v1/vessels/316123456"); !strings.Contains(w.Body.String(), `"kind":"gear"`) || strings.Contains(w.Body.String(), "ATLANTIC STAR") {
		t.Errorf("gear's lookup carries a register's facts: %s", w.Body)
	}
}

// A UTC and date response (type 11) is a ship answering a coast station's interrogation: go-ais decodes it as a
// base station report, but it leaves the ship a vessel, with the speed, course, and heading its position reports gave.
func TestAUTCResponseLeavesAShipAVessel(t *testing.T) {
	p := storePipeline(t)
	now := time.Now().Truncate(time.Second)
	pos := posReport(636017577, 38.46903, 15.76283).(ais.PositionReport)
	pos.Sog, pos.Cog, pos.TrueHeading, pos.NavigationalStatus = 14.2, 187.5, 188, 0
	p.ingestPacket("kystverket", "kystverket", now, now, pos)
	utc := now.Add(4 * time.Second).UTC()
	p.ingestPacket("kystverket", "kystverket", utc, utc, ais.BaseStationReport{Header: ais.Header{MessageID: 11, UserID: 636017577}, Valid: true,
		UtcYear: uint16(utc.Year()), UtcMonth: uint8(utc.Month()), UtcDay: uint8(utc.Day()), UtcHour: uint8(utc.Hour()),
		UtcMinute: uint8(utc.Minute()), UtcSecond: uint8(utc.Second()), Latitude: 38.46902, Longitude: 15.76283})
	mustFlush(t, p)
	v := p.vessels[636017577]
	if v.Kind != "vessel" {
		t.Errorf("cache kind = %q, want vessel", v.Kind)
	}
	if rec, _, _ := p.store.get(636017577); rec.v.Kind != "vessel" {
		t.Errorf("record kind = %q, want vessel", rec.v.Kind)
	}
	if v.Sog != 14.2 || v.Cog != 187.5 || v.Heading != 188 || v.NavStatus != 0 {
		t.Errorf("motion after the UTC response: sog %v cog %v heading %d status %d, want the position report's",
			v.Sog, v.Cog, v.Heading, v.NavStatus)
	}
	if v.lastPos == nil || v.lastPos.Type != "PositionReport" {
		t.Errorf("a snapshot replays %v, want the position report", v.lastPos)
	}
}

// A base station report (type 4) fills one slot, 168 bits, and carries the station's UTC clock. A longer one is two
// messages run together or a corrupt reception, and one dated thousands of years off is garbage; either would make a
// random MMSI a base station at a random place, so neither reaches the cache. A coast station's report still does.
func TestACorruptBaseReportIsDropped(t *testing.T) {
	p := storePipeline(t)
	now := time.Now().Truncate(time.Second).UTC()
	report := func(mmsi uint32, year uint16) ais.BaseStationReport {
		return ais.BaseStationReport{Header: ais.Header{MessageID: 4, UserID: mmsi}, Valid: true,
			UtcYear: year, UtcMonth: uint8(now.Month()), UtcDay: uint8(now.Day()), UtcHour: uint8(now.Hour()),
			UtcMinute: uint8(now.Minute()), UtcSecond: uint8(now.Second()), Latitude: 44.4, Longitude: 8.9}
	}
	ingest := func(line string) {
		p.ingestLine(Reception{Source: "station:test", Station: "station:test", RecvTime: now, Body: line})
	}
	sentence := func(fields string) string {
		var sum byte
		for i := 0; i < len(fields); i++ {
			sum ^= fields[i]
		}
		return fmt.Sprintf("!%s*%02X", fields, sum)
	}
	// The receiver's two sentences: a type 4 and the 180 bits after it.
	armored := strings.Split(p.encoder.EncodeSentence(aisnmeaPacket('A', append(p.codec.EncodePacket(report(372901920, uint16(now.Year()))),
		make([]byte, 180)...)))[0], ",")[5]
	ingest(sentence("AIVDM,2,1,3,A," + armored[:30] + ",0"))
	ingest(sentence("AIVDM,2,2,3,A," + armored[30:] + ",0"))
	p.ingestPacket("aisstream", "aisstream", now, now, report(269600056, 8211))
	ingest(p.encoder.EncodeSentence(aisnmeaPacket('A', p.codec.EncodePacket(report(2573104, uint16(now.Year())))))[0])
	mustFlush(t, p)
	for _, m := range []uint32{372901920, 269600056} {
		if v := p.vessels[m]; v != nil {
			t.Errorf("a corrupt base station report made %d a %s", m, v.Kind)
		}
		if _, ok, _ := p.store.get(m); ok {
			t.Errorf("a corrupt base station report gave %d a record row", m)
		}
	}
	if v := p.vessels[2573104]; v == nil || v.Kind != "base" || !v.HasPos {
		t.Errorf("a coast station's report: %+v, want a base station with a position", v)
	}
}

// A class B yacht sends its name in part A of message 24 and its ship type in part B. A buoy-like name with no type
// yet reads as gear; the type that follows makes it a vessel again, flag and all.
func TestAShipTypeUndoesGear(t *testing.T) {
	p := storePipeline(t)
	now := time.Now().Truncate(time.Second)
	partA := ais.StaticDataReport{Header: ais.Header{MessageID: 24, UserID: 368472570}, Valid: true,
		ReportA: ais.StaticDataReportA{Valid: true, Name: "BUOY TIME"}}
	partB := ais.StaticDataReport{Header: ais.Header{MessageID: 24, UserID: 368472570}, Valid: true, PartNumber: true,
		ReportB: ais.StaticDataReportB{Valid: true, ShipType: 37, CallSign: "WDK1234"}}
	p.ingestPacket("aisstream", "aisstream", now, now, partA)
	mustFlush(t, p)
	if k := p.vessels[368472570].Kind; k != "gear" {
		t.Fatalf("after part A: %q, want gear", k)
	}
	p.ingestPacket("aisstream", "aisstream", now.Add(time.Second), now.Add(time.Second), partB)
	mustFlush(t, p)
	var row string
	if err := p.store.db.QueryRow(`SELECT kind || ' ' || flag FROM vessels WHERE mmsi = 368472570`).Scan(&row); err != nil || row != "vessel US" {
		t.Errorf("after part B the row is %q (%v), want vessel US", row, err)
	}
	if k := p.vessels[368472570].Kind; k != "vessel" {
		t.Errorf("after part B the cache says %q, want vessel", k)
	}
}

// A snapshot rebuilds a station as the report it sends: gear and beacons send a vessel's, and a SAR aircraft and an
// aid their own.
func TestSnapshotRebuildsTheReportTheStationSends(t *testing.T) {
	for _, c := range []struct {
		mmsi uint32
		kind string
		want string
	}{
		{970123456, "sar", "PositionReport"},
		{111257005, "sar", "StandardSearchAndRescueAircraftReport"},
		{994123456, "gear", "PositionReport"},
		{992576072, "aton", "AidsToNavigationReport"},
		{2573104, "base", "BaseStationReport"},
	} {
		v := newVessel()
		v.Kind, v.HasPos, v.Lat, v.Lon, v.PosAt = c.kind, true, 59.9, 10.7, time.Now()
		if got := v.synthPos(c.mmsi).Type; got != c.want {
			t.Errorf("%d %s rebuilt as %s, want %s", c.mmsi, c.kind, got, c.want)
		}
	}
}

// Gear drifts with the nets it marks, so it ages out of an area like a vessel, its speed known or not; an aid stays.
func TestGearAgesOutLikeAVessel(t *testing.T) {
	p := storePipeline(t)
	at := time.Now().Add(-5 * time.Hour).Truncate(time.Second)
	drifting := posReport(979123456, 59.9, 10.7).(ais.PositionReport)
	drifting.Sog = 2.5
	p.ingestPacket("kystverket", "kystverket", at, at, drifting)
	p.ingestPacket("kystverket", "kystverket", at, at, posReport(979123457, 59.92, 10.72)) // speed not available
	p.ingestPacket("kystverket", "kystverket", at, at, ais.AidsToNavigationReport{Header: ais.Header{MessageID: 21, UserID: 992576072}, Valid: true,
		Type: 30, Name: "AQUACULTURE 1", Latitude: 59.91, Longitude: 10.71, Timestamp: 60})
	mustFlush(t, p)
	forget(p)
	if got := ids(getFC(t, p, "/v1/vessels?bbox=59,10,60,11")); len(got) != 1 || got[0] != 992576072 {
		t.Errorf("an area five hours on holds %v, want only the aid", got)
	}
}

func TestMCPNamesGearsTypeAsAShipType(t *testing.T) {
	now := time.Now()
	buoy := newVessel()
	buoy.Kind, buoy.ShipType = "gear", 30
	if got := mcpRow(994123456, buoy, now).TypeName; got != shipTypeName(30) {
		t.Errorf("gear type named %q, want %q", got, shipTypeName(30))
	}
	aid := newVessel()
	aid.Kind, aid.ShipType = "aton", 30
	if got := mcpRow(992576072, aid, now).TypeName; got != atonTypeName(30) {
		t.Errorf("aid type named %q, want %q", got, atonTypeName(30))
	}
}

// Gear has no hull and no way it points: its lookup, MCP row, and tile serve no size and no heading, even one in range,
// and its tile no angle to turn an arrow by. A heading out of range, as HSD-NET buoys send 456, is served for no station.
func TestGearServesNoHull(t *testing.T) {
	p := storePipeline(t)
	now := time.Now().Truncate(time.Second)
	buoy := posReport(233510227, 44.13, -125.03).(ais.PositionReport)
	buoy.Cog, buoy.Sog, buoy.TrueHeading = 245.3, 0.1, 120 // in range, and still no way a buoy points
	p.ingestPacket("aishub", "aishub", now, now, buoy)
	p.ingestPacket("aishub", "aishub", now.Add(time.Second), now.Add(time.Second), netBuoyStatic(233510227, "HSD-NET-88%"))
	ship := posReport(257000001, 44.14, -125.02).(ais.PositionReport)
	ship.TrueHeading = 456
	p.ingestPacket("kystverket", "kystverket", now, now, ship)
	mustFlush(t, p)

	body := get(t, p, "/v1/vessels/233510227").Body.String()
	for _, field := range []string{`"length"`, `"beam"`, `"to_bow"`, `"to_port"`, `"draught"`, `"heading"`} {
		if strings.Contains(body, field) {
			t.Errorf("gear's lookup serves %s: %s", field, body)
		}
	}
	if !strings.Contains(body, `"kind":"gear"`) || !strings.Contains(body, `"cog"`) {
		t.Errorf("gear's lookup: %s", body)
	}
	if r := mcpRow(233510227, p.vessels[233510227], now); r.Length != nil || r.Beam != nil || r.Heading != nil {
		t.Errorf("gear's MCP row serves a size or heading: %+v", r)
	}
	if body := get(t, p, "/v1/vessels/257000001").Body.String(); strings.Contains(body, `"heading"`) {
		t.Errorf("a heading of 456 is served: %s", body)
	}
	x, y := tileOf(44.13, -125.03, 10)
	fs := decodeTile(t, get(t, p, fmt.Sprintf("/v1/vessels/tiles/10/%d/%d", x, y)).Body.Bytes())
	f, ok := fs[233510227]
	if !ok {
		t.Fatalf("the buoy is not on its tile: %v", fs)
	}
	for _, prop := range []string{"length", "beam", "to_bow", "to_port", "heading", "hdg"} {
		if _, has := f.props[prop]; has {
			t.Errorf("gear's tile carries %s: %v", prop, f.props)
		}
	}
	if s, ok := fs[257000001]; !ok || s.props["heading"] != nil {
		t.Errorf("the ship's tile: %v", s.props)
	}
}

// A buoy back after the sweep or a restart is gear from its first position report, as the record knows it, not a
// vessel with an arrow until its static data comes again.
func TestReturningGearKeepsItsKind(t *testing.T) {
	p := storePipeline(t)
	now := time.Now().Truncate(time.Second)
	p.ingestPacket("aishub", "aishub", now, now, posReport(233510227, 44.13, -125.03))
	p.ingestPacket("aishub", "aishub", now.Add(time.Second), now.Add(time.Second), netBuoyStatic(233510227, "HSD-NET-88%"))
	mustFlush(t, p)
	p.vmu.Lock()
	delete(p.vessels, 233510227)
	p.vmu.Unlock()

	later := now.Add(time.Hour)
	buoy := posReport(233510227, 44.13, -125.03).(ais.PositionReport)
	buoy.Cog, buoy.Sog = 245.3, 0.1
	p.ingestPacket("aishub", "aishub", later, later, buoy)
	mustFlush(t, p)
	if k := p.vessels[233510227].Kind; k != "gear" {
		t.Errorf("the returning buoy is %q, want gear", k)
	}
	x, y := tileOf(44.13, -125.03, 10)
	if f := decodeTile(t, get(t, p, fmt.Sprintf("/v1/vessels/tiles/10/%d/%d", x, y)).Body.Bytes())[233510227]; f.props["kind"] != "gear" || f.props["hdg"] != nil {
		t.Errorf("the returning buoy's tile feature: %v", f.props)
	}
}

// Reports stamped under a second apart are still judged: stations that hear one vessel deliver its reports that
// close all day, and a far position in that second is a jump at any speed.
func TestAJumpWithinTheSameSecondIsImplausible(t *testing.T) {
	p := testPipeline(t)
	const mmsi = 257003100
	t0 := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	fold := func(at time.Duration, lat, lon float64) *Event {
		ev := &Event{Time: t0.Add(at), Source: "station:a", Station: "station:a", MMSI: mmsi, Type: "PositionReport", Packet: posReport(mmsi, lat, lon)}
		p.updateVessel(ev)
		return ev
	}
	fold(0, -33.863, 151.196)
	if ev := fold(300*time.Millisecond, -33.863, 163.838); !ev.Implausible {
		t.Error("630 nm in 0.3 s was folded")
	}
	if ev := fold(600*time.Millisecond, -33.864, 151.197); ev.Implausible {
		t.Error("a report metres away in the same second was flagged")
	}
	if !posAt(t, p.vessels[mmsi], -33.864, 151.197) {
		t.Errorf("the vessel is at %+v", p.vessels[mmsi])
	}
}

// The late-report test and the archive loader's hold under a second apart to the fold's rule.
func TestEveryJumpTestCountsUnderASecondAsASecond(t *testing.T) {
	t0 := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	v := newVessel()
	v.Lat, v.Lon, v.HasPos, v.PosAt = -33.863, 151.196, true, t0
	at := func(d time.Duration, lat, lon float64) trackPoint {
		return trackPoint{ts: t0.Add(d), lat6: int32(math.Round(lat * 600000)), lon6: int32(math.Round(lon * 600000))}
	}
	row := func(d time.Duration, lat, lon float64) archiveRow {
		pt := at(d, lat, lon)
		return archiveRow{ts: pt.ts, lat6: pt.lat6, lon6: pt.lon6}
	}
	for _, d := range []time.Duration{-300 * time.Millisecond, 0, 300 * time.Millisecond} {
		if !v.jumps(at(d, -33.863, 163.838)) {
			t.Errorf("a late report 630 nm away, %v from the position, is not a jump", d)
		}
		if v.jumps(at(d, -33.9, 151.25)) {
			t.Errorf("a late report 3 nm away, %v from the position, is a jump", d)
		}
		if !historyJumps(row(0, -33.863, 151.196), row(d, -33.863, 163.838)) {
			t.Errorf("archive rows 630 nm and %v apart are not a jump", d)
		}
	}
}

// The box the fold checks before the distance never hides a jump: its far corner on the equator, where a degree
// of longitude is longest, is within implausibleJumpNM.
func TestTheJumpBoxHoldsNoJump(t *testing.T) {
	if jumped(0, 0, jumpBoxDeg, jumpBoxDeg, 0) {
		t.Errorf("the corner of the box is %.4f nm away, over the %v nm floor", nm(0, 0, jumpBoxDeg, jumpBoxDeg), implausibleJumpNM)
	}
}

// longRange is a long-range report (type 27) at whole tenths of a minute.
func longRange(mmsi uint32, lat10, lon10 int) ais.Packet {
	return ais.LongRangeAisBroadcastMessage{Header: ais.Header{MessageID: 27, UserID: mmsi}, Valid: true,
		Latitude: ais.FieldLatLonCoarse(float64(lat10) / 600), Longitude: ais.FieldLatLonCoarse(float64(lon10) / 600),
		Cog: 511, Sog: 63, NavigationalStatus: 15}
}

// A vessel first heard by a long-range report with a wrong longitude, as some transponders send in every one, is
// not held there: the first ordinary report takes it, and from then on the long-range ones are dropped.
func TestAFinerReportIsNotHeldByALongRangePosition(t *testing.T) {
	p := testPipeline(t)
	p.attachClickHouse(&chStore{w: &fakeCH{}})
	const mmsi = 503150060
	t0 := time.Now().Add(-time.Hour).Truncate(time.Second)
	sub := p.subscribe()
	at := func(d time.Duration, pkt ais.Packet) bool {
		before := p.stats.implausible.Load()
		p.ingestPacket("station:a", "station:a", t0.Add(d), t0.Add(d), pkt)
		return p.stats.implausible.Load() != before
	}
	stuck := longRange(mmsi, -20318, 98303) // 33°51.8'S 163°50.3'E, from a vessel at 151°11.8'E
	if at(0, stuck) || at(3*time.Minute, longRange(mmsi, -20319, 98303)) {
		t.Fatal("the long-range reports that place the vessel were flagged")
	}
	if at(3*time.Minute+10*time.Second, posReport(mmsi, -33.8631, 151.1962)) {
		t.Error("a finer report was flagged against a long-range position 630 nm away")
	}
	if v := p.vessels[mmsi]; !posAt(t, v, -33.8631, 151.1962) {
		t.Errorf("the finer report did not take the vessel: %+v", v)
	}
	if at(6*time.Minute, longRange(mmsi, -20317, 98303)) || p.stats.longRangeYielded.Load() != 1 {
		t.Error("the next long-range report was not dropped")
	}
	if !at(6*time.Minute+10*time.Second, posReport(mmsi, 20.0001, 151.1962)) {
		t.Error("a finer report far from a finer position was not flagged")
	}
	if v := p.vessels[mmsi]; !posAt(t, v, -33.8631, 151.1962) {
		t.Errorf("the vessel moved: %+v", v)
	}
	if q := queued(p, mmsi); len(q) != 4 || q[2].implausible || !q[3].implausible {
		t.Errorf("queued %+v", q)
	}
	if len(sub.ch) != 3 {
		t.Errorf("%d events reached the subscriber, want the 3 that were not jumps", len(sub.ch))
	}
}

// A long-range report of a vessel with an ordinary position newer than vesselTTL is dropped, and every copy with it:
// it writes no row, reaches no subscriber, and leaves the vessel as it was, so the next ordinary report is tested
// against the ordinary one. Once that position is vesselTTL old, a long-range report takes the vessel, however far.
func TestALongRangeReportYieldsToAnOrdinaryPosition(t *testing.T) {
	p := testPipeline(t)
	p.attachClickHouse(&chStore{w: &fakeCH{}})
	const mmsi = 257003200
	t0 := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	at := func(station string, d time.Duration, pkt ais.Packet) bool {
		before := p.stats.implausible.Load()
		p.ingestPacket(station, station, t0.Add(d), t0.Add(d), pkt)
		return p.stats.implausible.Load() != before
	}
	at("station:a", 0, posReport(mmsi, -33.8631, 151.1962))
	sub := p.subscribe()
	near := longRange(mmsi, -20318, 90718) // 33°51.8'S 151°11.8'E, 150 m off
	at("station:a", time.Minute, near)
	at("station:b", time.Minute+time.Second, near)                 // a copy
	at("station:a", 2*time.Minute, longRange(mmsi, -20318, 98303)) // and one 630 nm off
	v := p.vessels[mmsi]
	if !posAt(t, v, -33.8631, 151.1962) || !v.PosAt.Equal(t0) || !v.Seen.Equal(t0) || v.long {
		t.Errorf("a long-range report touched the vessel: %+v", v)
	}
	if q := queued(p, mmsi); len(q) != 1 || len(sub.ch) != 0 || p.stats.longRangeYielded.Load() != 3 || p.stats.implausible.Load() != 0 {
		t.Errorf("%d rows, %d events, %d yielded, %d implausible", len(q), len(sub.ch), p.stats.longRangeYielded.Load(), p.stats.implausible.Load())
	}
	if !at("station:a", 2*time.Minute+10*time.Second, posReport(mmsi, 20.0001, 151.1962)) {
		t.Error("an ordinary report after the long-range ones was not tested against the ordinary position")
	}
	// A static report keeps the vessel in the cache past the sweep, with its ordinary position ageing.
	static := ais.ShipStaticData{Header: ais.Header{MessageID: 5, UserID: mmsi}, Valid: true, Name: "MOORED"}
	at("station:a", vesselTTL-10*time.Minute, static)
	at("station:a", vesselTTL-time.Second, longRange(mmsi, -20400, 98303))
	if v := p.vessels[mmsi]; v == nil || !posAt(t, v, -33.8631, 151.1962) || p.stats.longRangeYielded.Load() != 4 {
		t.Fatalf("a long-range report a second inside %v was not dropped: %+v", vesselTTL, v)
	}
	if at("station:a", vesselTTL, longRange(mmsi, -20400, 98303)) || !posAt(t, p.vessels[mmsi], -34.0, 98303.0/600) || !p.vessels[mmsi].long {
		t.Errorf("a long-range report %v after the ordinary one did not take the vessel: %+v", vesselTTL, p.vessels[mmsi])
	}
	if p.vessels[mmsi].Name != "MOORED" {
		t.Error("the vessel was swept, so the report was only its first")
	}
}

// The fold marks what it queues, so a late ordinary report near the ordinary position is kept though a wrong
// long-range position is nearer it in time.
func TestALateOrdinaryReportPassesAWrongLongRangePosition(t *testing.T) {
	p := testPipeline(t)
	p.attachClickHouse(&chStore{w: &fakeCH{}})
	const mmsi = 503150060
	t0 := time.Now().Add(-time.Hour).Truncate(time.Second)
	p.ingestPacket("station:a", "station:a", t0, t0, longRange(mmsi, -20318, 98303))
	p.ingestPacket("station:a", "station:a", t0.Add(3*time.Minute), t0.Add(3*time.Minute), posReport(mmsi, -33.8631, 151.1962))
	p.ingestPacket("barentswatch", "barentswatch", t0.Add(time.Minute), t0.Add(4*time.Minute), posReport(mmsi, -33.8641, 151.1972))
	q := queued(p, mmsi)
	if len(q) != 3 || !q[0].long || q[1].long || !q[2].stale || q[2].implausible {
		t.Errorf("queued %+v", q)
	}
}

// A position restored without its kind is taken for a long-range report's when it is on whole tenths of a minute.
func TestARestoredPositionOnTheGridIsLongRange(t *testing.T) {
	p := storePipeline(t)
	now := time.Now().Truncate(time.Second)
	p.ingestPacket("station:a", "station:a", now.Add(-20*time.Second), now.Add(-20*time.Second), longRange(257000003, 35400, 6360))
	p.ingestPacket("station:a", "station:a", now.Add(-10*time.Second), now.Add(-10*time.Second), posReport(257000004, 59.5001, 10.6001))
	mustFlush(t, p)
	next := restartedPipeline(t, p)
	next.vmu.RLock()
	defer next.vmu.RUnlock()
	if a, b := next.vessels[257000003], next.vessels[257000004]; a == nil || b == nil || !a.long || b.long {
		t.Errorf("restored %+v and %+v", a, b)
	}
}

// A late report is tested against the vessel's positions of its own kind: a true ordinary report stamped before the
// vessel's newest is not a jump from a long-range position that was wrong.
func TestALateReportIsTestedAgainstItsOwnKind(t *testing.T) {
	t0 := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	pt := func(d time.Duration, lat, lon float64, long bool) trackPoint {
		return trackPoint{ts: t0.Add(d), lat6: int32(math.Round(lat * 600000)), lon6: int32(math.Round(lon * 600000)), long: long}
	}
	v := newVessel()
	v.remember(pt(0, -20318.0/600, 98303.0/600, true))
	v.Lat, v.Lon, v.HasPos, v.PosAt = -33.8631, 151.1962, true, t0.Add(3*time.Minute)
	if v.jumps(pt(time.Minute, -33.8632, 151.1963, false)) {
		t.Error("an ordinary late report was a jump from a long-range position")
	}
	if !v.jumps(pt(time.Minute, 20.0001, 151.1962, false)) {
		t.Error("an ordinary late report 3,000 nm from the ordinary position was not a jump")
	}
	if !v.jumps(pt(time.Minute, -20318.0/600, 90718.0/600, true)) {
		t.Error("a long-range late report 630 nm from the long-range position was not a jump")
	}
}

func TestCoarsePos(t *testing.T) {
	for _, c := range []struct {
		lat, lon float64
		want     bool
	}{
		{-20318.0 / 600, 98303.0 / 600, true}, {58.016667, 7.501667, true}, {-33.8631, 151.1962, false},
		{-20318.0 / 600, 151.1962, false}, {-33.8631, 98303.0 / 600, false},
	} {
		if got := coarsePos(c.lat, c.lon); got != c.want {
			t.Errorf("coarsePos(%v, %v) = %v", c.lat, c.lon, got)
		}
	}
}

func TestFoldTakesTheENI(t *testing.T) {
	m := inlandFixture(t)
	u, hasPos, isStatic := foldOf(m)
	if u.ENI != "02103547" || hasPos || isStatic {
		t.Errorf("ENI %q, hasPos %v, isStatic %v", u.ENI, hasPos, isStatic)
	}
	bad := m
	bad.BinaryData = append([]byte(nil), m.BinaryData...)
	bad.BinaryData[0] ^= 0xff // the first character of the ENI
	if u, _, _ := foldOf(bad); u.ENI != "" {
		t.Errorf("an invalid ENI folded %q", u.ENI)
	}
	if u, hasPos, isStatic := foldOf(oversizedInlandFixture(t)); u.ENI != "" || hasPos || isStatic {
		t.Errorf("the 368-bit corpus message folded %+v", u)
	}
	addressed := ais.AddressedBinaryMessage{Header: ais.Header{MessageID: 6, UserID: 244650946}, Valid: true,
		ApplicationID: m.ApplicationID, BinaryData: m.BinaryData}
	if u, hasPos, isStatic := foldOf(addressed); u.ENI != "" || hasPos || isStatic {
		t.Errorf("a message 6 folded %+v", u)
	}
}

func TestENISurvivesAMessageWithoutOne(t *testing.T) {
	p := testPipeline(t)
	now := time.Now().Truncate(time.Second)
	p.ingestPacket("kystverket", "kystverket", now, now, inlandFixture(t))
	p.ingestPacket("kystverket", "kystverket", now.Add(time.Second), now.Add(time.Second), posReport(244650946, 51.9, 4.4))
	p.vmu.RLock()
	v := p.vessels[244650946]
	p.vmu.RUnlock()
	if v == nil || v.ENI != "02103547" {
		t.Fatalf("cached vessel %+v", v)
	}
	feat := v.feature(244650946)
	if feat.Properties.ENI != "02103547" {
		t.Errorf("feature ENI %q", feat.Properties.ENI)
	}
	if b, _ := json.Marshal(feat.Properties); !strings.Contains(string(b), `"eni":"02103547"`) {
		t.Errorf("served %s", b)
	}
	none := newVessel()
	none.Seen = now
	if b, _ := json.Marshal(none.feature(244650947).Properties); strings.Contains(string(b), `"eni"`) {
		t.Errorf("a vessel without an ENI served %s", b)
	}
}
