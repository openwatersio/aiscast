package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"time"
)

// Only the private access writer sees these fields. The date sets let an offline
// reader union overlapping requests without collecting another copy of the track.
type trackUsage struct {
	Owner       string  `json:"owner,omitempty"`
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

func usageID(kind, value string) string {
	mac := hmac.New(sha256.New, stationSalt)
	mac.Write([]byte("track-v1\x00" + kind + "\x00" + value))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

func utcDay(t time.Time) int64 { return t.UTC().Truncate(24*time.Hour).Unix() / 86400 }

func (p *Pipeline) measureTrack(cl *Claims, q trackRequest, s shape, now time.Time) *trackUsage {
	u := &trackUsage{Vessel: usageID("vessel", strconv.FormatUint(uint64(q.mmsi), 10)),
		FirstDay: utcDay(q.from), Points: len(s.points), StepMS: q.interval.Milliseconds(), Simplified: q.shape, More: s.more}
	if p.auth != nil && (cl.Role == "personal" || p.auth.isAccountToken(cl)) {
		if a := p.auth.entitlements.account(cl.Sub, now); a != nil {
			u.Owner = usageID("owner", a.id)
		}
	}
	// The endpoint includes both endpoints. A point exactly 48 hours old
	// is recent, even if the same UTC date also contains older positions.
	cutoff := now.Add(-trackWindow)
	if q.from.Before(cutoff) {
		end := q.to
		if !end.Before(cutoff) {
			end = cutoff.Add(-time.Nanosecond)
		}
		u.Searched = int(utcDay(end)-u.FirstDay) + 1
	}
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
