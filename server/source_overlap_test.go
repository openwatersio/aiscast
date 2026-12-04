package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSourceOverlapLosses(t *testing.T) {
	r := sourceOverlapReport{AOnly: 16747, SOnly: 266, ASOnly: 27127, Total: 58384}
	r.losses()
	if r.LossA != 16747 || r.LossS != 266 || r.LossBoth != 44140 {
		t.Fatalf("losses = %d, %d, %d", r.LossA, r.LossS, r.LossBoth)
	}
	if r.LossPct < 75.60 || r.LossPct > 75.61 {
		t.Fatalf("combined loss percentage = %f", r.LossPct)
	}
}

func TestSourceOverlapSingleFlight(t *testing.T) {
	path := t.TempDir() + "/lock"
	first, err := lockSourceOverlap(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := lockSourceOverlap(path); err == nil {
		second.Close()
		t.Fatal("a concurrent report acquired the lock")
	}
	first.Close()
	third, err := lockSourceOverlap(path)
	if err != nil {
		t.Fatalf("the lock remains held after close: %v", err)
	}
	third.Close()
}

func TestSourceOverlapQueryIsFixedAndReadOnly(t *testing.T) {
	if !strings.Contains(sourceOverlapDSN, "readonly=1") {
		t.Fatal("source-overlap connection is not read-only")
	}
	upper := strings.ToUpper(sourceOverlapQuery)
	for _, word := range []string{"INSERT ", "ALTER ", "DROP ", "DELETE ", "TRUNCATE ", "CREATE "} {
		if strings.Contains(upper, word) {
			t.Fatalf("source-overlap query contains %q", word)
		}
	}
	for _, table := range []string{"station_vessels", "station_versions", "station_own", "history_loads"} {
		if !strings.Contains(sourceOverlapQuery, table) {
			t.Fatalf("source-overlap query does not account for %s", table)
		}
	}
}

func TestSourceOverlapQuery(t *testing.T) {
	url := os.Getenv("CLICKHOUSE_TEST_URL")
	if url == "" {
		t.Skip("CLICKHOUSE_TEST_URL is not set")
	}
	ctx := context.Background()
	db := fmt.Sprintf("aiscast_overlap_test_%d", time.Now().UnixNano())
	conn, err := openClickHouse(ctx, strings.TrimRight(url, "/")+"/"+db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.conn.Exec(context.Background(), "DROP DATABASE "+db); conn.conn.Close() })

	hour := time.Now().UTC().Add(-time.Hour).Truncate(time.Hour)
	built := time.Now().UTC().Truncate(time.Millisecond)
	if err := conn.conn.Exec(ctx, "INSERT INTO "+db+".station_versions (hour, built) VALUES (?, ?)", hour, built); err != nil {
		t.Fatal(err)
	}
	type heard struct {
		station, source string
		mmsi            uint32
	}
	rows := []heard{
		{"aishub", "aishub", 257000001},
		{"aisstream", "aisstream", 257000002},
		{"aishub", "aishub", 257000003}, {"aisstream", "aisstream", 257000003},
		{"aishub", "aishub", 257000004}, {"station:r", "station", 257000004},
		{"aisstream", "aisstream", 257000005}, {"station:r", "station", 257000005},
		{"aishub", "aishub", 257000006}, {"aisstream", "aisstream", 257000006}, {"station:r", "station", 257000006},
		{"station:r", "station", 257000007},
		{"marinecadastre", "marinecadastre", 257000008},
		{"station:own", "station", 257000009},
	}
	for _, row := range rows {
		if err := conn.conn.Exec(ctx, "INSERT INTO "+db+".station_vessels "+
			"(hour, station, source, mmsi, receptions, last_ts, built) VALUES (?, ?, ?, ?, 1, ?, ?)",
			hour, row.station, row.source, row.mmsi, hour.Add(time.Minute), built); err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.conn.Exec(ctx, "INSERT INTO "+db+".history_loads (source, file, day, loaded) VALUES ('marinecadastre', 'day.csv', today(), now64(3))"); err != nil {
		t.Fatal(err)
	}
	if err := conn.conn.Exec(ctx, "INSERT INTO "+db+".station_own (hour, station, mmsi, last_ts) VALUES (?, 'station:own', 257000009, ?)", hour, hour.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	var r sourceOverlapReport
	query := strings.ReplaceAll(sourceOverlapQuery, "aiscast.", db+".")
	err = conn.conn.QueryRow(ctx, query).Scan(
		&r.WindowStart, &r.WindowEnd,
		&r.AOnly, &r.SOnly, &r.ASOnly, &r.AR, &r.SR, &r.AllThree, &r.ROnly, &r.Total,
		&r.DistinctA, &r.DistinctS, &r.DistinctR,
		&r.ASOverlapTotal, &r.ASOverlapLost,
	)
	if err != nil {
		t.Fatal(err)
	}
	if r.AOnly != 1 || r.SOnly != 1 || r.ASOnly != 1 || r.AR != 1 || r.SR != 1 || r.AllThree != 1 || r.ROnly != 1 || r.Total != 7 {
		t.Fatalf("partition = %+v", r)
	}
	if r.DistinctA != 4 || r.DistinctS != 4 || r.DistinctR != 4 || r.ASOverlapTotal != 2 || r.ASOverlapLost != 1 {
		t.Fatalf("totals = %+v", r)
	}
}
