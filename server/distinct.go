package main

// Distinct budgets: how many different vessel tiles, and different area boxes on /v1/vessels and /mcp, one
// address asks for in about ten minutes. A map viewer reloads the same 20 or so tiles and pans across a few views; a scraper walks
// the tile pyramid or sweeps boxes across the world, and every request it makes is new. The request rate limits
// cannot tell the two apart, since a scraper can pace itself under them, but the count of distinct things can.
//
// The budgets only count and report: an address past one is counted in /metrics and its requests carry the
// count in the access log, and nothing is refused.

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"math"
	"math/bits"
	"math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"time"
)

const (
	distinctSlot     = 2 * time.Minute // the window moves a slot at a time, so it reaches back 8 to 10 minutes
	distinctSlots    = 5               // slots in the window, the current one included
	distinctBitsLog2 = 11
	distinctBits     = 1 << distinctBitsLog2 // bits in each slot's bitmap
	distinctMaxAddrs = 8192                  // addresses tracked per budget, about 1.3 KiB each
)

var (
	distinctTiles = newDistinctBudget("tiles", distinctTilesPer10Min)
	distinctBoxes = newDistinctBudget("boxes", distinctBoxesPer10Min)
)

// distinctBudget counts the distinct items each address asks for. Each address holds a bitmap per slot, and an
// item sets one bit, chosen by a hash seeded per process so a client cannot pick items that share bits. The
// count is the linear-counting estimate over the union of the window's slots, with a standard error of about 2% at the budgets,
// in a fixed 1.3 KiB per address, however many items the address asks for. The table holds at most
// distinctMaxAddrs addresses; when it fills, addresses whose window is empty go first and then the half that
// asked for the least, so a flood of new addresses cannot push out the busiest.
type distinctBudget struct {
	mu        sync.Mutex
	name      string // the budget label in /metrics
	max       int
	seed      uint64
	addrs     map[string]*distinctAddr
	over      map[string]int64 // requests made while the address was past max, by tier
	crossings map[string]int64 // addresses that went past max, by tier
	evicted   int64            // addresses with a live window dropped to make room
}

type distinctAddr struct {
	slot [distinctSlots]int64 // which slot each bitmap holds, as unix time / distinctSlot
	bits [distinctSlots][distinctBits / 64]uint64
	over bool // past max at the last count, so a crossing is counted once
}

func newDistinctBudget(name string, max int) *distinctBudget {
	d := &distinctBudget{name: name, max: max, seed: rand.Uint64(), addrs: map[string]*distinctAddr{},
		over: map[string]int64{}, crossings: map[string]int64{}}
	for _, t := range distinctTiers { // present from the start, so increase() sees the first crossing
		d.over[t], d.crossings[t] = 0, 0
	}
	return d
}

// distinctTiers are the tier labels tierOf gives.
var distinctTiers = append(slices.Clone(streamTiers), "other")

// count records a request's items for the address key and returns the address's distinct count in the
// window, with crossed true on the request that took it past the budget. tier labels the metrics.
func (d *distinctBudget) count(key, tier string, now time.Time, items ...uint64) (n int, crossed bool) {
	slot := now.UnixNano() / int64(distinctSlot)
	d.mu.Lock()
	defer d.mu.Unlock()
	a := d.addrs[key]
	if a == nil {
		if len(d.addrs) >= distinctMaxAddrs {
			d.shrink(slot)
		}
		a = &distinctAddr{}
		d.addrs[key] = a
	}
	i := slot % distinctSlots
	if a.slot[i] != slot {
		a.slot[i], a.bits[i] = slot, [distinctBits / 64]uint64{}
	}
	for _, item := range items {
		h := distinctHash(item^d.seed) >> (64 - distinctBitsLog2)
		a.bits[i][h/64] |= 1 << (h % 64)
	}
	union := a.union(slot)
	n = estimate(&union)
	switch {
	case n > d.max:
		d.over[tier]++
		if !a.over {
			a.over, crossed = true, true
			d.crossings[tier]++
		}
	case n <= d.max*3/4:
		// Only well under the budget is the address under again: a steady sweep loses a slot of items every
		// distinctSlot and would otherwise cross again each time.
		a.over = false
	}
	return n, crossed
}

// distinctHash is splitmix64's finalizer. Linear counting assumes items land on bits as if at random, and
// maphash's hash of an integer does not: sequential items collide too rarely and the count reads about 6% high.
func distinctHash(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ x>>31
}

// exceeded reports whether the address key is past the budget now.
func (d *distinctBudget) exceeded(key string, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	a := d.addrs[key]
	if a == nil {
		return false
	}
	u := a.union(now.UnixNano() / int64(distinctSlot))
	return estimate(&u) > d.max
}

// distinctExceeded names the first distinct budget the address key (an addrKey) is past, "" when none.
func distinctExceeded(key string) string {
	now := time.Now()
	for _, d := range []*distinctBudget{distinctTiles, distinctBoxes} {
		if d.exceeded(key, now) {
			return d.name
		}
	}
	return ""
}

// union is the bitmaps of the slots still in the window ending at slot.
func (a *distinctAddr) union(slot int64) [distinctBits / 64]uint64 {
	var u [distinctBits / 64]uint64
	for i := range a.slot {
		if slot-a.slot[i] < distinctSlots {
			for w := range u {
				u[w] |= a.bits[i][w]
			}
		}
	}
	return u
}

// estimate is the linear-counting estimate of how many distinct items set the bits in u.
func estimate(u *[distinctBits / 64]uint64) int {
	set := 0
	for _, w := range u {
		set += bits.OnesCount64(w)
	}
	if set == distinctBits { // saturated: the largest count the bitmap can tell
		set = distinctBits - 1
	}
	return int(math.Round(-distinctBits * math.Log(float64(distinctBits-set)/distinctBits)))
}

// shrink makes room in a full table: addresses with an empty window go, then, if more than three quarters are
// left, the half with the lowest counts. Halving keeps the cost of a sort to one in every few thousand new
// addresses.
func (d *distinctBudget) shrink(slot int64) {
	type entry struct {
		key string
		n   int
	}
	live := make([]entry, 0, len(d.addrs))
	for k, a := range d.addrs {
		u := a.union(slot)
		if n := estimate(&u); n > 0 {
			live = append(live, entry{k, n})
		} else {
			delete(d.addrs, k)
		}
	}
	if len(live) <= distinctMaxAddrs*3/4 {
		return
	}
	slices.SortFunc(live, func(a, b entry) int { return cmp.Compare(a.n, b.n) })
	for _, e := range live[:len(live)/2] {
		delete(d.addrs, e.key)
		d.evicted++
	}
}

// tileItem is a tile's coordinates as one number; the filters on a tile do not make it a different tile.
func tileItem(z, x, y int) uint64 { return uint64(z)<<44 | uint64(x)<<22 | uint64(y) }

// boxItem is the cell a box falls in on a grid scaled to the box. Each axis has its own cell size, the largest
// power of two degrees that fits in the box's span on that axis, and the box is the cell holding its center.
// A map that pans by less than its own view stays in the cell it was in or moves to a neighbor, so a visitor
// looking around one area counts a handful of boxes however many requests the panning sends. A sweep moves a
// whole box at a time, so every box lands in a new cell and the count grows with the area covered. Scaling each
// axis on its own keeps a long thin box from covering a band of the world as one cell.
func boxItem(b bbox) uint64 {
	cls := func(span float64) int {
		if span <= 0 {
			return -10
		}
		return min(max(int(math.Floor(math.Log2(span))), -10), 8)
	}
	latC, lonC := cls(b[2]-b[0]), cls(b[3]-b[1])
	cy := int64(math.Floor((b[0] + b[2]) / 2 / math.Ldexp(1, latC)))
	cx := int64(math.Floor((b[1] + b[3]) / 2 / math.Ldexp(1, lonC)))
	const off = 1 << 19 // at the finest cell, 1/1024°, 180° is 184,320 cells
	return uint64(latC+16)<<45 | uint64(lonC+16)<<40 | uint64(cy+off)<<20 | uint64(cx+off)
}

// countDistinctTile counts a tile served to the request's address and notes the count for the access log. A
// token with rpm 0 is skipped, as it skips the tile rate limit.
func countDistinctTile(r *http.Request, z, x, y int, c *Claims) {
	if c.RPM != nil && *c.RPM == 0 {
		return
	}
	n, _ := distinctTiles.count(limitKey(r), tierOf(c), time.Now(), tileItem(z, x, y))
	noteDistinct(r.Context(), n)
}

// countDistinctBoxes counts the boxes of an area query from addr, the request's addrKey, when the query is one
// areaLimitFor budgets: below the feeder tier, from a token without its own request limit. /v1/vessels and the
// /mcp area tools both count here, so the second is not a way around the first.
func countDistinctBoxes(ctx context.Context, addr string, boxes []bbox, c *Claims) {
	if addr == "" || len(boxes) == 0 || areaLimitFor(c) == nil || c.RPM != nil {
		return
	}
	items := make([]uint64, len(boxes))
	for i, b := range boxes {
		items[i] = boxItem(b)
	}
	n, _ := distinctBoxes.count(addr, tierOf(c), time.Now(), items...)
	noteDistinct(ctx, n)
}

// mcpCountBoxes is countDistinctBoxes for an /mcp tool call.
func mcpCountBoxes(ctx context.Context, boxes []bbox) {
	addr, _ := ctx.Value(mcpAddrKey{}).(string)
	countDistinctBoxes(ctx, addr, boxes, mcpClaims(ctx))
}

// writeMetrics writes the budget's series; the metric heads come once, from writeDistinctMetrics.
func (d *distinctBudget) writeMetrics(w io.Writer, series string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch series {
	case "over", "crossings":
		m := d.over
		if series == "crossings" {
			m = d.crossings
		}
		tiers := make([]string, 0, len(m))
		for t := range m {
			tiers = append(tiers, t)
		}
		slices.Sort(tiers)
		for _, t := range tiers {
			fmt.Fprintf(w, "aiscast_distinct_%s_total{budget=%q,tier=%q} %d\n", series, d.name, t, m[t])
		}
	case "addresses":
		fmt.Fprintf(w, "aiscast_distinct_addresses{budget=%q} %d\n", d.name, len(d.addrs))
	case "evicted":
		fmt.Fprintf(w, "aiscast_distinct_evicted_total{budget=%q} %d\n", d.name, d.evicted)
	}
}

// writeDistinctMetrics writes the distinct budgets' series to /metrics.
func writeDistinctMetrics(w io.Writer) {
	budgets := []*distinctBudget{distinctTiles, distinctBoxes}
	for _, s := range []struct{ series, name, kind, help string }{
		{"over", "aiscast_distinct_over_total", "counter", "requests made while the address was past a distinct budget, which an enforced budget would refuse, by budget and tier"},
		{"crossings", "aiscast_distinct_crossings_total", "counter", "times an address went past a distinct budget, counted again only after it fell to three quarters of it, by budget and tier"},
		{"addresses", "aiscast_distinct_addresses", "gauge", "addresses a distinct budget is tracking"},
		{"evicted", "aiscast_distinct_evicted_total", "counter", "addresses a distinct budget dropped, while still counting, to make room for new ones"},
	} {
		metricHead(w, s.name, s.kind, s.help)
		for _, d := range budgets {
			d.writeMetrics(w, s.series)
		}
	}
}
