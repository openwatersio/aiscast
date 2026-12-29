package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	loggedSubscription = `{"t":"2026-12-27T13:00:00Z","method":"GET","route":"/v1/stream#subscribe","path":"/v1/stream","query":"bbox=59.0%2C10.0%2C60.0%2C11.0&imo=9241061&mmsi=257000001%2C257000002","status":101,"ms":0,"bytes":0,"client":"0123456789abcdef"}`
	loggedStream       = `{"t":"2026-12-27T13:00:00Z","method":"GET","route":"/v1/stream","path":"/v1/stream","query":"mmsi=257000001&snapshot=1","status":200,"ms":12.5,"bytes":900}`
	loggedVessels      = `{"t":"2026-12-27T13:00:00Z","method":"GET","route":"/v1/vessels","path":"/v1/vessels","query":"mmsi=257000001","status":200,"ms":1.5,"bytes":90}`
)

// findOne places 257000001, and the vessel that reports IMO 9241061, and nothing else.
func findOne(q recordQuery) ([]record, error) {
	v := &vessel{IMO: 9241061, HasPos: true, Lat: 48.4, Lon: -123.5}
	if len(q.mmsis) > 0 && q.mmsis[0] != 257000001 {
		return nil, nil
	}
	return []record{{mmsi: 257000001, v: v}}, nil
}

func TestConvertSubscriptionLine(t *testing.T) {
	out, changed, err := convertSubscriptionLine([]byte(loggedSubscription), findOne)
	var l accessLine
	if err != nil || !changed || json.Unmarshal(out, &l) != nil {
		t.Fatalf("changed %v, %v: %s", changed, err, out)
	}
	if want := map[string]int{"48,-124": 2}; l.Vessels != 3 || l.Unplaced != 1 || !maps.Equal(l.Cells, want) {
		t.Errorf("%d vessels, %d unplaced, cells %v", l.Vessels, l.Unplaced, l.Cells)
	}
	if l.Query != "bbox=59.0%2C10.0%2C60.0%2C11.0" || l.T != "2026-12-27T13:00:00Z" || l.Client != "0123456789abcdef" || l.Truncated {
		t.Errorf("another field changed: %s", out)
	}
	if again, changed, err := convertSubscriptionLine(out, findOne); err != nil || changed || !bytes.Equal(again, out) {
		t.Errorf("converting twice changed %s to %s, %v", out, again, err)
	}

	cut := strings.Replace(loggedSubscription, `"client"`, `"truncated":true,"client"`, 1)
	if out, _, _ := convertSubscriptionLine([]byte(cut), findOne); !bytes.Contains(out, []byte(`"truncated":true`)) {
		t.Errorf("truncated was lost: %s", out)
	}

	out, changed, err = convertSubscriptionLine([]byte(loggedStream), findOne)
	if err != nil || !changed || bytes.Contains(out, []byte("257000001")) || bytes.Contains(out, []byte("vessels")) || !bytes.Contains(out, []byte(`"query":"snapshot=1"`)) {
		t.Errorf("stream request: changed %v, %v: %s", changed, err, out)
	}
	if out, changed, err := convertSubscriptionLine([]byte(loggedVessels), findOne); err != nil || changed || string(out) != loggedVessels {
		t.Errorf("an ordinary request changed: %v, %v: %s", changed, err, out)
	}

	junk := strings.Replace(loggedStream, "mmsi=257000001", "mmsi=257000001+x", 1) // a refused request is logged as it was sent
	if out, changed, err := convertSubscriptionLine([]byte(junk), findOne); err != nil || !changed || bytes.Contains(out, []byte("257000001")) {
		t.Errorf("a refused stream: changed %v, %v: %s", changed, err, out)
	}

	unreadable := func(recordQuery) ([]record, error) { return nil, errors.New("unreadable") }
	if _, _, err := convertSubscriptionLine([]byte(loggedSubscription), unreadable); err == nil {
		t.Error("a line whose vessels could not be placed was converted")
	}
	if _, _, err := convertSubscriptionLine([]byte(`{"t":`), findOne); err == nil {
		t.Error("a broken line was converted")
	}
}

func TestConvertSubscriptionHour(t *testing.T) {
	gz := func(lines ...string) []byte {
		var b bytes.Buffer
		w := gzip.NewWriter(&b)
		io.WriteString(w, strings.Join(lines, "\n")+"\n")
		w.Close()
		return b.Bytes()
	}
	hour := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	const key = "access/v1/2026/12/27/13.gz"
	for name, c := range map[string]struct {
		stored         []byte
		local, dry     bool
		status         string
		changed        int
		uploads, fails bool
	}{
		"converts":         {stored: gz(loggedSubscription, loggedVessels, loggedStream), status: "converted", changed: 2, uploads: true},
		"dry run":          {stored: gz(loggedSubscription), dry: true, status: "would convert", changed: 1},
		"nothing to do":    {stored: gz(loggedVessels), status: "unchanged"},
		"no such hour":     {status: "no log"},
		"still on disk":    {stored: gz(loggedSubscription), local: true, fails: true},
		"a broken line":    {stored: gz(loggedSubscription, `{"t":`), fails: true},
		"a cut-off object": {stored: gz(loggedSubscription)[:60], fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			var put []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/b/"+key || c.stored == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if r.Method == http.MethodPut {
					put, _ = io.ReadAll(r.Body)
					return
				}
				w.Write(c.stored)
			}))
			defer srv.Close()
			dir := t.TempDir()
			if c.local {
				path := filepath.Join(dir, filepath.FromSlash(key))
				os.MkdirAll(filepath.Dir(path), 0o755)
				os.WriteFile(path, c.stored, 0o644)
			}
			s3 := &s3Client{endpoint: srv.URL, bucket: "b", region: "auto", accessKey: "k", secretKey: "s"}
			status, changed, err := convertSubscriptionHour(s3, dir, hour, findOne, c.dry)
			if (err != nil) != c.fails || !c.fails && (status != c.status || changed != c.changed) {
				t.Fatalf("%q, %d changed, %v", status, changed, err)
			}
			if (put != nil) != c.uploads {
				t.Fatalf("uploaded %d bytes", len(put))
			}
			if !c.uploads {
				return
			}
			zr, err := gzip.NewReader(bytes.NewReader(put))
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(zr)
			lines := strings.Split(strings.TrimSuffix(string(body), "\n"), "\n")
			if err != nil || len(lines) != 3 || lines[1] != loggedVessels || strings.Contains(lines[0]+lines[2], "257000001") {
				t.Errorf("uploaded %v:\n%s", err, body)
			}
		})
	}
}

// The command runs beside the live server, whose newest writes are still in the write-ahead log.
func TestReadOnlyRecordSeesALiveWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vessels.db")
	live, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer live.db.Close()
	now := time.Now()
	if err := live.upsert([]record{{mmsi: 257000001, firstSeen: now, v: &vessel{HasPos: true, Lat: 48.4, Lon: -123.5, Seen: now, PosAt: now}}}); err != nil {
		t.Fatal(err)
	}
	ro, err := openRecordReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.db.Close()
	cells, unplaced, err := placeVessels(ro.find, []uint32{257000001}, []uint32{9241061})
	if err != nil || cells["48,-124"] != 1 || unplaced != 1 {
		t.Errorf("cells %v, %d unplaced, %v", cells, unplaced, err)
	}
	if err := ro.upsert([]record{{mmsi: 257000002, firstSeen: now, v: &vessel{Seen: now}}}); err == nil {
		t.Error("the read-only record took a write")
	}
	if _, err := openRecordReadOnly(path + ".missing"); err == nil {
		t.Error("a missing record opened")
	}
}

func TestConvertSubscriptionHours(t *testing.T) {
	now := time.Date(2026, 12, 28, 2, 30, 0, 0, time.UTC)
	hours, err := subscriptionHours("2026-12-27T22", "2026-12-27T23", now)
	if err != nil || len(hours) != 2 || hours[1].Hour() != 23 {
		t.Errorf("%v, %v", hours, err)
	}
	for _, r := range [][2]string{{"", "2026-12-27T23"}, {"2026-12-27T22", ""}, {"2026-12-27T23", "2026-12-27T22"}, {"2026-12-27T22", "2026-12-28T00"}} {
		if hours, err := subscriptionHours(r[0], r[1], now); err == nil {
			t.Errorf("%v gave %v", r, hours)
		}
	}
}
