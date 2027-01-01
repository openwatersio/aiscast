package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strconv"
	"time"
)

// Only the private access writer sees these fields. The date sets let an offline
// reader union overlapping requests without collecting another copy of the track.
type trackUsage struct {
	Minutes *usageMinutes `json:"minutes,omitempty"` // absent when the read could not count them

	Vessel      string  `json:"vessel"`
	FirstDay    int64   `json:"first_day"`
	Searched    int     `json:"searched"`
	Populated   []int64 `json:"populated,omitempty"`
	Points      int     `json:"points"`
	OlderPoints int     `json:"older_points"`
	StepMS      int64   `json:"step_ms"`
	Simplified  bool    `json:"simplified,omitempty"`
	More        bool    `json:"more,omitempty"`
	Incomplete  bool    `json:"incomplete,omitempty"`
}

// usageMinutes is the one-minute positions the answer carried, and those its range holds for the vessel.
type usageMinutes struct {
	ReturnedRecent int `json:"returned_recent"`
	ReturnedOlder  int `json:"returned_older"`
	CoveredRecent  int `json:"covered_recent"`
	CoveredOlder   int `json:"covered_older"`
}

func usageID(kind, value string) string {
	mac := hmac.New(sha256.New, stationSalt)
	mac.Write([]byte("track-v1\x00" + kind + "\x00" + value))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

func utcDay(t time.Time) int64 { return t.UTC().Truncate(24*time.Hour).Unix() / 86400 }

func trackUsageEnabled(dir string) bool { return dir != "" && os.Getenv("ACCESS_TRACK_USAGE") == "1" }

func measureTrack(q trackRequest, s shape, now time.Time) *trackUsage {
	u := &trackUsage{Vessel: usageID("vessel", strconv.FormatUint(uint64(q.mmsi), 10)),
		FirstDay: utcDay(q.from), Points: len(s.points), StepMS: q.interval.Milliseconds(), Simplified: q.shape, More: s.more}
	// The endpoint includes both endpoints. A point exactly 48 hours old
	// is recent, even if the same UTC date also contains older positions.
	cutoff := usageCutoff(q.from, now)
	if cover := s.cover; cover != nil && cover.counted {
		returned := countMinutes(s.points, cutoff)
		u.Minutes = &usageMinutes{returned.recent, returned.older, cover.covered.recent, cover.covered.older}
	}
	if !olderHistory(q.from, now) {
		return u
	}

	end := q.to
	if !end.Before(cutoff) {
		end = cutoff.Add(-time.Nanosecond)
	}
	u.Searched = int(utcDay(end)-u.FirstDay) + 1
	// Track points arrive in time order after downsampling and the page limit.
	for _, pt := range s.points {
		if !pt.ts.Before(cutoff) {
			break
		}
		u.OlderPoints++
		day := utcDay(pt.ts)
		if n := len(u.Populated); n == 0 || u.Populated[n-1] != day {
			u.Populated = append(u.Populated, day)
		}
	}
	return u
}

// Minutes are one-minute positions as positions_1m holds them: one a minute while a ship moves, and one every 30
// minutes for each place it sits still (chCell).
type trackMinutes struct{ recent, older int }

// trackCover asks the history read to also count the minutes its range holds, whatever step, limit, or
// simplification the answer then has. cutoff divides older minutes from recent ones.
type trackCover struct {
	cutoff  time.Time
	counted bool // the read filled covered, and set still on its positions
	covered trackMinutes
}

type trackCoverKey struct{}

// coverTrack has the history read under the returned context count its range, while track usage is on.
func (p *Pipeline) coverTrack(ctx context.Context, from, now time.Time) (context.Context, *trackCover) {
	if !p.trackUsage {
		return ctx, nil
	}
	c := &trackCover{cutoff: usageCutoff(from, now)}
	return context.WithValue(ctx, trackCoverKey{}, c), c
}

// usageCutoff is the time before which a track from from counts as older history: 48 hours ago, or never for a
// range olderHistory counts as recent, so a client whose clock runs behind reads none.
func usageCutoff(from, now time.Time) time.Time {
	if !olderHistory(from, now) {
		return time.Time{}
	}
	return now.Add(-trackWindow)
}

// countMinutes counts the minutes points fall in, each once, as chMinute and positions_1m name them. A window
// is older when it starts before cutoff.
func countMinutes(points []trackPoint, cutoff time.Time) (n trackMinutes) {
	type minute struct {
		start, latCell, lonCell int64
		still                   bool
	}
	seen := map[minute]bool{}
	for _, pt := range points {
		m, start := minute{still: pt.still}, pt.ts.Truncate(time.Minute)
		if pt.still {
			start = pt.ts.Truncate(30 * time.Minute)
			m.latCell, m.lonCell = int64(pt.lat6/6000), int64(pt.lon6/6000)
		}
		m.start = start.Unix()
		if seen[m] {
			continue
		}
		seen[m] = true
		if start.Before(cutoff) {
			n.older++
		} else {
			n.recent++
		}
	}
	return n
}

// noteMCPTrack adds a get_vessel_track call to its request's access line: what it read, or nil for a call that
// answered an error.
func (p *Pipeline) noteMCPTrack(ctx context.Context, u *trackUsage) {
	if !p.trackUsage {
		return
	}
	if n, ok := ctx.Value(accessNoteKey{}).(*accessNote); ok {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.mcpTracks = append(n.mcpTracks, u)
	}
}

// trackIncomplete marks what a request measured as not all written.
func (n *accessNote) trackIncomplete() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.track != nil {
		n.track.Incomplete = true
	}
	for _, u := range n.mcpTracks {
		if u != nil {
			u.Incomplete = true
		}
	}
}
