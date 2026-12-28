package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// runConvertSubscriptions is `aiscast convert-subscriptions`: it replaces the vessels named on the stream lines of
// uploaded access log hours with counts by cell, as follow writes them.
func runConvertSubscriptions(args []string) {
	fset := flag.NewFlagSet("convert-subscriptions", flag.ExitOnError)
	fromS := fset.String("from", "", "first hour to convert, YYYY-MM-DDTHH UTC")
	toS := fset.String("to", "", "last hour to convert, YYYY-MM-DDTHH UTC")
	dry := fset.Bool("dry-run", false, "say what would change without uploading anything")
	fset.Parse(args)
	hours, err := subscriptionHours(*fromS, *toS, time.Now())
	if err != nil {
		log.Fatalf("convert-subscriptions: %v", err)
	}
	s3, dir := accessStoreFromEnv(), accessDir()
	if s3 == nil || dir == "" {
		log.Fatal("convert-subscriptions: ACCESS_BUCKET and its credentials are required")
	}
	// From the wrong directory a relative ACCESS_DIR would hide the hours still on disk.
	if _, err := os.Stat(filepath.Join(dir, accessPrefix)); err != nil {
		log.Fatalf("convert-subscriptions: the server's ACCESS_DIR is required: %v", err)
	}
	st, err := openRecordReadOnly(env("STORE", "aiscast.db"))
	if err != nil {
		log.Fatalf("convert-subscriptions: reading the vessel record: %v", err)
	}
	defer st.db.Close()
	failed := false
	for _, h := range hours {
		status, changed, err := convertSubscriptionHour(s3, dir, h, st.find, *dry)
		if err != nil {
			failed = true
			fmt.Printf("%s FAILED: %v\n", accessKey(h), err)
			continue
		}
		fmt.Printf("%s %s, %d lines\n", accessKey(h), status, changed)
	}
	if failed {
		os.Exit(1)
	}
}

// openRecordReadOnly leaves the live server the record's one writer, where openStore would also write.
func openRecordReadOnly(path string) (*store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	st := &store{db: db}
	if _, _, err := st.get(0); err != nil {
		db.Close()
		return nil, err
	}
	return st, nil
}

// subscriptionHours are the hours from through to, refused when the server may still reopen the last.
func subscriptionHours(from, to string, now time.Time) ([]time.Time, error) {
	const layout = "2006-01-02T15"
	first, err := time.Parse(layout, from)
	if err != nil {
		return nil, fmt.Errorf("-from: %w", err)
	}
	last, err := time.Parse(layout, to)
	if err != nil {
		return nil, fmt.Errorf("-to: %w", err)
	}
	if last.Before(first) {
		return nil, errors.New("-to is before -from")
	}
	if now.Before(last.Add(time.Hour + archiveGrace)) {
		return nil, fmt.Errorf("the server may still write to %s", to)
	}
	var hours []time.Time
	for h := first; !h.After(last); h = h.Add(time.Hour) {
		hours = append(hours, h)
	}
	return hours, nil
}

// convertSubscriptionHour converts one uploaded hour whole, or leaves it as it was.
func convertSubscriptionHour(s3 *s3Client, dir string, hour time.Time, find func(recordQuery) ([]record, error), dry bool) (status string, changed int, err error) {
	key := accessKey(hour)
	// The sweep uploads a file larger than its object, which would put the original back.
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(key))); err == nil {
		return "", 0, errors.New("still on disk; run again once the sweep has removed it")
	} else if !os.IsNotExist(err) {
		return "", 0, err
	}
	if size, err := s3.size(key); err != nil {
		return "", 0, err
	} else if size < 0 {
		return "no log", 0, nil
	}
	tmp, err := os.MkdirTemp("", "convert-subscriptions-")
	if err != nil {
		return "", 0, err
	}
	defer os.RemoveAll(tmp)
	in, out := filepath.Join(tmp, "in.gz"), filepath.Join(tmp, "out.gz")
	if err := s3.get(key, in); err != nil {
		return "", 0, err
	}
	if changed, err = convertSubscriptionFile(in, out, find); err != nil {
		return "", 0, err
	}
	switch {
	case changed == 0:
		return "unchanged", 0, nil
	case dry:
		return "would convert", changed, nil
	}
	return "converted", changed, s3.put(key, out)
}

func convertSubscriptionFile(in, out string, find func(recordQuery) ([]record, error)) (changed int, err error) {
	src, err := os.Open(in)
	if err != nil {
		return 0, err
	}
	defer src.Close()
	zr, err := gzip.NewReader(src)
	if err != nil {
		return 0, err
	}
	dst, err := os.Create(out)
	if err != nil {
		return 0, err
	}
	defer dst.Close()
	zw := gzip.NewWriter(dst)
	lines := bufio.NewReader(zr) // not a Scanner, whose line limit a long vessel list can pass
	for n := 1; ; n++ {
		line, readErr := lines.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return 0, readErr
		}
		if body := bytes.TrimSuffix(line, []byte("\n")); len(body) > 0 {
			converted, did, err := convertSubscriptionLine(body, find)
			if err != nil {
				return 0, fmt.Errorf("line %d: %w", n, err)
			}
			if did {
				changed++
			}
			if _, err := zw.Write(append(converted, '\n')); err != nil {
				return 0, err
			}
		}
		if readErr == io.EOF {
			break
		}
	}
	if err := zw.Close(); err != nil {
		return 0, err
	}
	return changed, dst.Close()
}

// convertSubscriptionLine returns a line that names no vessels as it came.
func convertSubscriptionLine(b []byte, find func(recordQuery) ([]record, error)) (out []byte, changed bool, err error) {
	var l accessLine
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, false, err
	}
	q, err := url.ParseQuery(l.Query)
	if err != nil {
		return nil, false, err
	}
	mmsiList, imoList, before := q.Get("mmsi"), q.Get("imo"), len(q)
	dropVessels(l.Route, q)
	if len(q) == before {
		return b, false, nil
	}
	l.Query = q.Encode()
	if strings.HasSuffix(l.Route, subscribeSuffix) {
		mmsis, err := loggedIDs(mmsiList)
		if err != nil {
			return nil, false, err
		}
		imos, err := loggedIDs(imoList)
		if err != nil {
			return nil, false, err
		}
		// follow logs a line without its cells when the record can't be read, which here would lose them for good.
		var findErr error
		l.follow(func(q recordQuery) ([]record, error) {
			recs, err := find(q)
			findErr = errors.Join(findErr, err)
			return recs, err
		}, mmsis, imos)
		if findErr != nil {
			return nil, false, findErr
		}
	}
	out, err = json.Marshal(l)
	return out, true, err
}

func loggedIDs(list string) (ids []uint32, err error) {
	if list == "" {
		return nil, nil
	}
	for _, s := range strings.Split(list, ",") {
		n, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			return nil, err
		}
		ids = append(ids, uint32(n))
	}
	return ids, nil
}
