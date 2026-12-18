package main

// AISHub history: decoded daily snapshots published by AISDataPortal. The uploader labels the Hugging Face
// dataset Apache-2.0, but it cannot relicense the AISHub data. Rows therefore keep the AISHub source kind,
// terms, and attribution as aishub:history, separate from live aishub rows so either can be purged or replayed
// without changing the other. AISHUB_HISTORY turns the one-time corpus load on.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	aishubHistoryRevision = "952f8df5c2f59a0461444419ad5f4cb8c8d4259c"
	aishubHistoryAPI      = "https://huggingface.co/api/datasets/AISDataPortal/DB/tree/" + aishubHistoryRevision
	aishubHistoryResolve  = "https://huggingface.co/datasets/AISDataPortal/DB/resolve/" + aishubHistoryRevision
	aishubHistoryFile     = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})_ais\.parquet$`)
	aishubHistoryNext     = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="next"`)
	aishubHistoryExpected = struct {
		files, before, overlap int
		first, last            string
	}{290, 220, 70, "2025-08-21", "2026-10-28"}
	aishubHistoryKnownBad = map[string]string{
		"2025-08-22_ais.parquet": "ef49c103bdf91125dc2d3ac41ebcf1c575cfc19962fc34dafd4210acbf76eec8",
		"2025-08-23_ais.parquet": "39fb300b718f7e38e00268c0096d5d3a5391d9a2c3c5851f79cc14b455394638",
		"2025-08-24_ais.parquet": "f7841c6401fb5248300e8be440af8ec92802c3a840fab03bbf67604e12534a4c",
	}
)

// The corpus has used integers and floats, nanosecond and microsecond timestamps, ordinary and large strings,
// and nullable provider-error columns. Reading the useful columns into one nullable schema accepts those physical
// variations; input_format_skip_unknown_fields ignores "Too frequent requests!" and "Blocked account!".
const aishubHistoryColumns = `MMSI Nullable(Float64), TSTAMP Nullable(DateTime64(9, 'UTC')), LATITUDE Nullable(Float64),
	LONGITUDE Nullable(Float64), COG Nullable(Float64), SOG Nullable(Float64), HEADING Nullable(Float64), NAVSTAT Nullable(Float64),
	IMO Nullable(Float64), NAME Nullable(String), CALLSIGN Nullable(String), TYPE Nullable(Float64), A Nullable(Float64), B Nullable(Float64),
	C Nullable(Float64), D Nullable(Float64), DRAUGHT Nullable(Float64), DEST Nullable(String), ETA Nullable(String)`

func aishubHistory(from time.Time) historySource {
	return historySource{name: "aishub:history", table: "aishub_history", from: from, read: aishubHistoryRead, list: aishubHistoryList}
}

func aishubHistoryFrom() time.Time {
	if t, err := time.Parse("2006-01-02", os.Getenv("AISHUB_HISTORY_FROM")); err == nil {
		return t
	}
	return time.Date(2025, 8, 21, 0, 0, 0, 0, time.UTC)
}

func aishubHistoryRead(f historyFile) string {
	return aishubHistorySelect("url(" + sqlString(f.url) + ", 'Parquet', " + sqlString(aishubHistoryColumns) + ")")
}

// aishubHistorySelect validates the decoded fields before they reach the common history loader. AIS sentinels
// become the server's sentinels, invalid dimensions become absent rather than plausible sizes, and text is kept
// within the fields' AIS widths after control characters and padding are removed.
func aishubHistorySelect(from string) string {
	clean := func(column string, width int) string {
		return fmt.Sprintf("substringUTF8(trimBoth(replaceRegexpAll(coalesce(%s, ''), '[\\x00-\\x1f\\x7f]', '')), 1, %d)", column, width)
	}
	finiteInt := func(column string, min, max int) string {
		return fmt.Sprintf("coalesce(%s IS NOT NULL AND isFinite(%s) AND %s = trunc(%s) AND %s BETWEEN %d AND %d, false)", column, column, column, column, column, min, max)
	}
	return `SELECT
		assumeNotNull(if(` + finiteInt("MMSI", 0, 999999999) + `, toUInt32(MMSI), 0)) AS mmsi,
		assumeNotNull(toDateTime64(coalesce(TSTAMP, toDateTime64(0, 9, 'UTC')), 3, 'UTC')) AS ts,
		toInt32(round(if(LATITUDE IS NULL OR NOT isFinite(LATITUDE) OR abs(LATITUDE) > 90, 91, LATITUDE) * 600000)) AS lat6,
		toInt32(round(if(LONGITUDE IS NULL OR NOT isFinite(LONGITUDE) OR abs(LONGITUDE) > 180, 181, LONGITUDE) * 600000)) AS lon6,
		if(SOG IS NULL OR NOT isFinite(SOG) OR SOG < 0 OR round(SOG * 10) >= 1023, 1023, toUInt16(round(SOG * 10))) AS sog10,
		if(COG IS NULL OR NOT isFinite(COG) OR COG < 0 OR round(COG * 10) >= 3600, 3600, toUInt16(round(COG * 10))) AS cog10,
		if(` + finiteInt("HEADING", 0, 359) + `, toUInt16(HEADING), 511) AS heading,
		if(` + finiteInt("NAVSTAT", 0, 14) + `, toUInt8(NAVSTAT), 15) AS navstat,
		` + clean("NAME", 20) + ` AS name, ` + clean("CALLSIGN", 7) + ` AS callsign,
		if(` + finiteInt("IMO", 1000000, 9999999) + `, toUInt32(IMO), 0) AS imo,
		if(` + finiteInt("TYPE", 0, 99) + `, toUInt8(TYPE), 0) AS ship_type,
		if(` + finiteInt("A", 0, 511) + ` AND ` + finiteInt("B", 0, 511) + ` AND A + B <= 1022, toUInt16(A + B), 0) AS length,
		if(` + finiteInt("C", 0, 63) + ` AND ` + finiteInt("D", 0, 63) + ` AND C + D <= 126, toUInt16(C + D), 0) AS beam,
		if(DRAUGHT IS NULL OR NOT isFinite(DRAUGHT) OR DRAUGHT <= 0 OR DRAUGHT > 25.5, 0, toUInt16(round(DRAUGHT * 10))) AS draught10,
		` + clean("DEST", 20) + ` AS destination,
		if(` + finiteInt("A", 0, 511) + `, toUInt16(A), 0) AS to_bow,
		if(` + finiteInt("B", 0, 511) + `, toUInt16(B), 0) AS to_stern,
		if(` + finiteInt("C", 0, 63) + `, toUInt8(C), 0) AS to_port,
		if(` + finiteInt("D", 0, 63) + `, toUInt8(D), 0) AS to_starboard,
		if(match(coalesce(ETA, ''), '^((0[13578]|1[02])-(0[1-9]|[12][0-9]|3[01])|(0[469]|11)-(0[1-9]|[12][0-9]|30)|02-(0[1-9]|1[0-9]|2[0-9])) ([01][0-9]|2[0-3]):[0-5][0-9]$'), ETA, '') AS eta
	FROM ` + from + `
	SETTINGS input_format_skip_unknown_fields = 1, max_http_get_redirects = 5`
}

type aishubHistoryEntry struct {
	Type string `json:"type"`
	Path string `json:"path"`
	OID  string `json:"oid"`
	Size int64  `json:"size"`
	LFS  *struct {
		OID  string `json:"oid"`
		Size int64  `json:"size"`
	} `json:"lfs"`
}

// aishubHistoryList walks every page. Missing dates are gaps, not fabricated empty files. A corrupt listed file
// is returned too: its failed attempt is recorded incomplete in history_loads and retried if upstream corrects it.
func aishubHistoryList(ctx context.Context) ([]historyFile, error) {
	next := aishubHistoryAPI + "?" + url.Values{"recursive": {"false"}, "expand": {"true"}, "limit": {"100"}}.Encode()
	seen := map[string]bool{}
	seenFiles := map[string]bool{}
	var files []historyFile
	for next != "" {
		if seen[next] {
			return nil, fmt.Errorf("AISHub history listing repeated %s", next)
		}
		seen[next] = true
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, next, nil)
		if err != nil {
			return nil, err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		var entries []aishubHistoryEntry
		err = json.NewDecoder(resp.Body).Decode(&entries)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("list AISHub history: %s", resp.Status)
		}
		if err != nil {
			return nil, fmt.Errorf("list AISHub history: %w", err)
		}
		for _, entry := range entries {
			m := aishubHistoryFile.FindStringSubmatch(path.Base(entry.Path))
			if entry.Type != "file" || m == nil {
				continue
			}
			if seenFiles[entry.Path] {
				return nil, fmt.Errorf("AISHub history listing repeated file %s", entry.Path)
			}
			seenFiles[entry.Path] = true
			day, err := time.Parse("2006-01-02", m[1])
			if err != nil {
				continue
			}
			size, etag := entry.Size, entry.OID
			if entry.LFS != nil {
				size, etag = entry.LFS.Size, entry.LFS.OID
			}
			files = append(files, historyFile{name: entry.Path, url: aishubHistoryResolve + "/" + entry.Path, day: day, size: size, etag: etag,
				knownBad: aishubHistoryKnownBad[entry.Path] == etag})
		}
		next = ""
		if m := aishubHistoryNext.FindStringSubmatch(resp.Header.Get("Link")); m != nil {
			next = strings.ReplaceAll(m[1], "&amp;", "&")
		}
	}
	var before, overlap int
	for _, f := range files {
		if f.day.Before(time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)) {
			before++
		} else {
			overlap++
		}
	}
	if len(files) != aishubHistoryExpected.files || before != aishubHistoryExpected.before || overlap != aishubHistoryExpected.overlap {
		return nil, fmt.Errorf("AISHub history catalog has %d files (%d before archive, %d overlapping), want %d (%d, %d)",
			len(files), before, overlap, aishubHistoryExpected.files, aishubHistoryExpected.before, aishubHistoryExpected.overlap)
	}
	slices.SortFunc(files, func(a, b historyFile) int { return a.day.Compare(b.day) })
	if files[0].day.Format("2006-01-02") != aishubHistoryExpected.first || files[len(files)-1].day.Format("2006-01-02") != aishubHistoryExpected.last {
		return nil, fmt.Errorf("AISHub history catalog spans %s through %s, want %s through %s", files[0].day.Format("2006-01-02"),
			files[len(files)-1].day.Format("2006-01-02"), aishubHistoryExpected.first, aishubHistoryExpected.last)
	}
	return files, nil
}
