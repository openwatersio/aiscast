package main

import (
	"compress/gzip"
	"encoding/base64"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// license tag per source; goes in the object path so consumers can filter by terms, and on every /v1
// event. All volunteer receptions are CC0 per the contributor agreement and docs/policy.md.
var licenses = map[string]string{
	"kystverket": "NLOD-2.0", "barentswatch": "NLOD-2.0", "digitraffic": "CC-BY-4.0", "aisstream": "aisstream-io-terms", "aishub": "aishub-terms",
	"station": "CC0-1.0", "udp": "CC0-1.0", "mmsi": "CC0-1.0",
	// a peer node's volunteer receptions, given under the same contributor agreement every node serves
	"peer":           "CC0-1.0",
	"marinecadastre": "us-public-domain", "dma": "DK-PSI",
	// contributors were named by transport before station ids; raw hours from then still carry these
	// sources, and replaying them must license their copies the same way
	"http": "CC0-1.0", "v1": "CC0-1.0",
}

// ownCredit opens every event's attribution: the only credit for volunteer stations, and the prefix to
// the credit an upstream source's terms require.
const ownCredit = "Open Waters AIS (https://openwaters.io/ais/)"

// attributions: the further credit a source's terms require, appended to ownCredit on every /v1 event.
// The strings are the ones the README's licensing table requires; the two tables must not drift.
var attributions = map[string]string{
	"kystverket":   "Contains data under the Norwegian licence for Open Government data (NLOD) distributed by the Norwegian Coastal Administration.",
	"barentswatch": "Data delivered by BarentsWatch. Contains data under the Norwegian licence for Open Government data (NLOD) distributed by the Norwegian Coastal Administration.",
	"digitraffic":  "Source: Fintraffic / digitraffic.fi, license CC 4.0 BY",
	"aishub":       "AISHub (https://www.aishub.net)",
	"aisstream":    "aisstream.io",
	// a historical archive: its rows reach tracks, never the stream
	"marinecadastre": "U.S. Coast Guard Nationwide AIS, via MarineCadastre.gov (NOAA and BOEM).",
	"dma":            "Danish Maritime Authority.",
}

// licenseOf resolves a source's license tag: the full source name first, then its prefix (`station:ed25519:...` → `station`).
func licenseOf(source string) string { return bySource(licenses, source, "unspecified") }

// attributionOf builds a source's credit line: ownCredit, plus the source's own required credit.
func attributionOf(source string) string {
	if extra := bySource(attributions, source, ""); extra != "" {
		return ownCredit + ". " + extra
	}
	return ownCredit
}

func bySource(m map[string]string, source, def string) string {
	if v := m[source]; v != "" {
		return v
	}
	if i := strings.IndexByte(source, ':'); i > 0 {
		if v := m[source[:i]]; v != "" {
			return v
		}
	}
	return def
}

// objectStore is the bucket as the archive uses it. *s3Client is the real one; tests supply a
// store that can stall and reorder uploads.
type objectStore interface {
	put(key, path string) error
	size(key string) (int64, error)
}

type hourFile struct {
	hour time.Time
	path string
	f    *os.File
	gz   *gzip.Writer
}

// archive writes every reception source-native to hourly gzip files per source, then uploads to R2 when rotated.
// The access log reuses it with keyFn and bare set: one merged file per hour, one record per line.
type archive struct {
	dir     string
	s3      objectStore                                // nil = keep files local only
	keyFn   func(source string, hour time.Time) string // nil = per-source license-prefixed layout
	bare    bool                                       // write Body verbatim, one record per line, instead of the recv/station/body raw format
	keepFor time.Duration                              // the sweep deletes local closed hours older than this; 0 keeps them
	// keepUnder restricts cleanup to this archive’s own subtree.
	keepUnder string
	ch        chan Reception
	done      chan chan struct{} // shutdown request; replied to when files are closed
	uploads   sync.WaitGroup     // rotation uploads in flight; shutdown leaves them, tests wait on them
	stopped   sync.Once          // shutdown runs once; the writer is gone after the first

	// offersClosed refuses offers after the last drain, under offerMu, so none is left in a queue nothing reads.
	offerMu      sync.RWMutex
	offersClosed bool

	// latest is the newest receive time the writer has seen and nextClose the earliest time any open
	// hour may close; only run() touches them.
	latest, nextClose time.Time

	uploadFailures atomic.Int64
	staged         atomic.Int64 // bytes on disk after the last sweep; grows when uploads fail

	// holds counts the open writer and every in-flight upload per path; the sweep skips any path with
	// a count. An hour stays open until receptions pass its grace, and deleting it out from under the
	// writer would strand the gzip footer; rotation can close one hour twice, and the first upload to
	// finish must not unprotect a file the second is still reading. One mutex covers every count, so
	// a release reaching zero and a reopen cannot interleave. Zero value is usable, so tests can build
	// an archive as a literal.
	holdMu sync.Mutex
	holds  map[string]int
	// putLocks serializes uploads per object key. A reception queued across the hour boundary
	// reopens that hour, so the same key is closed and uploaded more than once; unordered PUTs let
	// the earlier, shorter file land last and leave the bucket holding a truncated hour. Bounded by
	// the distinct hour keys one process touches: hours times sources.
	putLocks sync.Map // key -> *sync.Mutex
}

// archiveDir is where the raw archive is written, or "" when the server keeps none. The server reads the archive
// back only to upload it and for `aiscast replay`, which rebuilds ClickHouse from archived days, so unset keeps
// one only beside a bucket or ClickHouse. With no bucket its hours are never deleted, which fills the disk of a
// server left on.
func archiveDir() string {
	switch d := os.Getenv("ARCHIVE_DIR"); {
	case d == "off":
		return ""
	case d != "":
		return d
	case os.Getenv("R2_BUCKET") != "" || os.Getenv("CLICKHOUSE_URL") != "":
		return "archive"
	}
	return ""
}

// archiveOffConflict refuses ARCHIVE_DIR=off beside ClickHouse. Replay replaces a stored day with what the
// archive holds for it once the archive has nine in ten of that day's copies, so a day the archive was off for
// part of would lose the rest from ClickHouse, with no raw copy to rebuild it from.
func archiveOffConflict() error {
	if archiveDir() == "" && os.Getenv("CLICKHOUSE_URL") != "" {
		return errors.New("ARCHIVE_DIR=off with CLICKHOUSE_URL set: replay rebuilds ClickHouse from the raw archive, so a server that writes ClickHouse must keep one")
	}
	return nil
}

// A raw sweep walks every descendant. Resolve both staging roots before either
// writer starts, including when a new directory sits under a symlink.
func checkStaging(raw, private string) error {
	if raw == "" || private == "" {
		return nil
	}
	roots := []string{raw, private}
	for i, dir := range roots {
		mode := fs.FileMode(0755)
		if i == 1 {
			mode = 0700
		}
		if err := os.MkdirAll(dir, mode); err != nil {
			return err
		}
		path, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		roots[i], err = filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
	}
	for i, dir := range roots {
		rel, err := filepath.Rel(dir, roots[1-i])
		if err != nil {
			return err
		}
		if filepath.IsLocal(rel) {
			return errors.New("ARCHIVE_DIR and ACCESS_DIR must be separate, non-overlapping directories")
		}
	}
	return nil
}

// newArchive with an empty dir is a no-op archive: ARCHIVE_DIR=off, and tests.
func newArchive(dir string, s3 objectStore) *archive {
	a := &archive{dir: dir, ch: make(chan Reception, 8192), done: make(chan chan struct{})}
	if s3 != nil && !reflect.ValueOf(s3).IsNil() { // a typed-nil *s3Client must stay a nil store
		a.s3 = s3
	}
	if dir != "" {
		go a.run()
	}
	return a
}

func (a *archive) write(rx Reception) {
	if a.dir == "" {
		return
	}
	// Block rather than drop: the raw archive must hold every reception ClickHouse does for replay to
	// rebuild a day, and the writer only touches local disk (uploads run beside it), so a full queue
	// means the disk has stalled and ingest waits for it.
	a.ch <- rx
}

// offer is write for records not worth holding up their producer: false when full or shut down.
func (a *archive) offer(rx Reception) bool {
	if a.dir == "" {
		return true
	}
	a.offerMu.RLock()
	defer a.offerMu.RUnlock()
	if a.offersClosed {
		return false
	}
	select {
	case a.ch <- rx:
		return true
	default:
		return false
	}
}

func (a *archive) run() {
	files := map[string]*hourFile{}
	flush := time.NewTicker(5 * time.Second)
	for {
		select {
		case rx := <-a.ch:
			a.handle(rx, files)
		case <-flush.C:
			for _, hf := range files {
				ioFatal(hf.gz.Flush())
			}
		case reply := <-a.done:
			// drain: the select races queued records against shutdown, and the tail must not lose
			for drained := false; !drained; {
				select {
				case rx := <-a.ch:
					a.handle(rx, files)
				default:
					drained = true
				}
			}
			// Closed but not uploaded: the next process's sweep uploads them, so a deploy does not wait on
			// the hour files, the largest of which take most of a minute to send.
			for _, hf := range files {
				a.finish(hf)
				a.release(hf.path)
			}
			reply <- struct{}{}
			return
		}
	}
}

// bufferedMark follows the station of a reception its sender marked as an offline backlog. Station
// ids never contain a space, so the mark cannot collide with one.
const bufferedMark = " buffered"

// publishedMark follows the station of a line published over /v1/stream. Envelopes posted to
// /v1/receive archive under the same station:<sub> source, and only the mark tells replay which
// transport a record arrived on. When both marks apply, publishedMark comes first.
const publishedMark = " published"

// stationsMark follows the station of a publish whose TAG s: names the publisher's own stations,
// synthesizedMark that of a sentence a node's hub built rather than heard, and relayedMark that of an event a
// node's hub served. Replay files them as live did. They come before the other two, in this order, so a reader
// that knows only those still finds them.
const (
	stationsMark    = " stations"
	synthesizedMark = " synthesized"
	relayedMark     = " relayed"
)

// hourGrace is how long past its end an hour stays open. Receptions near a boundary arrive a little
// out of receive-time order (a snapshot fetched just before the hour is ingested just after it), and
// closing on each switch would upload a file still being written, over and over.
const hourGrace = 5 * time.Minute

func (a *archive) handle(rx Reception, files map[string]*hourFile) {
	hour := rx.RecvTime.UTC().Truncate(time.Hour)
	// one open file per stream and hour: the key with the hour zeroed is one stream per source raw,
	// and one in total merged
	fk := a.key(rx.Source, time.Time{}) + "\x00" + hour.Format(time.RFC3339)
	hf := files[fk]
	if hf == nil {
		hf = a.open(rx.Source, hour)
		if hf == nil {
			return
		}
		files[fk] = hf
		if c := hour.Add(time.Hour + hourGrace); a.nextClose.IsZero() || c.Before(a.nextClose) {
			a.nextClose = c
		}
	}
	defer a.rotate(rx.RecvTime, files)
	// one record per line: recv time, station, body as received (JSON envelopes are single-line)
	if a.bare {
		_, err := hf.gz.Write([]byte(strings.TrimRight(rx.Body, "\r\n") + "\n"))
		ioFatal(err)
	} else {
		station := rx.Station
		if rx.Stations {
			station += stationsMark
		}
		if rx.Synthesized {
			station += synthesizedMark
		}
		if rx.Relayed {
			station += relayedMark
		}
		if rx.Published {
			station += publishedMark // replay needs it to take the body as a line, as live did
		}
		if rx.Buffered {
			station += bufferedMark // replay needs it to suppress the same stale backlog live did
		}
		_, err := hf.gz.Write([]byte(rx.RecvTime.UTC().Format(time.RFC3339Nano) + "\t" + station + "\t" + strings.TrimRight(rx.Body, "\r\n") + "\n"))
		ioFatal(err)
	}
}

// ioFatal stops the process on an archive write it cannot make. The raw archive must hold every reception
// ClickHouse does for replay to rebuild a day, and a full or failing disk would let ingest carry on with
// it short. Stopping takes the stream down, which /health reports, and systemd restarts
// the process once the disk recovers; files left open are uploaded by the next sweep.
var ioFatal = func(err error) {
	if err != nil {
		log.Fatalf("archive: %v", err)
	}
}

// rotate closes, and so uploads, every hour that ended more than hourGrace before the newest
// receive time. It runs on the reception clock, so replay rotates where live did, and on the
// reception that crosses an hour's close time, not some later one. A reception for an hour already
// closed reopens it, appending, and that same reception closes it again.
func (a *archive) rotate(recv time.Time, files map[string]*hourFile) {
	if recv.After(a.latest) {
		a.latest = recv
	}
	if a.nextClose.IsZero() || a.latest.Before(a.nextClose) {
		return
	}
	a.nextClose = time.Time{}
	for k, hf := range files {
		c := hf.hour.Add(time.Hour + hourGrace)
		if !c.After(a.latest) {
			a.close(hf)
			delete(files, k)
		} else if a.nextClose.IsZero() || c.Before(a.nextClose) {
			a.nextClose = c
		}
	}
}

// shutdown drains the queue to disk and closes open hours. It neither uploads them nor waits for uploads
// already running: a PUT cut off by the exit leaves the bucket's object as it was, and the next process's
// sweep uploads every hour the bucket holds short.
func (a *archive) shutdown() {
	if a.dir == "" {
		return
	}
	a.offerMu.Lock()
	a.offersClosed = true
	a.offerMu.Unlock()
	a.stopped.Do(func() {
		// No timeout on the drain: every queued reception reaches disk before the process exits, or
		// systemd's stop timeout kills it with the disk as the reason.
		reply := make(chan struct{})
		a.done <- reply
		<-reply
	})
}

func (a *archive) key(source string, hour time.Time) string {
	if a.keyFn != nil {
		return a.keyFn(source, hour)
	}
	path := strings.ReplaceAll(source, ":", "/")
	if sub, ok := strings.CutPrefix(source, "station:"); ok && (strings.Contains(sub, "/") || strings.Contains(strings.ToLower(sub), ".gz") || filepath.Clean(path) != path) {
		// A slash collides with a colon. Dot and empty components also
		// disappear in filepath.Join. Keep ordinary station paths stable.
		path = "station/~" + base64.RawURLEncoding.EncodeToString([]byte(sub))
	}
	return filepath.Join(licenseOf(source), path, hour.Format("2006/01/02/15")+".gz")
}

func (a *archive) open(source string, hour time.Time) *hourFile {
	path := filepath.Join(a.dir, a.key(source, hour))
	if sub, ok := strings.CutPrefix(source, "station:"); ok && a.keyFn == nil {
		// An older writer could stage a station directory at another
		// station's hour path. Never disturb that directory or its files.
		if st, err := os.Stat(path); err == nil && st.IsDir() {
			path = filepath.Join(a.dir, licenseOf(source), "station", "~"+base64.RawURLEncoding.EncodeToString([]byte(sub)), hour.Format("2006/01/02/15")+".gz")
		}
	}
	if rel, err := filepath.Rel(a.dir, path); err != nil || strings.HasPrefix(rel, "..") {
		log.Printf("archive: refusing path outside archive dir for source %q", source)
		return nil
	}
	dirMode, fileMode := fs.FileMode(0755), fs.FileMode(0644)
	if a.keepUnder != "" {
		dirMode, fileMode = 0700, 0600
	}
	ioFatal(os.MkdirAll(filepath.Dir(path), dirMode))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, fileMode)
	ioFatal(err)
	if a.keepUnder != "" {
		ioFatal(f.Chmod(fileMode))
	} // A previous binary may have created this hour.
	a.hold(path)
	return &hourFile{hour: hour, path: path, f: f, gz: gzip.NewWriter(f)} // appending gzip members is valid gzip
}

// finish writes the gzip footer and closes the file. The footer and the close can be the first writes to
// hit a full disk; the hour stays on disk, held by no one, and the next process's sweep uploads it.
func (a *archive) finish(hf *hourFile) {
	gzErr, fErr := hf.gz.Close(), hf.f.Close()
	ioFatal(errors.Join(gzErr, fErr))
}

func (a *archive) close(hf *hourFile) {
	a.finish(hf)
	if a.s3 == nil {
		a.release(hf.path)
		return
	}
	rel, _ := filepath.Rel(a.dir, hf.path)
	key := filepath.ToSlash(rel)
	a.uploads.Add(1)
	go func() {
		defer a.uploads.Done()
		defer a.release(hf.path) // held until every upload of it is done, so no sweep deletes it mid-put
		// One key at a time: put reads the file when its turn comes, so the last upload to run
		// carries the newest bytes and a reopened hour cannot be overwritten by its earlier self.
		a.withKey(key, func() {
			if err := a.s3.put(key, hf.path); err != nil {
				a.uploadFailures.Add(1)
				log.Printf("archive: upload %s: %v", rel, err) // the next sweep retries it
				return
			}
			log.Printf("archive: uploaded %s", rel)
		})
	}()
}

// dirPath is the local file an object key came from.
func (a *archive) dirPath(key string) string { return filepath.Join(a.dir, filepath.FromSlash(key)) }

// withKey runs fn holding the upload lock for one object key.
func (a *archive) withKey(key string, fn func()) {
	mu, _ := a.putLocks.LoadOrStore(key, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	fn()
}

// hold marks a path as owned by the writer or an upload; release drops it when the last owner is done.
func (a *archive) hold(path string) {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	if a.holds == nil {
		a.holds = map[string]int{}
	}
	a.holds[path]++
}

func (a *archive) release(path string) {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	if a.holds[path]--; a.holds[path] <= 0 {
		delete(a.holds, path)
	}
}

func (a *archive) isHeld(path string) bool {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	return a.holds[path] > 0
}

// expire removes old local hours even when the bucket is unreachable.
func (a *archive) expire() {
	if a.keepFor <= 0 || a.keepUnder == "" {
		return
	}
	cutoff := time.Now().Add(-a.keepFor)
	filepath.WalkDir(filepath.Join(a.dir, a.keepUnder), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".gz") || a.isHeld(path) {
			return nil
		}
		if fi, err := d.Info(); err == nil && fi.ModTime().Before(cutoff) {
			if err := os.Remove(path); err != nil {
				log.Printf("archive: expire %s: %v", path, err)
			}
		}
		return nil
	})
}

// archiveGrace is how long an hour file must sit untouched before a sweep may delete it. Rotation
// does not delete: a Reception queued across the hour boundary reopens the hour it names, appending
// to the file and uploading it again, so a file deleted at rotation would come back as a stub and
// overwrite the complete object in the bucket. Receive time is our own clock, so nothing reopens an
// hour this old. The grace period covers files a previous process left behind, which are on disk but
// not held; files this process still owns are excluded by their hold count, not by their age.
const archiveGrace = 2 * time.Hour

// sweep reconciles the local tree with the bucket, which is where the archive actually lives; disk is
// only staging. A file the bucket already holds at the same size is deleted, and a short or missing
// one is uploaded first. An object larger than the local file is left alone: that is a stub over a
// complete upload, and overwriting it would destroy the only good copy.
//
// Files inside archiveGrace are uploaded the same way but never deleted. Those are the hours the last
// process closed at shutdown without uploading, and the sweep at boot sends them within a minute, well
// before anything reads the day. If this process reopens it while the upload runs, it goes up again,
// complete, when it rotates.
func (a *archive) sweep() {
	if a.dir == "" {
		return
	}
	a.expire()
	if a.s3 == nil {
		return
	}
	cutoff := time.Now().Add(-archiveGrace)
	var freed, kept, total int64
	root := a.dir
	if a.keepUnder != "" {
		root = filepath.Join(a.dir, a.keepUnder) // never another archive's hours, should dir cover them
	}
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		// Old private hours can remain below a raw root after reconfiguration.
		if err == nil && a.keepUnder == "" && d.IsDir() && d.Name() == "v1" && filepath.Base(filepath.Dir(path)) == accessPrefix {
			return filepath.SkipDir
		}
		if err != nil || !d.Type().IsRegular() || !strings.HasSuffix(path, ".gz") {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		total += fi.Size()
		if a.keepFor > 0 && time.Since(fi.ModTime()) >= a.keepFor {
			return nil
		}
		if a.isHeld(path) {
			return nil
		}
		recent := fi.ModTime().After(cutoff)
		rel, err := filepath.Rel(a.dir, path)
		if err != nil {
			return nil
		}
		key := filepath.ToSlash(rel)
		stored, err := a.s3.size(key)
		if err != nil {
			log.Printf("archive: sweep head %s: %v", key, err)
			if !recent {
				kept += fi.Size()
			}
			return nil
		}
		switch {
		case stored > fi.Size():
			log.Printf("archive: %s is %d bytes in the bucket but %d on disk; keeping both for a human", key, stored, fi.Size())
			if !recent {
				kept += fi.Size()
			}
			return nil
		case stored < fi.Size():
			var err error
			a.withKey(key, func() { err = a.s3.put(key, path) }) // never race a rotation upload of the same key
			if err != nil {
				a.uploadFailures.Add(1)
				log.Printf("archive: sweep upload %s: %v", key, err)
				if !recent {
					kept += fi.Size()
				}
				return nil
			}
			log.Printf("archive: uploaded %s (sweep)", key)
		}
		if recent {
			return nil
		}
		// The upload took a while. Delete only the bytes that went up: anything else means a writer
		// touched the file, and the next sweep can take another run at it.
		if cur, err := os.Stat(path); err != nil || cur.Size() != fi.Size() || !cur.ModTime().Equal(fi.ModTime()) {
			kept += fi.Size()
			return nil
		}
		if err := os.Remove(path); err != nil {
			log.Printf("archive: sweep remove %s: %v", key, err)
			kept += fi.Size()
			return nil
		}
		freed += fi.Size()
		return nil
	})
	a.staged.Store(total - freed)
	log.Printf("archive: sweep freed %d MiB, kept %d MiB not yet reclaimed", freed>>20, kept>>20)
}

// runSweep is `aiscast sweep`: one sweep of every archive, with the server's environment, then exit.
// Shutdown leaves its last hours for the next process to upload, so a box being retired runs this
// once the server has stopped. Run beside a live server it could upload an hour that server is still
// writing.
func runSweep() {
	// A missing access subtree guards convert-subscriptions against running
	// from the wrong working directory. A sweep must never create that marker.
	existing := func(dir, subdir string) string {
		if dir == "" {
			return ""
		}
		if _, err := os.Lstat(filepath.Join(dir, subdir)); os.IsNotExist(err) {
			return ""
		} else if err != nil {
			log.Fatal(err)
		}
		return dir
	}
	raw, private := existing(archiveDir(), ""), existing(accessDir(), accessPrefix)
	if err := checkStaging(raw, private); err != nil {
		log.Fatal(err)
	}
	if raw != "" {
		newArchive(raw, s3FromEnv()).sweep()
	}
	if private != "" {
		newAccessArchive(private, accessStoreFromEnv()).sweep()
	}
}

// sweepLoop reclaims on an interval, so a failed upload is retried without waiting for a restart.
func (a *archive) sweepLoop() {
	for {
		a.sweep()
		time.Sleep(time.Hour)
	}
}
