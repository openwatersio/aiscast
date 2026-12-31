package main

import (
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

func trackUsageEnabled(dir string) bool { return dir != "" && os.Getenv("ACCESS_TRACK_USAGE") == "1" }

func measureTrack(q trackRequest, s shape, now time.Time) *trackUsage {
	u := &trackUsage{Vessel: usageID("vessel", strconv.FormatUint(uint64(q.mmsi), 10)),
		FirstDay: utcDay(q.from), Points: len(s.points), StepMS: q.interval.Milliseconds(), Simplified: q.shape, More: s.more}
	if !olderHistory(q.from, now) {
		return u
	}
	// The endpoint includes both endpoints. A point exactly 48 hours old
	// is recent, even if the same UTC date also contains older positions.
	cutoff := now.Add(-trackWindow)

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
