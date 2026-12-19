package main

// The coverage map: where there are vessel positions, from any source. ClickHouse keeps station_coverage, the
// distinct vessels each station heard in each H3 cell each day, filled by a materialized view as receptions are
// written and once from the receptions it already held. The server reads the last coverageDays complete days of
// it, merged across stations, holds each cell's outline and counts, and serves them as vector tiles:
// GET /v1/coverage/tiles/{z}/{x}/{y} and its TileJSON, /v1/coverage/tiles.json. With ?station=, they serve one
// station's cells, loaded when first asked for. The outlines come from ClickHouse's H3 functions in the same query, so the server
// has no H3 code of its own. The window moves once a day, so tiles are built once per load and kept.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ClickHouse/clickhouse-go/v2"
)

const (
	coverageDays    = 7
	coverageLayer   = "coverage"
	coverageMaxZoom = 10 // advertised; resolution 6 is the finest the server holds, and clients overzoom it
	coverageReload  = time.Hour
	coverageRetry   = 10 * time.Minute
)

// coverageBands is the H3 resolution drawn in each zoom band, so a cell stays a few to a few tens of pixels
// across. A band's first zoom is also the zoom its cells are indexed at.
var coverageBands = [...]struct{ minZoom, res int }{{0, 3}, {5, 4}, {7, 5}, {9, 6}}

func coverageBand(z int) int {
	b := 0
	for i, band := range coverageBands {
		if z >= band.minZoom {
			b = i
		}
	}
	return b
}

// covCell is one cell: its outline in Web Mercator world units (0..1 west to east and north to south), and
// what the window heard there.
type covCell struct {
	id                     uint64
	ring                   []float32 // x, y pairs, without the closing point
	minX, minY, maxX, maxY float32
	vessels                float64 // distinct vessels a day, over the window
	days                   int     // days in the window the cell was heard
	stations               int     // distinct stations that heard it in the window
	ids                    string  // those stations as a JSON array, shared by every cell heard by the same ones
}

// coverageData is one load. It is never modified once published, so tiles read it without a lock.
type coverageData struct {
	from, to string // the window's first and last day
	days     int    // days in the window ClickHouse holds coverage for
	loaded   int64  // when this load was read, in nanoseconds; tiles are cached per load
	cells    [len(coverageBands)][]covCell
	index    [len(coverageBands)]map[[2]int][]int32 // tile at the band's first zoom -> cells overlapping it
	stations map[string]bool                        // the network's: every station with coverage in the window
}

type coverageMap struct {
	mu    sync.RWMutex
	d     *coverageData // nil until the first load that found a day of coverage
	tiles tileCache

	stationTiles tileCache

	src       coverageSource // set by each network load; station loads read through it
	stationMu sync.Mutex     // guards stations, and is never held across a load
	stations  map[string]stationCoverage
	loading   chan struct{} // one station load at a time, so a burst of requests for one station loads it once
}

// stationCoverage is one station's cells, loaded for the network load net names.
type stationCoverage struct {
	net int64
	d   *coverageData
}

// size is the number of cells held, at every resolution.
func (d *coverageData) size() int {
	n := 0
	for _, cells := range d.cells {
		n += len(cells)
	}
	return n
}

// stationCoverageShare bounds the cells kept for stations, as a multiple of the network's, so requests for many
// stations cost loads, not memory: a feed's footprint can be most of the network's, and a volunteer's is a sliver.
const stationCoverageShare = 4

func newCoverageMap() *coverageMap {
	return &coverageMap{tiles: tileCache{ttl: coverageReload}, stationTiles: tileCache{ttl: coverageReload}, loading: make(chan struct{}, 1)}
}

func (c *coverageMap) data() *coverageData {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.d
}

// covRow is one cell of a window as ClickHouse answers it: the window's sum of each day's distinct vessels,
// the days it was heard, the distinct stations that heard it, and its outline's vertices.
type covRow struct {
	res        int
	cell       uint64
	vessels    uint64
	days       int
	stations   int
	ids        []string // the stations counted in stations
	lats, lons []float64
}

// coverageSource is where coverage comes from: ClickHouse (chConn), or a fake in tests.
type coverageSource interface {
	// coverageBackfill fills station_coverage from the receptions written before its view existed, for each day
	// from today back to since.
	coverageBackfill(ctx context.Context, since time.Time) error
	// coverageDays lists the days from first to last that hold coverage, as YYYY-MM-DD.
	coverageDays(ctx context.Context, first, last time.Time) ([]string, error)
	// coverageCells hands each cell heard from first to last to each.
	coverageCells(ctx context.Context, first, last time.Time, each func(covRow) error) error
	// coverageStations lists the stations with coverage from first to last.
	coverageStations(ctx context.Context, first, last time.Time) ([]string, error)
	// stationCoverageCells hands each cell one station heard from first to last to each.
	stationCoverageCells(ctx context.Context, station string, first, last time.Time, each func(covRow) error) error
}

// runCoverage waits for ClickHouse, backfills the map's window from the receptions it held before, then loads
// the map and reloads it every coverageReload, or sooner after a failure. The rest of what coverage keeps is
// backfilled after the first load, so a database with months of receptions, archives among them, shows the map
// within minutes rather than once every month is binned.
func (p *Pipeline) runCoverage() {
	ctx := context.Background()
	var src coverageSource
	for {
		p.vmu.RLock()
		if p.ch != nil {
			src = p.ch.cov
		}
		p.vmu.RUnlock()
		if src != nil {
			break
		}
		time.Sleep(5 * time.Second) // ClickHouse connects in its own goroutine, usually within moments of start
	}
	backfill := func(since time.Time) {
		for {
			err := src.coverageBackfill(ctx, since)
			if err == nil {
				return
			}
			log.Printf("coverage: backfill: %v", err)
			time.Sleep(coverageRetry)
		}
	}
	now := time.Now().UTC()
	backfill(now.AddDate(0, 0, -coverageDays-1))
	go backfill(now.AddDate(0, -chCoverageMonths, 0))
	for {
		wait := coverageReload
		if err := p.coverage.load(ctx, src, time.Now()); err != nil {
			log.Printf("coverage: %v", err)
			wait = coverageRetry
		}
		time.Sleep(wait)
	}
}

// coverageWindow is the coverageDays complete UTC days before now that the map shows.
func coverageWindow(now time.Time) (first, last time.Time) {
	last = now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	return last.AddDate(0, 0, 1-coverageDays), last
}

// load reads the network's coverage for the window and publishes it. A window with no coverage leaves the map
// unavailable rather than empty, so a client can tell "not loaded" from "heard nothing".
func (c *coverageMap) load(ctx context.Context, src coverageSource, now time.Time) error {
	first, last := coverageWindow(now)
	days, err := src.coverageDays(ctx, first, last)
	if err != nil || len(days) == 0 {
		return err
	}
	d, err := buildCoverage(first, last, len(days), now, func(each func(covRow) error) error {
		return src.coverageCells(ctx, first, last, each)
	})
	if err != nil {
		return err
	}
	ids, err := src.coverageStations(ctx, first, last)
	if err != nil {
		return err
	}
	d.stations = make(map[string]bool, len(ids))
	for _, id := range ids {
		d.stations[id] = true
	}
	c.mu.Lock()
	c.d, c.src = d, src
	c.mu.Unlock()
	c.stationMu.Lock()
	clear(c.stations) // read for the window before, which no request is served from again
	c.stationMu.Unlock()
	n := 0
	for _, cells := range d.cells {
		n += len(cells)
	}
	log.Printf("coverage: %d cells, %s to %s (%d days)", n, d.from, d.to, d.days)
	return nil
}

// stationData is one station's coverage for the network's window, loaded from ClickHouse the first time it is
// asked for after each network load and kept until the next, its vessels averaged over the days the network has
// coverage for, as the network's cells are. A station that heard nothing in the window has an empty one.
func (c *coverageMap) stationData(ctx context.Context, station string, now time.Time) (*coverageData, error) {
	c.mu.RLock()
	src, net := c.src, c.d
	c.mu.RUnlock()
	if net == nil {
		return nil, errNoCoverage
	}
	if !net.stations[station] {
		return &coverageData{}, nil // heard nothing in the window, or no such station: no query for an id anyone can make up
	}
	cached := func() *coverageData {
		c.stationMu.Lock()
		defer c.stationMu.Unlock()
		if s, ok := c.stations[station]; ok && s.net == net.loaded {
			return s.d
		}
		return nil
	}
	if d := cached(); d != nil {
		return d, nil
	}
	// Waiting for another station's load leaves cached stations and unknown ids answering, and gives up with the request.
	select {
	case c.loading <- struct{}{}:
		defer func() { <-c.loading }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if d := cached(); d != nil { // loaded by the request this one waited behind
		return d, nil
	}
	first, err1 := time.Parse("2006-01-02", net.from)
	last, err2 := time.Parse("2006-01-02", net.to)
	if err := cmp.Or(err1, err2); err != nil {
		return nil, err
	}
	// Stamped with the network's load, so its tiles are cached for the hour whichever load of the station built them.
	d, err := buildCoverage(first, last, net.days, time.Unix(0, net.loaded), func(each func(covRow) error) error {
		return src.stationCoverageCells(ctx, station, first, last, each)
	})
	if err != nil {
		return nil, err
	}
	// Kept only when it can be served again: not when the network has loaded since, nor when it came back empty, as a
	// listed station's cells do only while a rebuild has deleted the day and not yet binned it. A station past the
	// bound on its own, as a feed's can be once ClickHouse holds more of the window than the network's load did, is
	// kept alone, so its tiles do not each load it again.
	if d.empty() {
		return d, nil
	}
	c.stationMu.Lock()
	defer c.stationMu.Unlock()
	if c.data() != net {
		return d, nil
	}
	budget := stationCoverageShare * max(net.size(), 1)
	if c.stations == nil {
		c.stations = map[string]stationCoverage{}
	}
	// ponytail: past the bound, drop others in map order until this one fits or is alone; a scan of the held stations
	// per drop, which are few. Two stations each past half the bound take turns.
	held := func() int {
		n := d.size()
		for _, s := range c.stations {
			n += s.d.size()
		}
		return n
	}
	for k := range c.stations {
		if held() <= budget {
			break
		}
		delete(c.stations, k)
	}
	c.stations[station] = stationCoverage{net: net.loaded, d: d}
	return d, nil
}

// buildCoverage reads cells through fetch into a window's coverage, its vessels averaged over days.
func buildCoverage(first, last time.Time, days int, now time.Time, fetch func(each func(covRow) error) error) (*coverageData, error) {
	d := &coverageData{from: first.Format("2006-01-02"), to: last.Format("2006-01-02"), days: days, loaded: now.UnixNano()}
	res := make(map[int]int, len(coverageBands))
	interned := map[string]string{}
	for b, band := range coverageBands {
		res[band.res] = b
	}
	err := fetch(func(r covRow) error {
		b, ok := res[r.res]
		if !ok {
			return nil
		}
		cell, err := covCellFrom(r.cell, r.lats, r.lons)
		if err != nil {
			return err
		}
		cell.vessels, cell.days, cell.stations = float64(r.vessels)/float64(max(d.days, 1)), r.days, r.stations
		if len(r.ids) > 0 {
			slices.Sort(r.ids)
			b, _ := json.Marshal(r.ids)
			if _, ok := interned[string(b)]; !ok {
				interned[string(b)] = string(b)
			}
			cell.ids = interned[string(b)]
		}
		d.cells[b] = append(d.cells[b], cell)
		return nil
	})
	if err != nil {
		return nil, err
	}
	d.buildIndex()
	return d, nil
}

// empty reports whether the window holds no cells.
func (d *coverageData) empty() bool {
	for _, cells := range d.cells {
		if len(cells) > 0 {
			return false
		}
	}
	return true
}

// bounds is the extent of the cells as [west, south, east, north]. With trim 0 it takes in every cell drawn at
// every resolution, as TileJSON's bounds must, since a map requests no tiles past them. With a trim it takes the
// finest cells' edges between the trim and 1-trim quantiles, a view that a few bad or spoofed positions an ocean
// away do not stretch.
// ponytail: edges sort plainly, so cells either side of the antimeridian give a box the long way round.
func (d *coverageData) bounds(trim float64) []float64 {
	cells := d.cells[len(coverageBands)-1]
	if trim == 0 {
		cells = slices.Concat(d.cells[:]...)
	}
	if len(cells) == 0 {
		return []float64{-180, -mercatorLat, 180, mercatorLat}
	}
	var west, east, north, south []float64
	for _, c := range cells {
		west, east = append(west, float64(c.minX)), append(east, float64(c.maxX))
		north, south = append(north, float64(c.minY)), append(south, float64(c.maxY))
	}
	at := func(v []float64, q float64) float64 {
		slices.Sort(v)
		return v[int(math.Round(q*float64(len(v)-1)))]
	}
	lon := func(x float64) float64 { return max(-180, min(180, x*360-180)) }
	lat := func(y float64) float64 {
		return max(-mercatorLat, min(mercatorLat, math.Atan(math.Sinh(math.Pi*(1-2*y)))*180/math.Pi))
	}
	return []float64{lon(at(west, trim)), lat(at(south, 1-trim)), lon(at(east, 1-trim)), lat(at(north, trim))}
}

// covCellFrom projects a cell's outline to world units. A cell that crosses the antimeridian is drawn whole on
// the side of its center, reaching a little past the edge of the world, and not at all on the other side.
func covCellFrom(id uint64, lats, lons []float64) (covCell, error) {
	if len(lats) != len(lons) || len(lats) < 3 {
		return covCell{}, fmt.Errorf("coverage: cell %x has an outline of %d latitudes and %d longitudes", id, len(lats), len(lons))
	}
	lons = slices.Clone(lons)
	if n := len(lons); lats[0] == lats[n-1] && lons[0] == lons[n-1] {
		lats, lons = lats[:n-1], lons[:n-1]
	}
	var sum float64
	for i := range lons {
		if i > 0 && lons[i]-lons[0] > 180 {
			lons[i] -= 360
		} else if i > 0 && lons[0]-lons[i] > 180 {
			lons[i] += 360
		}
		sum += lons[i]
	}
	shift := 0.0
	if center := sum / float64(len(lons)); center < -180 {
		shift = 360
	} else if center > 180 {
		shift = -360
	}
	c := covCell{id: id, ring: make([]float32, 0, 2*len(lons)), minX: math.MaxFloat32, minY: math.MaxFloat32, maxX: -math.MaxFloat32, maxY: -math.MaxFloat32}
	for i, lon := range lons {
		lon += shift
		lat := max(-mercatorLat, min(mercatorLat, lats[i]))
		φ := lat * math.Pi / 180
		x := float32((lon + 180) / 360)
		y := float32((1 - math.Log(math.Tan(φ)+1/math.Cos(φ))/math.Pi) / 2)
		c.ring = append(c.ring, x, y)
		c.minX, c.maxX = min(c.minX, x), max(c.maxX, x)
		c.minY, c.maxY = min(c.minY, y), max(c.maxY, y)
	}
	return c, nil
}

func (d *coverageData) buildIndex() {
	for b, band := range coverageBands {
		n := float32(int(1) << band.minZoom)
		clamp := func(v float32) int { return max(0, min(int(n)-1, int(v*n))) }
		idx := map[[2]int][]int32{}
		for i, c := range d.cells[b] {
			for tx := clamp(c.minX); tx <= clamp(c.maxX); tx++ {
				for ty := clamp(c.minY); ty <= clamp(c.maxY); ty++ {
					idx[[2]int{tx, ty}] = append(idx[[2]int{tx, ty}], int32(i))
				}
			}
		}
		d.index[b] = idx
	}
}

// tile encodes the cells of the zoom's band that overlap the tile, buffer included.
func (d *coverageData) tile(z, x, y int) []byte {
	b := coverageBand(z)
	shift := z - coverageBands[b].minZoom
	n := float64(uint(1) << z)
	buf := float64(tileBuffer) / tileExtent
	west, north := (float64(x)-buf)/n, (float64(y)-buf)/n
	east, south := (float64(x+1)+buf)/n, (float64(y+1)+buf)/n
	l := newMVTLayer(coverageLayer)
	ring := make([][2]int32, 0, 7)
	for _, i := range d.index[b][[2]int{x >> shift, y >> shift}] {
		c := &d.cells[b][i]
		if float64(c.maxX) < west || float64(c.minX) > east || float64(c.maxY) < north || float64(c.minY) > south {
			continue
		}
		ring = ring[:0]
		for k := 0; k < len(c.ring); k += 2 {
			pt := [2]int32{int32(math.Round((float64(c.ring[k])*n - float64(x)) * tileExtent)),
				int32(math.Round((float64(c.ring[k+1])*n - float64(y)) * tileExtent))}
			if len(ring) == 0 || pt != ring[len(ring)-1] {
				ring = append(ring, pt)
			}
		}
		if len(ring) > 1 && ring[0] == ring[len(ring)-1] {
			ring = ring[:len(ring)-1]
		}
		if len(ring) < 3 {
			continue // smaller than a tile unit at this zoom
		}
		// The spec reads a ring with positive area, with y down, as an exterior ring.
		var area int64
		for k := range ring {
			p, q := ring[k], ring[(k+1)%len(ring)]
			area += int64(p[0])*int64(q[1]) - int64(q[0])*int64(p[1])
		}
		if area == 0 {
			continue
		}
		if area < 0 {
			for a, e := 0, len(ring)-1; a < e; a, e = a+1, e-1 {
				ring[a], ring[e] = ring[e], ring[a]
			}
		}
		props := []mvtProp{{"vessels", math.Round(c.vessels*10) / 10}, {"days", uint64(c.days)}, {"stations", uint64(c.stations)}}
		if c.ids != "" {
			props = append(props, mvtProp{"station_ids", c.ids})
		}
		l.polygon(c.id, ring, props)
	}
	return l.tile()
}

var errNoCoverage = errors.New("coverage is not available: no day of it has been loaded")

// serveCoverageTile: GET /v1/coverage/tiles/{z}/{x}/{y} → the coverage cells in one tile, gzipped. The cells
// carry no vessel identity, so no token is read and no area cap applies; the tile rate limit bounds how many.
// With ANONYMOUS_ACCESS off the request needs a valid token like every other.
func (p *Pipeline) serveCoverageTile(w http.ResponseWriter, r *http.Request) {
	if preflight(w, r, corsHeaders) {
		return
	}
	cl, err := p.socketClaims(r) // no token is needed, but one that verified keeps its holder out of an address penalty
	who := whoOf(r, cl, err)
	if p.held(w, who) || p.limited(w, tileLimit, limitKey(r), who) {
		return
	}
	if !anonymousAccess {
		if _, err := p.socketClaims(r); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
	}
	z, x, y, ok := tileCoords(r)
	if !ok {
		http.Error(w, "tile out of range", http.StatusBadRequest)
		return
	}
	station := r.URL.Query().Get("station")
	d, status, err := p.coverageFor(r.Context(), station)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	// Keyed by the station and the load, so a reload never serves a tile built from the one before it, even when
	// a day inside the window was repackaged and the window's dates did not move.
	// A station's tiles have a cache of their own, so a walk through many stations never clears the network's.
	cache := &p.coverage.tiles
	if station != "" {
		cache = &p.coverage.stationTiles
	}
	b := cache.get(fmt.Sprintf("%s/%d/%d/%d/%d", station, d.loaded, z, x, y), time.Now(), func() []byte {
		return gzipBytes(d.tile(z, x, y))
	})
	writeTile(w, r, b, cacheScope()+", max-age=3600")
}

// errNoStationCoverage answers a station that heard nothing in the window, an id no station has, or, for a moment,
// a station whose days are being rebuilt.
var errNoStationCoverage = errors.New("no coverage for this station in the window")

// coverageFor is the network's coverage, or one station's when station is set, with the status to answer when
// there is none.
func (p *Pipeline) coverageFor(ctx context.Context, station string) (*coverageData, int, error) {
	if p.coverage == nil || p.coverage.data() == nil {
		return nil, http.StatusServiceUnavailable, errNoCoverage
	}
	if station == "" {
		return p.coverage.data(), 0, nil
	}
	if utf8.RuneCountInString(station) > 256 {
		return nil, http.StatusBadRequest, errors.New("station id longer than 256 characters")
	}
	d, err := p.coverage.stationData(ctx, station, time.Now())
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("coverage: %s: %v", station, err)
		}
		return nil, http.StatusServiceUnavailable, errors.New("could not load the station's coverage") // not ClickHouse's own words
	}
	if d.empty() {
		return nil, http.StatusNotFound, errNoStationCoverage
	}
	return d, 0, nil
}

// coverageFields describes the layer's attributes in TileJSON, as openapi.json does.
var coverageFields = map[string]string{
	"vessels":     "Number: distinct vessels heard in the cell a day, averaged over the window",
	"days":        "Number: days in the window the network heard the cell",
	"stations":    "Number: distinct stations that heard the cell in the window; each aggregator and government feed counts as one",
	"station_ids": "String: those stations as a JSON array of ids, as /v1/stations names a volunteer's station; an aggregator or government feed is its source",
}

// serveCoverageTileJSON: GET /v1/coverage/tiles.json → TileJSON for the coverage tiles, plus the window they
// cover.
func (p *Pipeline) serveCoverageTileJSON(w http.ResponseWriter, r *http.Request) {
	station := r.URL.Query().Get("station")
	d, status, err := p.coverageFor(r.Context(), station)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	name, desc, query, bounds, fit := "Open Waters AIS coverage", "Where there are vessel positions from any source", "", []float64{-180, -mercatorLat, 180, mercatorLat}, []float64(nil)
	if station != "" {
		name, desc, bounds, fit = "Open Waters AIS coverage of "+station, "Where "+station+" heard vessel positions", d.bounds(0), d.bounds(0.05)
	}
	// The tile URL carries the request's key, as the vessel TileJSON's does, so a map that put its token on this
	// URL fetches the tiles with it.
	tileQuery := url.Values{}
	if station != "" {
		tileQuery.Set("station", station)
	}
	if key := r.URL.Query().Get("key"); key != "" {
		tileQuery.Set("key", key)
	}
	if len(tileQuery) > 0 {
		query = "?" + tileQuery.Encode()
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", cacheScope()+", max-age=300")
	varyOnToken(w.Header(), cacheScope())
	tj := map[string]any{
		"tilejson":      "3.0.0",
		"name":          name,
		"description":   fmt.Sprintf("%s for the %d days ending %s, by H3 cell", desc, coverageDays, d.to),
		"attribution":   tileAttribution,
		"tiles":         []string{scheme + "://" + r.Host + "/v1/coverage/tiles/{z}/{x}/{y}" + query},
		"minzoom":       0,
		"maxzoom":       coverageMaxZoom,
		"bounds":        bounds,
		"vector_layers": []map[string]any{{"id": coverageLayer, "fields": coverageFields, "minzoom": 0, "maxzoom": coverageMaxZoom}},
		"window":        map[string]any{"from": d.from, "to": d.to, "days": d.days},
	}
	if fit != nil {
		tj["fit"] = fit // the extent to frame the station by: each edge the 5th percentile of its cells' from outside in
	}
	json.NewEncoder(w).Encode(tj)
}

// ---- coverage in ClickHouse ----

// chCoverageKeep is how long coverage keeps a day: its TTL, and the age past which the view and the backfill
// bin nothing, so a load of old history computes no cells the TTL would only delete. chCoverageMonths is the
// same span for Go.
const (
	chCoverageKeep   = "13 MONTH"
	chCoverageMonths = 13
)

// chCoverageTable is the network's coverage before station_coverage: each day's distinct vessels, and the distinct
// stations that heard them, per cell at each resolution the map draws. Migrations 7 to 12 still create it and its
// view, so each step does what it always did. The view fills it until aiscast clickhouse-cleanup drops both;
// nothing reads it.
var chCoverageTable = `CREATE TABLE IF NOT EXISTS {db}.coverage (
	day     Date,
	res     UInt8,
	cell    UInt64,
	vessels AggregateFunction(uniqExact, UInt32),
	stations AggregateFunction(uniqExact, String)
) ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(day)
ORDER BY (res, day, cell)
TTL day + INTERVAL ` + chCoverageKeep + ` DELETE`

// chCoverageStation is the station a reception counts toward in coverage: a volunteer's own station, whatever
// stream it tags (station:mmsi:368168720/n2k), or the whole feed for a government feed or aggregator, whose
// receivers and paths (barentswatch/terra, kystverket/2573010) are one source. It feeds only the coverage table,
// which nothing reads, and its SQL is fixed by migrations 8 and 11, so it leaves out the peer kind.
const chCoverageStation = `if(source IN ` + chDirectVolunteerSources + `, splitByChar('/', station)[1], source)`

// chStreamFoldBefore is when ingest began keeping a volunteer's receptions under its own station whatever
// stream its TAG block names: the deploy of 2026-10-05 finished at 15:05 UTC, and the cutoff leaves 25 minutes
// of margin. Receptions before it carry the stream as a suffix (station:mmsi:368168720/n2k), which chStationKey
// folds away. It goes by the reception's time, so the rows replay writes for those days fold too.
const chStreamFoldBefore = "2026-10-05 15:30:00"

// chDirectVolunteerSources are the source kinds a volunteer's receiver sends under to this server.
const chDirectVolunteerSources = "('station', 'udp', 'mmsi', 'v1', 'http')"

// chVolunteerSources are the volunteer source kinds, as client/app/lib/ais.ts lists them: those above, and peer, a
// volunteer's receiver relayed by another server: a node's UDP sender, peer:<node>/udp:<hash>, or a hub's volunteer,
// peer:<hub>/<station>.
const chVolunteerSources = "('station', 'udp', 'mmsi', 'v1', 'http', 'peer')"

// chStationKey is the station a reception counts toward in station_coverage: the station as receptions holds
// it, a feed's receiver or path included, and for a volunteer's receptions from before chStreamFoldBefore, the
// part before the first slash, which can merge two stations whose token subjects hold a slash in that period. A
// relayed station (peer:<node>/<station>) is never folded, whatever its time.
const chStationKey = `if(source IN ` + chDirectVolunteerSources + ` AND ts < toDateTime64('` + chStreamFoldBefore + `', 3, 'UTC'), splitByChar('/', station)[1], station)`

// chStationCoverageTable keeps each day's distinct vessels per cell and station at each resolution the map
// draws, so the network map merges stations per cell and a station's page reads its own cells. Ordered by day
// first: the network map reads every resolution of the window, and one station's cells are then a range in
// each day. Distinct sets merge as unions, as in coverage. A station's source is kept beside it, so the network
// map counts a feed's receivers and paths as the one source they are.
var chStationCoverageTable = `CREATE TABLE IF NOT EXISTS {db}.station_coverage (
	day     Date,
	station LowCardinality(String),
	res     UInt8,
	cell    UInt64,
	source  LowCardinality(String),
	vessels AggregateFunction(uniqExact, UInt32)
) ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(day)
ORDER BY (day, station, res, cell, source)
TTL day + INTERVAL ` + chCoverageKeep + ` DELETE`

// chCoverageSources counts a row of station_coverage toward the network's stations: a volunteer's station
// whole, a relayed one included, and a feed or aggregator once by its source.
const chCoverageSources = `if(source IN ` + chVolunteerSources + `, station, source)`

// chStationCoverageSelect bins positions from a table into station_coverage rows.
func chStationCoverageSelect(table, and string) string {
	return chCoverageBin(table, and, "source, "+chStationKey+" AS station, uniqExactState(mmsi) AS vessels", "station, source")
}

// chCoverageSelect bins positions from a table into coverage rows, for migrations 8 and 11's view.
func chCoverageSelect(table, and string) string {
	return chCoverageBin(table, and, "uniqExactState(mmsi) AS vessels, uniqExactState("+chCoverageStation+") AS stations", "")
}

// chCoverageBin bins positions from a table into coverage rows, those within chCoverageKeep and matching and,
// when it is not empty: each position's cell at the finest resolution, and the cells that contain it at the
// coarser ones, so every resolution nests exactly, with cols after day, res, and cell, grouped by those and by.
// The argument order is set here because ClickHouse releases have disagreed on whether geoToH3 takes latitude or
// longitude first, and a view keeps the order it was created with.
func chCoverageBin(table, and, cols, by string) string {
	if by != "" {
		by = ", " + by
	}
	res := make([]string, len(coverageBands))
	for i, b := range coverageBands {
		res[i] = fmt.Sprint(b.res)
	}
	where := "WHERE ts >= now() - INTERVAL " + chCoverageKeep
	if and != "" {
		where += " AND " + and
	}
	finest := coverageBands[len(coverageBands)-1].res
	return fmt.Sprintf(`SELECT toDate(ts) AS day, res, h3ToParent(geoToH3(lat6 / 600000, lon6 / 600000, %d), res) AS cell,
		%s
	FROM %s ARRAY JOIN [%s] AS res %s
	GROUP BY day, res, cell%s
	SETTINGS geotoh3_argument_order = 'lat_lon'`, finest, cols, table, strings.Join(res, ", "), where, by)
}

// chCoverageTables are the tables coverageBackfill fills, each with the ledger of the days it has binned and the
// query that bins one day.
var chCoverageTables = []struct{ table, ledger, insert string }{
	{"station_coverage", "station_coverage_backfilled", "INSERT INTO {db}.station_coverage (day, res, cell, source, station, vessels) " + chStationCoverageSelect("{db}.receptions", chUsable+" AND ts >= ? AND ts < ?")},
}

// chBinning bounds a day's binning as rebuildPositions1m bounds its own: grouping by station as well as cell, a
// busy day's sets spill to disk past the memory cap rather than fail, and a day may take an hour. The deadline
// matches it, since a context's deadline is what lifts the driver's five-minute read timeout for one query.
func chBinning(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, chBinningTime)
	return clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{
		"max_memory_usage": 1_500_000_000, "max_bytes_before_external_group_by": 700_000_000, "max_threads": 2,
		"max_execution_time": int(chBinningTime.Seconds()),
	})), cancel
}

// chBinningTime is how long one day's binning, or the network's read, may run.
const chBinningTime = time.Hour

// coverageBinning keeps a backfill's day and a rebuild's from running at once in one process: a backfill that read
// a day before an archive reload deleted from it, and inserted after the reload's rebuild, would put back the cells
// the reload removed, and its ledger would never bin the day again.
// ponytail: replay and rebuild-positions-1m run as commands of their own, which this does not reach, so they are
// not run while a server's first backfill is still binning.
var coverageBinning sync.Mutex

// coverageBackfill bins each day from today back to since, no further than chCoverageKeep, that a table's backfill
// has not yet covered: receptions loaded before its view existed, which never passed through it. It runs newest
// first so the window fills first, one day per query so the largest day stays within ClickHouse's
// memory, and records each day as it finishes, an empty one too. Days are counted back from today rather than
// read from partitions, so it never depends on how receptions is partitioned. A day the view and the backfill
// both cover counts each vessel once.
func (c *chConn) coverageBackfill(ctx context.Context, since time.Time) error {
	done := map[string]map[string]bool{}
	for _, t := range chCoverageTables {
		days, err := chColumn[string](ctx, c.conn, "SELECT toString(day) FROM "+c.db+"."+t.ledger+" FINAL")
		if err != nil {
			return err
		}
		done[t.table] = map[string]bool{}
		for _, d := range days {
			done[t.table][d] = true
		}
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	oldest := today.AddDate(0, -chCoverageMonths, 0)
	if since = since.UTC().Truncate(24 * time.Hour); since.After(oldest) {
		oldest = since
	}
	n := 0
	for day := today; !day.Before(oldest); day = day.AddDate(0, 0, -1) {
		for _, t := range chCoverageTables {
			if done[t.table][day.Format("2006-01-02")] {
				continue
			}
			coverageBinning.Lock()
			bctx, cancel := chBinning(ctx)
			err := c.conn.Exec(bctx, strings.ReplaceAll(t.insert, "{db}", c.db), day, day.AddDate(0, 0, 1))
			cancel()
			coverageBinning.Unlock()
			if err != nil {
				return fmt.Errorf("%s %s: %w", t.table, day.Format("2006-01-02"), err)
			}
			if err := c.conn.Exec(ctx, "INSERT INTO "+c.db+"."+t.ledger+" VALUES (?)", day); err != nil {
				return err
			}
			n++
		}
	}
	if n > 0 {
		log.Printf("coverage: binned %d days of receptions", n)
	}
	return nil
}

func (c *chConn) coverageDays(ctx context.Context, first, last time.Time) ([]string, error) {
	rows, err := c.conn.Query(ctx, "SELECT DISTINCT toString(day) FROM "+c.db+".station_coverage WHERE day >= ? AND day <= ? ORDER BY 1",
		first, last)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var days []string
	for rows.Next() {
		var day string
		if err := rows.Scan(&day); err != nil {
			return nil, err
		}
		days = append(days, day)
	}
	return days, rows.Err()
}

// coverageCells answers each cell's window from each day's distinct vessels across stations and the window's
// distinct stations, a feed's counted once by its source, with its outline as (lat, lon) pairs, the order the
// result setting fixes.
func (c *chConn) coverageCells(ctx context.Context, first, last time.Time, each func(covRow) error) error {
	return c.coverageQuery(ctx, chCoverageSources, `FROM `+c.db+`.station_coverage WHERE day >= ? AND day <= ? AND res >= ? AND res <= ?`,
		each, first, last, uint8(coverageBands[0].res), uint8(coverageBands[len(coverageBands)-1].res))
}

func (c *chConn) coverageStations(ctx context.Context, first, last time.Time) ([]string, error) {
	return chColumn[string](ctx, c.conn, "SELECT DISTINCT station FROM "+c.db+".station_coverage WHERE day >= ? AND day <= ?", first, last)
}

// stationCoverageCells answers coverageCells for the cells one station heard, each counting the one station.
func (c *chConn) stationCoverageCells(ctx context.Context, station string, first, last time.Time, each func(covRow) error) error {
	return c.coverageQuery(ctx, "station", `FROM `+c.db+`.station_coverage WHERE day >= ? AND day <= ? AND station = ? AND res >= ? AND res <= ?`,
		each, first, last, station, uint8(coverageBands[0].res), uint8(coverageBands[len(coverageBands)-1].res))
}

// coverageQuery folds the rows of from, filtered by args, into each cell's window: the sum of each day's distinct
// vessels, the days it was heard, and the stations, by key, that heard it. The stations are numbered once per
// query and each cell's day keeps a bitmap of their numbers, which costs about what a distinct count does, where a
// set of the ids themselves outgrew chBinning's memory on a production-sized window.
func (c *chConn) coverageQuery(ctx context.Context, key, from string, each func(covRow) error, args ...any) error {
	ctx, cancel := chBinning(ctx)
	defer cancel()
	rows, err := c.conn.Query(ctx, `WITH (SELECT groupUniqArray(`+key+`) `+from+`) AS names, h3ToGeoBoundary(cell) AS b
		SELECT res, cell, sum(v), count(), arrayMap(i -> names[i], bitmapToArray(groupBitmapMergeState(s))), arrayMap(p -> p.1, b), arrayMap(p -> p.2, b)
		FROM (SELECT res, cell, day, uniqExactMerge(vessels) AS v, groupBitmapState(toUInt32(indexOf(names, `+key+`))) AS s `+from+` GROUP BY res, cell, day)
		GROUP BY res, cell
		SETTINGS h3togeo_lon_lat_result_order = 0`, append(slices.Clone(args), args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r covRow
		var res uint8
		var days uint64
		if err := rows.Scan(&res, &r.cell, &r.vessels, &days, &r.ids, &r.lats, &r.lons); err != nil {
			return err
		}
		// A station first written after names was read has no number, and comes back empty until the next load.
		r.ids = slices.DeleteFunc(r.ids, func(id string) bool { return id == "" })
		r.res, r.days, r.stations = int(res), int(days), len(r.ids)
		if err := each(r); err != nil {
			return err
		}
	}
	return rows.Err()
}
