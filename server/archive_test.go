package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The bucket is the archive and disk is staging, so a sweep must delete only what the bucket already
// holds intact. A truncated object is the real failure mode: a PUT that dies mid-body leaves a short
// object behind, and deleting the local file on a bare existence check would lose the rest.
func TestArchiveSweep(t *testing.T) {
	dir := t.TempDir()
	stored := map[string][]byte{
		"a/stored.gz":    []byte("hello"),
		"a/truncated.gz": []byte("he"),
		"a/stub.gz":      []byte("hello there, the complete hour"),
	}
	var puts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path[len("/b/"):]
		switch r.Method {
		case http.MethodHead:
			b, ok := stored[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		case http.MethodPut:
			if key == "a/broken.gz" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			puts = append(puts, key)
		}
	}))
	defer srv.Close()

	write := func(name, body string, age time.Duration) string {
		path := filepath.Join(dir, filepath.FromSlash(name))
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		mt := time.Now().Add(-age)
		os.Chtimes(path, mt, mt)
		return path
	}

	cases := []struct {
		name, body string
		age        time.Duration
		wantGone   bool
	}{
		{"a/stored.gz", "hello", 2 * time.Hour, true},    // already in the bucket at full size
		{"a/truncated.gz", "hello", 2 * time.Hour, true}, // short object upstream, re-upload then drop
		{"a/missing.gz", "hello", 2 * time.Hour, true},   // never made it up, upload then drop
		{"a/broken.gz", "hello", 2 * time.Hour, false},   // upload fails, keep it for the next sweep
		{"a/stub.gz", "hello", 2 * time.Hour, false},     // local is a stub over a complete object: never clobber it
		{"a/recent.gz", "hello", 5 * time.Minute, false}, // left by the last shutdown: upload, but keep inside the grace window
	}
	paths := map[string]string{}
	for _, tc := range cases {
		paths[tc.name] = write(tc.name, tc.body, tc.age)
	}

	a := &archive{dir: dir, s3: &s3Client{endpoint: srv.URL, bucket: "b", region: "auto", accessKey: "k", secretKey: "s"}}
	a.sweep()

	for _, tc := range cases {
		_, err := os.Stat(paths[tc.name])
		if gone := os.IsNotExist(err); gone != tc.wantGone {
			t.Errorf("%s: deleted=%v, want %v", tc.name, gone, tc.wantGone)
		}
	}
	want := map[string]bool{"a/truncated.gz": true, "a/missing.gz": true, "a/recent.gz": true}
	for _, k := range puts {
		if !want[k] {
			t.Errorf("unexpected upload of %s", k)
		}
		delete(want, k)
	}
	for k := range want {
		t.Errorf("%s was never uploaded", k)
	}
	if got := a.staged.Load(); got != 15 { // broken, stub, and recent stay on disk
		t.Errorf("staged = %d bytes, want 15", got)
	}
	if got := a.uploadFailures.Load(); got != 1 {
		t.Errorf("upload failures = %d, want 1", got)
	}
}

// Rotation uploads but must not delete: a Reception queued across the hour boundary reopens the same
// path, and a file deleted here would come back as a stub and overwrite the complete object.
func TestArchiveCloseKeepsFileForTheSweep(t *testing.T) {
	dir := t.TempDir()
	var puts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			puts++
		}
	}))
	defer srv.Close()

	a := &archive{dir: dir, s3: &s3Client{endpoint: srv.URL, bucket: "b", region: "auto", accessKey: "k", secretKey: "s"}}
	hf := a.open("kystverket", time.Date(2026, 9, 1, 3, 0, 0, 0, time.UTC))
	if hf == nil {
		t.Fatal("open returned nil")
	}
	hf.gz.Write([]byte("line\n"))
	a.close(hf)
	a.uploads.Wait()

	if puts != 1 {
		t.Errorf("uploads = %d, want 1", puts)
	}
	if _, err := os.Stat(hf.path); err != nil {
		t.Errorf("rotation deleted %s; only the sweep may delete: %v", hf.path, err)
	}
}

// An hour file stays open until receptions pass its end by hourGrace, so when every source goes
// quiet an open file can be older than the sweep's grace period. The sweep must leave it alone: deleting it would strand the gzip footer the writer still
// owes, and the mtime check alone only happens to cover this because an idle gzip flush writes bytes.
func TestArchiveSweepSkipsOpenFiles(t *testing.T) {
	dir := t.TempDir()
	var touched []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		touched = append(touched, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	a := &archive{dir: dir, s3: &s3Client{endpoint: srv.URL, bucket: "b", region: "auto", accessKey: "k", secretKey: "s"}}
	hf := a.open("kystverket", time.Date(2026, 9, 1, 3, 0, 0, 0, time.UTC))
	if hf == nil {
		t.Fatal("open returned nil")
	}
	hf.gz.Write([]byte("line\n"))
	hf.gz.Flush()

	// Age it well past the grace window, as a source that has been silent for hours would be.
	old := time.Now().Add(-6 * time.Hour)
	os.Chtimes(hf.path, old, old)

	a.sweep()

	if _, err := os.Stat(hf.path); err != nil {
		t.Errorf("sweep deleted an open file: %v", err)
	}
	if len(touched) != 0 {
		t.Errorf("sweep touched the bucket for an open file: %v", touched)
	}

	// Once rotation hands it over, the sweep owns it again.
	a.close(hf)
	a.uploads.Wait()
	os.Chtimes(hf.path, old, old)
	a.sweep()
	if _, err := os.Stat(hf.path); err != nil {
		t.Errorf("sweep should reclaim a closed file: %v", err)
	}
}

func TestLicenseAndAttribution(t *testing.T) {
	cases := []struct{ source, license, attribution string }{
		{"kystverket", "NLOD-2.0", ownCredit + ". " + attributions["kystverket"]},
		{"station:ed25519:abc", "CC0-1.0", ownCredit},
		{"udp:7f3a2b", "CC0-1.0", ownCredit},
		{"mystery", "unspecified", ownCredit},
	}
	for _, c := range cases {
		if got := licenseOf(c.source); got != c.license {
			t.Errorf("licenseOf(%q) = %q, want %q", c.source, got, c.license)
		}
		if got := attributionOf(c.source); got != c.attribution {
			t.Errorf("attributionOf(%q) = %q, want %q", c.source, got, c.attribution)
		}
	}
	for src, lic := range licenses { // an upstream source without its credit line would ship under-attributed events
		if lic != "CC0-1.0" && attributions[src] == "" {
			t.Errorf("upstream source %q has a license but no attribution", src)
		}
	}
	ev := renderV1(&Event{Source: "digitraffic"})
	if ev.License != "CC-BY-4.0" || ev.Attribution != ownCredit+". "+attributions["digitraffic"] {
		t.Errorf("renderV1 license/attribution = %q/%q", ev.License, ev.Attribution)
	}
}

func TestArchiveOff(t *testing.T) {
	t.Setenv("ARCHIVE_DIR", "off")
	t.Chdir(t.TempDir()) // a directory named "off" would appear here if the setting were taken as a path
	a := newArchive(archiveDir(), nil)
	a.write(Reception{Source: "kystverket", Station: "kystverket", RecvTime: time.Now(), Body: "!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23"})
	if !a.offer(Reception{Source: "kystverket", RecvTime: time.Now()}) {
		t.Error("an archive that is off must take an offer, so its producer does not count it dropped")
	}
	a.sweep()
	a.shutdown()
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Errorf("ARCHIVE_DIR=off wrote %v (err %v)", entries, err)
	}

	t.Setenv("CLICKHOUSE_URL", "clickhouse://127.0.0.1:9000")
	if archiveOffConflict() == nil {
		t.Error("ARCHIVE_DIR=off beside ClickHouse must be refused: replay would rebuild days from an archive with holes")
	}
	t.Setenv("CLICKHOUSE_URL", "")
	if err := archiveOffConflict(); err != nil {
		t.Errorf("ARCHIVE_DIR=off with no ClickHouse: %v", err)
	}
	t.Setenv("ACCESS_DIR", "off")
	runSweep() // the sweep command honors the setting too, and would create ./off otherwise
	if entries, _ := os.ReadDir("."); len(entries) != 0 {
		t.Errorf("aiscast sweep with ARCHIVE_DIR=off wrote %v", entries)
	}

	t.Setenv("ARCHIVE_DIR", "./off")
	if got := archiveDir(); got != "./off" {
		t.Errorf("ARCHIVE_DIR=./off = %q, want the directory", got)
	}
	t.Setenv("ARCHIVE_DIR", "")
	t.Setenv("R2_BUCKET", "")
	if got := archiveDir(); got != "" {
		t.Errorf("unset ARCHIVE_DIR with no bucket and no ClickHouse = %q, want no archive", got)
	}
	t.Setenv("R2_BUCKET", "ais-archive")
	if got := archiveDir(); got != "archive" {
		t.Errorf("unset ARCHIVE_DIR beside a bucket = %q, want the default directory", got)
	}
	t.Setenv("R2_BUCKET", "")
	t.Setenv("CLICKHOUSE_URL", "clickhouse://127.0.0.1:9000")
	if got := archiveDir(); got != "archive" {
		t.Errorf("unset ARCHIVE_DIR beside ClickHouse = %q, want the default directory", got)
	}
	if err := archiveOffConflict(); err != nil {
		t.Errorf("an archive beside ClickHouse: %v", err)
	}
}

func TestAccessDirDefaultsOff(t *testing.T) {
	t.Setenv("ACCESS_BUCKET", "")
	for v, want := range map[string]string{"": "", "off": "", "access": "access", "./off": "./off"} {
		t.Setenv("ACCESS_DIR", v)
		if got := accessDir(); got != want {
			t.Errorf("ACCESS_DIR=%q: accessDir() = %q, want %q", v, got, want)
		}
	}
	t.Setenv("ACCESS_BUCKET", "ais-access")
	for v, want := range map[string]string{"": "access", "off": ""} {
		t.Setenv("ACCESS_DIR", v)
		if got := accessDir(); got != want {
			t.Errorf("ACCESS_DIR=%q beside a bucket: accessDir() = %q, want %q", v, got, want)
		}
	}
}

func TestUnsetListenersAndUpstreams(t *testing.T) {
	for _, addr := range []string{defaultAddr, defaultUDPAddr} {
		host, _, err := net.SplitHostPort(addr)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			t.Errorf("default listener %q is not loopback (err %v)", addr, err)
		}
	}
	for _, k := range []string{"KYSTVERKET", "DIGITRAFFIC"} {
		for v, want := range map[string]bool{"": false, "0": false, "1": true} {
			t.Setenv(k, v)
			if upstreamOn(k) != want {
				t.Errorf("%s=%q: on = %v, want %v", k, v, !want, want)
			}
		}
	}
}

func TestStationSaltIsKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "station.salt")
	first, err := loadStationSalt(path)
	if err != nil || len(first) < 16 {
		t.Fatalf("first start: salt %q, err %v", first, err)
	}
	if fi, err := os.Stat(path); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Errorf("salt file mode %v, want 0600", fi.Mode().Perm())
	}
	again, err := loadStationSalt(path)
	if err != nil || !bytes.Equal(first, again) {
		t.Errorf("second start: salt %q (err %v), want the first start's %q", again, err, first)
	}
	if err := os.WriteFile(path, []byte("short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if salt, err := loadStationSalt(path); err == nil {
		t.Errorf("a truncated salt file loaded as %q; ids keyed by a guessable salt expose sender addresses", salt)
	}
}

// main itself refuses ARCHIVE_DIR=off beside ClickHouse, before it opens a socket or a file. The test runs main
// in a copy of this test binary, since the refusal exits the process.
func TestMainRefusesArchiveOffBesideClickHouse(t *testing.T) {
	if os.Getenv("AISCAST_TEST_RUN_MAIN") == "1" {
		os.Args = os.Args[:1]
		main()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMainRefusesArchiveOffBesideClickHouse$")
	cmd.Dir = t.TempDir()
	// Every upstream and store off and loopback ports, so a main that got past the check would touch nothing
	// outside the temporary directory before the timeout stops it.
	cmd.Env = []string{
		"AISCAST_TEST_RUN_MAIN=1", "ARCHIVE_DIR=off", "CLICKHOUSE_URL=clickhouse://127.0.0.1:1",
		"ADDR=127.0.0.1:0", "UDP_ADDR=127.0.0.1:0", "KYSTVERKET=0", "DIGITRAFFIC=0", "ACCESS_DIR=off", "STORE=off",
	}
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("main kept running with ARCHIVE_DIR=off beside CLICKHOUSE_URL:\n%s", out)
	}
	if err == nil || !strings.Contains(string(out), "ARCHIVE_DIR=off with CLICKHOUSE_URL set") {
		t.Fatalf("main exited %v, want the refusal:\n%s", err, out)
	}
}
func TestAccessStagingPermissions(t *testing.T) {
	dir := t.TempDir()
	hour := time.Now().UTC().Truncate(time.Hour)
	path := filepath.Join(dir, accessKey(hour))
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	a := newAccessArchive(dir, nil)
	a.offer(Reception{RecvTime: hour, Body: "{}"})
	a.shutdown()
	for _, file := range []string{path, filepath.Join(dir, accessPrefix)} {
		st, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm()&0077 != 0 {
			t.Errorf("%s has mode %o", file, st.Mode().Perm())
		}
	}
}

func TestPrivateHoursStayOutOfRawSweep(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "old", accessKey(time.Now()))
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		w.WriteHeader(500)
	}))
	defer srv.Close()
	store := &s3Client{endpoint: srv.URL, bucket: "b", region: "auto", accessKey: "k", secretKey: "s"}
	(&archive{dir: root, s3: store}).sweep()
	stale := time.Now().Add(-accessRetention - time.Hour)
	if err := os.Chtimes(file, stale, stale); err != nil {
		t.Fatal(err)
	}
	a := newAccessArchive(filepath.Join(root, "old"), store)
	defer a.shutdown()
	a.sweep()
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("expired private hour retained with a bucket")
	}
}

func TestStagingOverlap(t *testing.T) {

	dir := t.TempDir()
	raw := filepath.Join(dir, "raw")
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(raw, alias); err != nil {
		t.Fatal(err)
	}
	if err := checkStaging(raw, filepath.Join(dir, "private")); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{raw, raw}, {raw, filepath.Join(alias, "access")}, {filepath.Join(raw, "other"), raw}} {
		if err := checkStaging(pair[0], pair[1]); err == nil {
			t.Errorf("accepted %v", pair)
		}
	}
}

func TestSweepLeavesMissingStagingAlone(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ARCHIVE_DIR", filepath.Join(dir, "raw"))
	t.Setenv("ACCESS_DIR", filepath.Join(dir, "private"))
	t.Setenv("R2_BUCKET", "")
	t.Setenv("ACCESS_BUCKET", "")
	runSweep()
	if _, err := os.Stat(filepath.Join(dir, "private", accessPrefix)); !os.IsNotExist(err) {
		t.Error("sweep created converter marker")
	}
}
