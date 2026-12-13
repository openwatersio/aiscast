package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

type stationRenameAuth struct {
	key       ed25519.PublicKey
	keyID     string
	addresses *limiter
	writes    *limiter
}

func newStationRenameAuth() stationRenameAuth {
	value := os.Getenv("AISCAST_STATION_NAME_PUBLIC_KEY")
	if value == "" {
		return stationRenameAuth{}
	}
	key, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(key) != ed25519.PublicKeySize {
		log.Print("station rename: AISCAST_STATION_NAME_PUBLIC_KEY must be a base64url Ed25519 public key")
		return stationRenameAuth{}
	}
	digest := sha256.Sum256(key)
	return stationRenameAuth{key, fmt.Sprintf("%x", digest), newLimiter("rename", 30), newLimiter("rename", 10)}
}

type stationRenameResult struct {
	Station  string `json:"station_id,omitempty"`
	Name     string `json:"name"`
	NameFrom string `json:"name_from,omitempty"`
}

func (p *Pipeline) serveStationRename(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("station_id")
	_, subject, _ := strings.Cut(id, ":")
	if !volunteer(id) || !validSub(subject) {
		id = ""
	}
	now := time.Now().UTC()
	var keyID, old, name string
	result := stationRenameResult{Station: id}
	status, outcome := http.StatusOK, "ok"
	defer func() {
		log.Printf("station rename: time=%s station_id=%q old_name=%q new_name=%q key_id=%q outcome=%q",
			now.Format(time.RFC3339Nano), id, old, name, keyID, outcome)
	}()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	fail := func(code int, message string) {
		status, outcome = code, message
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]string{"error": message})
	}
	switch {
	case r.Method != http.MethodPatch:
		w.Header().Set("Allow", http.MethodPatch)
		fail(http.StatusMethodNotAllowed, "use PATCH")
		return
	case len(p.renameAuth.key) == 0:
		fail(http.StatusServiceUnavailable, "station rename is disabled")
		return
	case !p.renameAuth.addresses.allow(limitKey(r)):
		w.Header().Set("Retry-After", "60")
		fail(http.StatusTooManyRequests, "too many station rename requests")
		return
	case id == "":
		fail(http.StatusNotFound, "unknown volunteer station")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2048))
	if err != nil {
		fail(http.StatusBadRequest, "station rename body must be at most 2048 bytes")
		return
	}
	stamp := r.Header.Get("X-AIScast-Timestamp")
	ts, err := strconv.ParseInt(stamp, 10, 64)
	encoded, scheme := strings.CutPrefix(r.Header.Get("Authorization"), "AIScast-Station-Name ")
	sig, sigErr := base64.RawURLEncoding.DecodeString(encoded)
	message := fmt.Sprintf("aiscast-station-name-v1\nPATCH\n%s\n%s\n%x", id, stamp, sha256.Sum256(body))
	if err != nil || stamp != strconv.FormatInt(ts, 10) || ts < now.Add(-mintSkew).UnixMilli() || ts > now.Add(mintSkew).UnixMilli() ||
		!scheme || sigErr != nil || !ed25519.Verify(p.renameAuth.key, []byte(message), sig) {
		fail(http.StatusUnauthorized, "invalid or expired station rename signature")
		return
	}
	keyID = p.renameAuth.keyID
	if !p.renameAuth.writes.allow(keyID) {
		w.Header().Set("Retry-After", "60")
		fail(http.StatusTooManyRequests, "too many signed station rename requests")
		return
	}

	var fields map[string]json.RawMessage
	var requested *string
	if json.Unmarshal(body, &fields) != nil || len(fields) != 1 || json.Unmarshal(fields["name"], &requested) != nil || requested == nil {
		status, outcome = http.StatusBadRequest, "expected a JSON object with a name string"
	} else if name, err = normalizeName(*requested); err != nil {
		status, outcome = http.StatusBadRequest, err.Error()
	} else if name == "" && *requested != "" {
		status, outcome = http.StatusBadRequest, "use an empty string to clear a staff name"
	}
	if status == http.StatusOK {
		counts, _ := p.rollups(now)
		found := false
		for _, row := range p.stations.rows(now, counts) {
			if row.Station == id && volunteer(row.Source) {
				found = true
				break
			}
		}
		if !found {
			status, outcome = http.StatusNotFound, "unknown volunteer station"
			if p.seriesPending(counts) {
				status, outcome = http.StatusServiceUnavailable, "station list not loaded yet"
			}
		}
	}
	old, result, status, outcome = p.names.renameStation(id, keyID, name, ts, now, status, outcome)
	if status != http.StatusOK {
		if status == http.StatusServiceUnavailable && outcome == "station list not loaded yet" {
			w.Header().Set("Retry-After", "60")
		}
		fail(status, outcome)
		return
	}
	name = result.Name
	json.NewEncoder(w).Encode(result)
}

func (n *stationNames) renameStation(id, keyID, name string, ts int64, now time.Time, status int, outcome string) (string, stationRenameResult, int, string) {
	// Serialize name changes with applyNames and flush without holding the readers' lock during SQLite writes.
	n.wmu.Lock()
	defer n.wmu.Unlock()
	n.mu.Lock()
	result := stationRenameResult{Station: id}
	current := n.m[id]
	if current == nil {
		current = &stationMeta{}
	}
	old, _ := current.displayName()
	if n.store == nil {
		n.mu.Unlock()
		return old, result, http.StatusServiceUnavailable, "station name store unavailable"
	}
	if name == "" && current.StaffName != "" && (status == http.StatusNotFound || status == http.StatusServiceUnavailable) {
		status, outcome = http.StatusOK, "ok"
	}
	if status == http.StatusOK {
		switch {
		case n.locked[id]:
			status, outcome = http.StatusConflict, "this station's name is locked"
		case name != "" && n.nameTaken(name, map[string]bool{id: true}):
			status, outcome = http.StatusConflict, "another station already has that name"
		}
	}

	updated := *current
	if status == http.StatusOK {
		updated.StaffName = name
	}
	result.Name, result.NameFrom = updated.displayName()
	if n.locked[id] {
		result.Name, result.NameFrom = "", ""
	}
	db := n.store.db
	n.mu.Unlock()
	newName := name
	if status == http.StatusOK {
		newName = result.Name
	}

	tx, err := db.Begin()
	if err != nil {
		log.Printf("station rename database: %v", err)
		return old, result, http.StatusInternalServerError, "could not save station rename"
	}
	defer tx.Rollback()
	audit, err := tx.Exec(`INSERT INTO station_rename_audit (key_id, signed_at, recorded_at, station_id, old_name, new_name, outcome)
		SELECT ?, ?, ?, ?, ?, ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM station_rename_audit WHERE key_id = ? AND signed_at >= ?)`,
		keyID, ts, now.UnixMilli(), id, old, newName, outcome, keyID, ts)
	if err == nil {
		var inserted int64
		inserted, err = audit.RowsAffected()
		if err == nil && inserted == 0 {
			return old, result, http.StatusConflict, "timestamp must be later than the last signed request"
		}
	}
	if err == nil && status == http.StatusOK {
		_, err = tx.Exec(`INSERT INTO stations (id, staff_name) VALUES (?, ?)
			ON CONFLICT(id) DO UPDATE SET staff_name=excluded.staff_name`, id, name)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		log.Printf("station rename database: %v", err)
		return old, result, http.StatusInternalServerError, "could not save station rename"
	}
	if status == http.StatusOK {
		n.mu.Lock()
		m := n.meta(id)
		m.StaffName = name
		result.Name, result.NameFrom = m.displayName()
		n.mu.Unlock()
	}
	return old, result, status, outcome
}

const stationRenameSchema = `
CREATE TABLE IF NOT EXISTS station_rename_audit (
	key_id      TEXT    NOT NULL,
	signed_at   INTEGER NOT NULL,
	recorded_at INTEGER NOT NULL,
	station_id  TEXT    NOT NULL,
	old_name    TEXT    NOT NULL,
	new_name    TEXT    NOT NULL,
	outcome     TEXT    NOT NULL,
	PRIMARY KEY (key_id, signed_at)
);`

// Keep changes made by builds that predate staff_name when an instance rolls forward again.
const stationNameRollbackTrigger = `
CREATE TRIGGER IF NOT EXISTS stations_clear_staff_on_operator_update
AFTER UPDATE OF name ON stations
WHEN OLD.name <> NEW.name AND NEW.staff_name <> '' AND NEW.staff_write_marker = OLD.staff_write_marker
BEGIN
	UPDATE stations SET staff_name = '' WHERE id = NEW.id;
END;`
