package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func signedStationRename(key ed25519.PrivateKey, id, body string, ts int64) *http.Request {
	message := fmt.Sprintf("aiscast-station-name-v1\nPATCH\n%s\n%d\n%x", id, ts, sha256.Sum256([]byte(body)))
	req := httptest.NewRequest("PATCH", "/v1/admin/stations/"+url.PathEscape(id)+"/name", strings.NewReader(body))
	req.Header.Set("Authorization", "AIScast-Station-Name "+base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(message))))
	req.Header.Set("X-AIScast-Timestamp", fmt.Sprint(ts))
	return req
}

func TestStaffStationRename(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AISCAST_STATION_NAME_PUBLIC_KEY", base64.RawURLEncoding.EncodeToString(pub))
	_, issuerSeed := newIssuerKey()
	t.Setenv("PERSONAL_ISSUER_KEY", "test:"+issuerSeed)
	t.Setenv("LOCKED_STATIONS", "udp:aaaaaaaaaaaa")
	s, err := openStore(filepath.Join(t.TempDir(), "stations.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	const id = "udp:13c4ed8b1122"
	const other = "udp:bbbbbbbbbbbb"
	const locked = "udp:aaaaaaaaaaaa"
	now := time.Now()
	ts := now.UnixMilli()
	makePipeline := func() *Pipeline {
		p := testPipeline(t)
		if err := p.names.attach(s); err != nil {
			t.Fatal(err)
		}
		for _, station := range []string{id, other, locked, "kystverket"} {
			p.stations.get(station, station, now).Last = now
		}
		return p
	}
	p := makePipeline()
	issue := func(req *http.Request, status int) {
		t.Helper()
		w := httptest.NewRecorder()
		httpHandler(p).ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s: got %d %s, want %d", req.Method, req.URL.Path, w.Code, w.Body, status)
		}
	}
	rename := func(station, body string, status int) {
		t.Helper()
		ts++
		issue(signedStationRename(key, station, body, ts), status)
	}
	readName := func(want, from string) {
		t.Helper()
		w := httptest.NewRecorder()
		httpHandler(p).ServeHTTP(w, httptest.NewRequest("GET", "/v1/stations/"+id, nil))
		var out struct{ Station stationRow }
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 || out.Station.Name != want || out.Station.NameFrom != from {
			t.Fatalf("public readback got %d %s, want %q (%s)", w.Code, w.Body, want, from)
		}
	}
	operator := "Operator Choice"
	if err := p.names.applyNames([]string{id}, mintRequest{Name: &operator}, now); err != "" {
		t.Fatal(err)
	}
	if err := p.names.flush(); err != nil {
		t.Fatal(err)
	}
	issue(httptest.NewRequest("PATCH", "/v1/admin/stations/"+id+"/name", strings.NewReader(`{"name":"Unsigned"}`)), 401)
	issue(signedStationRename(key, id, `{"name":"Old"}`, now.Add(-6*time.Minute).UnixMilli()), 401)
	tampered := signedStationRename(key, id, `{"name":"Different"}`, ts)
	tampered.URL.Path = "/v1/admin/stations/" + other + "/name"
	issue(tampered, 401)
	readName(operator, "operator")

	rename(id, `{"name":"  Breakwater   Radio "}`, 200)
	readName("Breakwater Radio", "staff")
	p = makePipeline()
	readName("Breakwater Radio", "staff")
	if err := p.names.applyNames([]string{id}, mintRequest{Name: &operator}, now); err != "" {
		t.Fatal(err)
	}
	readName("Breakwater Radio", "staff")
	issue(signedStationRename(key, id, `{"name":"  Breakwater   Radio "}`, ts), 409)
	rename(other, `{"name":"breakwater radio"}`, 409)
	rename(id, `{"name":"Coast Guard"}`, 400)
	rename(id, `{"name":null}`, 400)
	rename(id, `{"name":"Another","station_id":"udp:bbbbbbbbbbbb"}`, 400)
	rename(locked, `{"name":"Locked"}`, 409)
	rename("kystverket", `{"name":"Feed"}`, 404)
	rename("udp:cccccccccccc", `{"name":"Unknown"}`, 404)
	readName("Breakwater Radio", "staff")

	delete(p.stations.m, id)
	rename(id, `{"name":""}`, 200)
	p.stations.get(id, id, now).Last = now
	readName(operator, "operator")
	rename(id, `{"name":"Staff Choice"}`, 200)
	operator = "Updated by operator"
	if err := p.names.applyNames([]string{id}, mintRequest{Name: &operator}, now); err != "" {
		t.Fatal(err)
	}
	if err := p.names.flush(); err != nil {
		t.Fatal(err)
	}
	p = makePipeline()
	readName(operator, "operator")

	tokens := func(pk ed25519.PublicKey, sk ed25519.PrivateKey) *http.Request {
		k := testKey{pub: base64.RawURLEncoding.EncodeToString(pk), sign: func(m []byte) []byte { return ed25519.Sign(sk, m) }}
		return httptest.NewRequest("POST", "/v1/keys", strings.NewReader(k.signed(time.Now().Unix(), false, nil, nil)))
	}
	issue(tokens(pub, key), 403)
	ordinaryPub, ordinaryKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	issue(tokens(ordinaryPub, ordinaryKey), 200)

	var old, updated, outcome, keyID string
	var recordedAt int64
	err = s.db.QueryRow(`SELECT old_name, new_name, outcome, key_id, recorded_at FROM station_rename_audit
		WHERE station_id = ? ORDER BY signed_at LIMIT 1`, id).Scan(&old, &updated, &outcome, &keyID, &recordedAt)
	if err != nil || old != "Operator Choice" || updated != "Breakwater Radio" || outcome != "ok" ||
		keyID != fmt.Sprintf("%x", sha256.Sum256(pub)) || recordedAt < now.UnixMilli() {
		t.Fatalf("rename audit got %q -> %q, %q, key %q, time %d, err %v", old, updated, outcome, keyID, recordedAt, err)
	}
	err = s.db.QueryRow(`SELECT old_name, new_name, outcome FROM station_rename_audit
		WHERE station_id = ? AND outcome = 'that name is reserved'`, id).Scan(&old, &updated, &outcome)
	if err != nil || old != "Breakwater Radio" || updated != "" || outcome != "that name is reserved" {
		t.Fatalf("rejected rename audit got %q -> %q, %q, err %v", old, updated, outcome, err)
	}
}

func TestStaffStationRenameRateLimit(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AISCAST_STATION_NAME_PUBLIC_KEY", base64.RawURLEncoding.EncodeToString(pub))
	p := testPipeline(t)
	handler := httpHandler(p)
	const id = "udp:13c4ed8b1122"
	ts := time.Now().UnixMilli()
	for i := range 11 {
		req := signedStationRename(key, id, `{"name":"Quayside"}`, ts+int64(i))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		want := 503
		if i == 10 {
			want = 429
		}
		if w.Code != want {
			t.Fatalf("request %d got %d %s, want %d", i+1, w.Code, w.Body, want)
		}
	}
}

func TestStaffStationRenameRollsBackWhenWriteFails(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AISCAST_STATION_NAME_PUBLIC_KEY", base64.RawURLEncoding.EncodeToString(pub))
	path := filepath.Join(t.TempDir(), "stations.db")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	id := "station:" + strings.Repeat("x", 124) + "+/=z"
	if _, err := s.db.Exec(`DROP TRIGGER stations_clear_staff_on_operator_update;
		ALTER TABLE stations DROP COLUMN staff_name;
		ALTER TABLE stations DROP COLUMN staff_write_marker;
		INSERT INTO stations (id, name) VALUES (?, 'Old Name')`, id); err != nil {
		s.close()
		t.Fatal(err)
	}
	s.close()
	s, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	p := testPipeline(t)
	if err := p.names.attach(s); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	p.stations.get(id, id, now).Last = now
	if _, err := s.db.Exec(`CREATE TRIGGER reject_staff_name BEFORE UPDATE OF staff_name ON stations
		BEGIN SELECT RAISE(ABORT, 'test write failure'); END`); err != nil {
		t.Fatal(err)
	}
	handler := httpHandler(p)
	rename := func(want int) {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, signedStationRename(key, id, `{"name":"New Name"}`, now.UnixMilli()))
		if w.Code != want {
			t.Fatalf("got status %d %s, want %d", w.Code, w.Body, want)
		}
	}
	rename(http.StatusInternalServerError)
	row := stationRow{Station: id}
	p.names.decorate(&row)
	if row.Name != "Old Name" || row.NameFrom != "operator" {
		t.Fatalf("failed write changed station: %q (%q)", row.Name, row.NameFrom)
	}
	if _, err := s.db.Exec("DROP TRIGGER reject_staff_name"); err != nil {
		t.Fatal(err)
	}
	rename(http.StatusOK)
	p.names.decorate(&row)
	if row.Name != "New Name" || row.NameFrom != "staff" {
		t.Fatalf("retried write did not rename station: %q (%q)", row.Name, row.NameFrom)
	}
}

func TestStaffStationRenameSurvivesLegacyOperatorWrite(t *testing.T) {
	s, err := openStore(filepath.Join(t.TempDir(), "stations.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	const id = "udp:13c4ed8b1122"
	if _, err := s.db.Exec(`INSERT INTO stations (id, name, staff_name)
		VALUES (?, 'Original Name', 'Staff Name')`, id); err != nil {
		t.Fatal(err)
	}
	// The old writer omits staff_name from its upsert when saving an operator's requested name.
	if _, err := s.db.Exec(`INSERT INTO stations (id, name) VALUES (?, 'New Operator Name')
		ON CONFLICT(id) DO UPDATE SET name=excluded.name`, id); err != nil {
		t.Fatal(err)
	}
	names := newStationNames()
	if err := names.attach(s); err != nil {
		t.Fatal(err)
	}
	row := stationRow{Station: id}
	names.decorate(&row)
	if row.Name != "New Operator Name" || row.NameFrom != "operator" {
		t.Fatalf("legacy write yielded %q (%s)", row.Name, row.NameFrom)
	}
}

func TestStaffStationRenameSurvivesPendingOperatorFlush(t *testing.T) {
	s, err := openStore(filepath.Join(t.TempDir(), "stations.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	const id = "udp:13c4ed8b1122"
	names := newStationNames()
	if err := names.attach(s); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	initial := "First Operator Name"
	if err := names.applyNames([]string{id}, mintRequest{Name: &initial}, now); err != "" {
		t.Fatal(err)
	}
	if err := names.flush(); err != nil {
		t.Fatal(err)
	}
	changed := "Second Operator Name"
	if err := names.applyNames([]string{id}, mintRequest{Name: &changed}, now); err != "" {
		t.Fatal(err)
	}
	if _, _, status, outcome := names.renameStation(id, "test-key", "Staff Name", now.UnixMilli(), now, 200, "ok"); status != 200 {
		t.Fatalf("rename returned %d %s", status, outcome)
	}
	if err := names.flush(); err != nil {
		t.Fatal(err)
	}
	reloaded := newStationNames()
	if err := reloaded.attach(s); err != nil {
		t.Fatal(err)
	}
	row := stationRow{Station: id}
	reloaded.decorate(&row)
	if row.Name != "Staff Name" || row.NameFrom != "staff" {
		t.Fatalf("pending flush yielded %q (%s)", row.Name, row.NameFrom)
	}
}
