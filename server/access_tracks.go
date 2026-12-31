package main

// What a track answer held, on its request's access line: how many positions, and from which days (README: Track answers).

import (
	"context"
	"net/http"
	"strconv"
	"time"
)

// accessTrack counts one track answer from the positions in it, never from the range asked for.
type accessTrack struct {
	Vessel       string   `json:"vessel"`      // keyed hash of the MMSI, the same over HTTP and MCP
	AskedOlder   bool     `json:"asked_older"` // the range reached past the last 48 hours, as olderHistory has it
	Points       int      `json:"points"`
	Days         int      `json:"days"`          // UTC dates with a position
	OlderDays    int      `json:"older_days"`    // of them, those with a position over 48 hours old: the first of dates
	Dates        []string `json:"dates"`         // oldest first; 2026-12-01/2026-12-05 is five dates running, each with a position
	Minutes      int      `json:"minutes"`       // UTC minutes with a position, whether the vessel moved or sat still
	OlderMinutes int      `json:"older_minutes"` // of them, those with a position over 48 hours old
	IntervalS    float64  `json:"interval_s"`    // the step the positions were read at; 0 is every position
	Simplified   bool     `json:"simplified"`    // then thinned by shape, not evenly
}

// noteTrack notes the answer s to q, on a server that logs them. now is when the request was read, so the 48 hours
// do not move while it waits its turn.
func (p *Pipeline) noteTrack(ctx context.Context, q trackRequest, s shape, now time.Time) {
	if !p.accessTracks || p.access.dir == "" {
		return
	}
	n, ok := ctx.Value(accessNoteKey{}).(*accessNote)
	if !ok {
		return
	}
	t := accessTrack{Vessel: accessHash("mmsi\x00" + strconv.FormatUint(uint64(q.mmsi), 10)), AskedOlder: olderHistory(q.from, now),
		IntervalS: q.interval.Truncate(time.Millisecond).Seconds(), Simplified: s.simplified}
	t.count(s.points, now.Add(-trackWindow))
	n.mu.Lock()
	n.tracks = append(n.tracks, t)
	n.mu.Unlock()
}

// count reads points, oldest first, into t. A date or a minute is older when it holds a position from before cutoff.
func (t *accessTrack) count(points []trackPoint, cutoff time.Time) {
	const day = 24 * 60 * 60
	name := func(d int64) string { return time.Unix(d*day, 0).UTC().Format(time.DateOnly) }
	t.Points, t.Dates = len(points), []string{}
	var first, last, minute int64 // the run of dates being read, and the minute
	run := func() {
		switch {
		case t.Days == 0:
		case first == last:
			t.Dates = append(t.Dates, name(first))
		default:
			t.Dates = append(t.Dates, name(first)+"/"+name(last))
		}
	}
	for _, pt := range points {
		at := pt.ts.Unix()
		if d := at / day; t.Days == 0 || d != last {
			if t.Days == 0 || d != last+1 {
				run()
				first = d
			}
			last = d
			t.Days++
		}
		if m := at / 60; t.Minutes == 0 || m != minute {
			minute = m
			t.Minutes++
		}
		if pt.ts.Before(cutoff) {
			t.OlderDays, t.OlderMinutes = t.Days, t.Minutes
		}
	}
	run()
}

// addTracks puts the answers noted for a request on its line. incomplete says the server could not write all of the
// answer or the caller had gone before it did; without it the bytes were written, which is not proof they arrived.
func (l *accessLine) addTracks(ctx context.Context, n *accessNote) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.tracks) == 0 || l.Method == http.MethodHead { // its body is never sent
		return
	}
	l.Tracks = n.tracks
	l.Incomplete = n.writeFailed || l.Bytes == 0 || ctx.Err() != nil
}
