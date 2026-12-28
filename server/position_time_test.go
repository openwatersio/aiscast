package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/BertoldVdb/go-ais"
)

// staticAfterPosition puts a vessel at 59.9, 10.7 posAge ago and has its static data arrive staticAge ago, from
// another source, as a satellite feed's does where no receiver hears its positions.
func staticAfterPosition(p *Pipeline, mmsi uint32, posAge, staticAge time.Duration, sog float64) (posAt, seen time.Time) {
	now := time.Now().Truncate(time.Second)
	posAt, seen = now.Add(-posAge), now.Add(-staticAge)
	p.ingestPacket("aishub", "aishub", posAt, posAt, ais.PositionReport{Header: ais.Header{MessageID: 1, UserID: mmsi}, Valid: true,
		Latitude: 59.9, Longitude: 10.7, Sog: ais.Field10(sog), Cog: 90, TrueHeading: 511})
	p.flushStore() // as the once-a-second writer would, before the static's arrival can sweep the position from the cache
	p.ingestPacket("barentswatch", "barentswatch/satellite", seen, seen, shipStatic(mmsi, fmt.Sprintf("LATE STATIC %d", mmsi%10)))
	return posAt, seen
}

// A static message that arrives long after the last position moves seen and leaves position_at.
func TestOldPositionKeepsItsTime(t *testing.T) {
	const mmsi = 257000001
	for name, staticAge := range map[string]time.Duration{"from the cache": time.Minute, "from the record": 3 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			p := storePipeline(t)
			posAt, seen := staticAfterPosition(p, mmsi, 20*24*time.Hour, staticAge, 0)
			mustFlush(t, p)
			if staticAge > vesselTTL {
				forget(p)
			}
			check := func(where, gotPos, gotSeen string) {
				t.Helper()
				if gotPos != posAt.UTC().Format(time.RFC3339) || gotSeen != seen.UTC().Format(time.RFC3339) {
					t.Errorf("%s: position_at %q seen %q, want %v and %v", where, gotPos, gotSeen, posAt.UTC(), seen.UTC())
				}
			}
			type feature struct {
				Properties struct {
					PositionAt string `json:"position_at"`
					Seen       string `json:"seen"`
				} `json:"properties"`
			}
			for _, target := range []string{"/v1/vessels?mmsi=257000001", "/v1/vessels?q=late", "/v1/vessels?bbox=59,10,60,11&max_age=all"} {
				var fc struct{ Features []feature }
				json.Unmarshal(get(t, p, target).Body.Bytes(), &fc)
				if len(fc.Features) != 1 {
					t.Fatalf("%s: %d features", target, len(fc.Features))
				}
				check(target, fc.Features[0].Properties.PositionAt, fc.Features[0].Properties.Seen)
			}
			var f feature
			json.Unmarshal(get(t, p, "/v1/vessels/257000001").Body.Bytes(), &f)
			check("/v1/vessels/257000001", f.Properties.PositionAt, f.Properties.Seen)

			var out mcpVessels
			if msg := mcpCall(t, mcpClient(t, p), "get_vessels", map[string]any{"mmsi": []int{mmsi}}, &out); msg != "" || len(out.Vessels) != 1 {
				t.Fatalf("get_vessels: %q %+v", msg, out)
			}
			row := out.Vessels[0]
			check("get_vessels", row.PositionAt, row.Seen)
			if row.PositionAgeS == nil || *row.PositionAgeS < 20*24*3600 || row.AgeS > int64(staticAge.Seconds())+60 {
				t.Errorf("get_vessels ages: position %v, seen %d", row.PositionAgeS, row.AgeS)
			}

			x, y := tileOf(59.9, 10.7, 10)
			w := httptest.NewRecorder()
			httpHandler(p).ServeHTTP(w, httptest.NewRequest("GET", fmt.Sprintf("/v1/vessels/tiles/10/%d/%d?max_age=all", x, y), nil))
			tile, ok := decodeTile(t, w.Body.Bytes())[mmsi]
			if !ok {
				t.Fatal("tile leaves the vessel out")
			}
			if age, _ := tile.props["position_age_s"].(uint64); age < 20*24*3600 {
				t.Errorf("tile position_age_s %v", tile.props["position_age_s"])
			}
			if age, _ := tile.props["age_s"].(uint64); age > uint64(staticAge.Seconds())+60 {
				t.Errorf("tile age_s %v", tile.props["age_s"])
			}
		})
	}
}

// A vessel with no position has no position time.
func TestNoPositionHasNoTime(t *testing.T) {
	p := storePipeline(t)
	now := time.Now().Truncate(time.Second)
	p.ingestPacket("kystverket", "kystverket", now, now, shipStatic(257000009, "NO FIX"))
	var f struct{ Properties map[string]any }
	json.Unmarshal(get(t, p, "/v1/vessels/257000009").Body.Bytes(), &f)
	if at, ok := f.Properties["position_at"]; ok || f.Properties["seen"] == nil {
		t.Errorf("position_at %v in %v", at, f.Properties)
	}
}

// An area answers by how old the position is, however fresh the static data: a week for a vessel that was
// stationary, 30 minutes for one under way. The cache, the record, the tiles and the MCP tools agree.
func TestAreaJudgesThePositionsAge(t *testing.T) {
	for name, staticAge := range map[string]time.Duration{"from the cache": time.Minute, "from the record": 40 * time.Minute} {
		t.Run(name, func(t *testing.T) {
			p := storePipeline(t)
			staticAfterPosition(p, 257000001, 20*24*time.Hour, staticAge, 0)  // moored, past the week
			staticAfterPosition(p, 257000002, 2*24*time.Hour, staticAge, 0)   // moored, within it
			staticAfterPosition(p, 257000003, 2*time.Hour, staticAge, 12)     // under way, long gone
			staticAfterPosition(p, 257000004, 10*time.Minute, time.Minute, 9) // under way, heard just now
			mustFlush(t, p)
			if staticAge > vesselTTL {
				p.vmu.Lock()
				p.sweepLocked(time.Now().Add(-vesselTTL))
				p.vmu.Unlock()
			}
			for query, want := range map[string][]uint32{
				"":                               {257000002, 257000004},
				"max_age=all":                    {257000001, 257000002, 257000004},
				"max_age=1h":                     {257000004},
				"max_age_moving=all":             {257000002, 257000003, 257000004},
				"max_age=all&max_age_moving=all": {257000001, 257000002, 257000003, 257000004},
			} {
				got := ids(getFC(t, p, "/v1/vessels?bbox=59,10,60,11&"+query))
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Errorf("area ?%s: %v, want %v", query, got, want)
				}
				x, y := tileOf(59.9, 10.7, 10)
				w := httptest.NewRecorder()
				httpHandler(p).ServeHTTP(w, httptest.NewRequest("GET", fmt.Sprintf("/v1/vessels/tiles/10/%d/%d?%s", x, y, query), nil))
				got = nil
				for id := range decodeTile(t, w.Body.Bytes()) {
					got = append(got, uint32(id))
				}
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Errorf("tile ?%s: %v, want %v", query, got, want)
				}
			}
			if got := ids(getFC(t, p, "/v1/vessels?q=late&max_age=1h")); !slices.Equal(got, []uint32{257000004}) {
				t.Errorf("search max_age: %v", got)
			}
			cs := mcpClient(t, p)
			for tool, args := range map[string]map[string]any{
				"find_vessels_in_area": {"bbox": map[string]any{"min_lat": 59, "min_lon": 10, "max_lat": 60, "max_lon": 11}},
				"find_vessels_near":    {"lat": 59.9, "lon": 10.7},
			} {
				var out mcpVessels
				if msg := mcpCall(t, cs, tool, args, &out); msg != "" || len(out.Vessels) != 1 || out.Vessels[0].MMSI != 257000004 {
					t.Errorf("%s: %q %+v", tool, msg, out.Vessels)
				}
			}
		})
	}
}

// A stream event carries the vessel's cached position on a message without one, and says when that was.
func TestStreamTimesACachedPosition(t *testing.T) {
	p := testPipeline(t)
	sub := &subscriber{ch: make(chan *Event, 8)}
	p.smu.Lock()
	p.subs[sub] = struct{}{}
	p.smu.Unlock()
	posAt, _ := staticAfterPosition(p, 257000001, 20*time.Minute, time.Minute, 0) // within the cache's 30 minutes, past which a static has no position
	for _, want := range []*time.Time{nil, &posAt} {                              // the position report's own time says it
		var got struct {
			Lat        *float64   `json:"lat"`
			PositionAt *time.Time `json:"position_at"`
		}
		json.Unmarshal((<-sub.ch).renderV1JSON(), &got)
		if got.Lat == nil || (got.PositionAt == nil) != (want == nil) || want != nil && !got.PositionAt.Equal(*want) {
			t.Errorf("lat %v position_at %v, want %v", got.Lat, got.PositionAt, want)
		}
	}
}
