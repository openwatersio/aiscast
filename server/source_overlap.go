package main

// aiscast source-overlap: one fixed, read-only report of the vessels at risk when AISHub and aisstream
// disappear together. The ops account may run this command through one exact sudo rule; it cannot reach
// ClickHouse itself. Keep the connection read-only and the query fixed here.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"syscall"
	"time"
)

const (
	sourceOverlapDSN      = "clickhouse://127.0.0.1:9000/aiscast?readonly=1&max_execution_time=60&max_threads=2"
	sourceOverlapLockPath = "/var/lib/aiscast/source-overlap.lock"
)

const sourceOverlapQuery = `
WITH
	now64(3, 'UTC') AS window_end,
	window_end - INTERVAL 24 HOUR AS window_start,
	archive_sources AS
	(
		SELECT DISTINCT source FROM aiscast.history_loads
	),
	newest_versions AS
	(
		SELECT hour, max(built) AS built
		FROM aiscast.station_versions
		WHERE hour >= toStartOfHour(window_start) AND hour < window_end
		GROUP BY hour
	),
	own_vessels AS
	(
		SELECT DISTINCT station, mmsi
		FROM aiscast.station_own
		WHERE hour >= toStartOfHour(window_start) - INTERVAL 1 HOUR
		  AND last_ts >= window_start AND last_ts < window_end
	),
	presence AS
	(
		SELECT
			sv.mmsi,
			max(sv.source = 'aishub') AS a,
			max(sv.source = 'aisstream') AS s,
			max(sv.source NOT IN ('aishub', 'aisstream')
				AND sv.source NOT IN (SELECT source FROM archive_sources)) AS r
		FROM aiscast.station_vessels AS sv
		INNER JOIN newest_versions AS nv USING (hour, built)
		LEFT ANTI JOIN own_vessels AS own USING (station, mmsi)
		WHERE sv.hour >= toStartOfHour(window_start)
		  AND sv.hour < window_end
		  AND sv.last_ts >= window_start
		  AND sv.last_ts < window_end
		GROUP BY sv.mmsi
		HAVING a OR s OR r
	)
SELECT
	window_start,
	window_end,
	countIf(a = 1 AND s = 0 AND r = 0),
	countIf(a = 0 AND s = 1 AND r = 0),
	countIf(a = 1 AND s = 1 AND r = 0),
	countIf(a = 1 AND s = 0 AND r = 1),
	countIf(a = 0 AND s = 1 AND r = 1),
	countIf(a = 1 AND s = 1 AND r = 1),
	countIf(a = 0 AND s = 0 AND r = 1),
	count(),
	countIf(a = 1),
	countIf(s = 1),
	countIf(r = 1),
	countIf(a = 1 AND s = 1),
	countIf(a = 1 AND s = 1 AND r = 0)
FROM presence`

type sourceOverlapReport struct {
	WindowStart time.Time `json:"window_start"`
	WindowEnd   time.Time `json:"window_end"`

	AOnly    uint64 `json:"aishub_only"`
	SOnly    uint64 `json:"aisstream_only"`
	ASOnly   uint64 `json:"aishub_aisstream_only"`
	AR       uint64 `json:"aishub_retained"`
	SR       uint64 `json:"aisstream_retained"`
	AllThree uint64 `json:"all_three"`
	ROnly    uint64 `json:"retained_only"`
	Total    uint64 `json:"total_union"`

	DistinctA uint64 `json:"distinct_aishub"`
	DistinctS uint64 `json:"distinct_aisstream"`
	DistinctR uint64 `json:"distinct_retained"`

	ASOverlapTotal uint64 `json:"aishub_aisstream_overlap_total"`
	ASOverlapLost  uint64 `json:"aishub_aisstream_overlap_lost"`

	LossA    uint64  `json:"loss_if_aishub_disappears"`
	LossS    uint64  `json:"loss_if_aisstream_disappears"`
	LossBoth uint64  `json:"loss_if_both_disappear"`
	LossAPct float64 `json:"loss_aishub_pct"`
	LossSPct float64 `json:"loss_aisstream_pct"`
	LossPct  float64 `json:"loss_both_pct"`
}

func (r *sourceOverlapReport) losses() {
	r.LossA = r.AOnly
	r.LossS = r.SOnly
	r.LossBoth = r.AOnly + r.SOnly + r.ASOnly
	if r.Total != 0 {
		r.LossAPct = 100 * float64(r.LossA) / float64(r.Total)
		r.LossSPct = 100 * float64(r.LossS) / float64(r.Total)
		r.LossPct = 100 * float64(r.LossBoth) / float64(r.Total)
	}
}

func lockSourceOverlap(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another source-overlap report is running: %w", err)
	}
	return f, nil
}

func runSourceOverlap(args []string) {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "usage: aiscast source-overlap")
		os.Exit(2)
	}
	lock, err := lockSourceOverlap(sourceOverlapLockPath)
	if err != nil {
		log.Fatalf("source-overlap: %v", err)
	}
	defer func() {
		syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		lock.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 70*time.Second)
	defer cancel()
	c, err := dialClickHouse(sourceOverlapDSN)
	if err != nil {
		log.Fatalf("source-overlap: %v", err)
	}
	defer c.conn.Close()

	var r sourceOverlapReport
	err = c.conn.QueryRow(ctx, sourceOverlapQuery).Scan(
		&r.WindowStart, &r.WindowEnd,
		&r.AOnly, &r.SOnly, &r.ASOnly, &r.AR, &r.SR, &r.AllThree, &r.ROnly, &r.Total,
		&r.DistinctA, &r.DistinctS, &r.DistinctR,
		&r.ASOverlapTotal, &r.ASOverlapLost,
	)
	if err != nil {
		log.Fatalf("source-overlap: %v", err)
	}
	r.losses()
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(r); err != nil {
		log.Fatalf("source-overlap: %v", err)
	}
}
