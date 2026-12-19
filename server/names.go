package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// A station shows its staff-applied name, operator name, plugin vessel name, own vessel name, or coverage label, in that order.

const (
	ownSettle      = time.Hour // two own MMSIs this close together name nothing until one has had the hour alone
	nameMaxRunes   = 40
	nameChangesDay = 10 // signed name changes per station per day
	mintSkew       = 5 * time.Minute
	labelEvery     = 10 // label passes run on every tenth minute tick
)

// stationMeta is what the server knows about a station beyond its traffic.
type stationMeta struct {
	Near       string // coverage label: the town or region nearest the traffic it hears
	Own        uint32 // its own vessel, decided from its !AIVDO; 0 = none, or two in the last ownSettle
	Name       string // chosen by the operator at mint
	StaffName  string // set by staff until cleared or the operator next sets a name
	VesselName string // the boat's name, sent by the Signal K plugin at mint
	SignedTS   int64  // ts of the last accepted signed mint: a signed request is never accepted twice
	SignedAt   int64  // first signed mint, unix seconds
	Via        string // transport of the last accepted ingest request: mqtt, http, ws, or udp on the station's own port
	Client     string // the software that request named, as clientProduct keeps it
	MintedBy   string // what asked for the station's last token, as mintedBy names it; served only as counts

	ownName string // Own's name from the vessel record, refreshed each pass rather than stored
}

type stationNames struct {
	mu      sync.Mutex
	wmu     sync.Mutex // serializes writes to the stations table; see write
	m       map[string]*stationMeta
	dirty   map[string]bool
	store   *store          // nil without the vessel record: names then live only as long as the process
	locked  map[string]bool // LOCKED_STATIONS hides display names and prevents signed name changes
	changes map[string][]int64
}

func newStationNames() *stationNames {
	n := &stationNames{m: map[string]*stationMeta{}, dirty: map[string]bool{}, locked: map[string]bool{}, changes: map[string][]int64{}}
	for _, s := range strings.Split(os.Getenv("LOCKED_STATIONS"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			n.locked[s] = true
		}
	}
	return n
}

func (n *stationNames) meta(id string) *stationMeta {
	m := n.m[id]
	if m == nil {
		m = &stationMeta{}
		n.m[id] = m
	}
	return m
}

// attach loads the stations table and writes later changes there.
func (n *stationNames) attach(s *store) error {
	rows, err := s.db.Query(`SELECT id, near, own, name, staff_name, vessel_name, signed_ts, signed_at, via, client, minted_by FROM stations`)
	if err != nil {
		return err
	}
	defer rows.Close()
	n.mu.Lock()
	defer n.mu.Unlock()
	for rows.Next() {
		var id string
		m := &stationMeta{}
		if err := rows.Scan(&id, &m.Near, &m.Own, &m.Name, &m.StaffName, &m.VesselName, &m.SignedTS, &m.SignedAt, &m.Via, &m.Client, &m.MintedBy); err != nil {
			return err
		}
		n.m[id] = m
	}
	n.store = s
	return rows.Err()
}

// flush writes changed stations. A failed write stays dirty for the next pass.
func (n *stationNames) flush() error {
	n.mu.Lock()
	ids := make([]string, 0, len(n.dirty))
	for id := range n.dirty {
		ids = append(ids, id)
	}
	n.mu.Unlock()
	return n.write(ids)
}

// write saves the given stations now. wmu spans the snapshot and the writes, so a pass that read a station
// earlier can never land after one that read it later and roll it back. A station that fails stays dirty.
func (n *stationNames) write(ids []string) error {
	n.wmu.Lock()
	defer n.wmu.Unlock()
	n.mu.Lock()
	if n.store == nil || len(ids) == 0 {
		n.mu.Unlock()
		return nil
	}
	type row struct {
		id string
		m  stationMeta
	}
	var rows []row
	for _, id := range ids {
		if m := n.m[id]; m != nil {
			rows = append(rows, row{id, *m})
			delete(n.dirty, id)
		}
	}
	db := n.store.db
	n.mu.Unlock()
	var errs []error
	for _, r := range rows {
		_, err := db.Exec(`INSERT INTO stations (id, near, own, name, staff_name, vessel_name, signed_ts, signed_at, via, client, minted_by) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET near=excluded.near, own=excluded.own, name=excluded.name, vessel_name=excluded.vessel_name,
			staff_name=excluded.staff_name, staff_write_marker=1-stations.staff_write_marker,
			signed_ts=excluded.signed_ts, signed_at=excluded.signed_at,
			via=excluded.via, client=excluded.client, minted_by=excluded.minted_by`,
			r.id, r.m.Near, r.m.Own, r.m.Name, r.m.StaffName, r.m.VesselName, r.m.SignedTS, r.m.SignedAt, r.m.Via, r.m.Client, r.m.MintedBy)
		if err != nil {
			errs = append(errs, err)
			n.mu.Lock()
			n.dirty[r.id] = true
			n.mu.Unlock()
		}
	}
	return errors.Join(errs...)
}

// decorate fills a row's name fields from its station's.
func (n *stationNames) decorate(r *stationRow) {
	id := r.Station
	n.mu.Lock()
	defer n.mu.Unlock()
	switch sourceKind(r.Source) {
	case "udp", "mmsi": // mmsi: is a UDP station its own !AIVDO re-keyed
		r.Via = "udp"
		if m := n.m[r.Source]; m != nil && !n.locked[r.Source] && !n.locked[id] {
			r.mint = m.MintedBy // a UDP station a token claimed with bind_ip
		}
	case "station":
		// By the source, the token's own station, so a node's stations show how the node feeds.
		if m := n.m[r.Source]; m != nil {
			r.Via = m.Via
			if !n.locked[r.Source] && !n.locked[id] { // the client's own words, as a name is
				r.Client, r.mint = m.Client, m.MintedBy
			}
		}
	}
	m := n.m[id]
	if m == nil {
		return
	}
	r.Near, r.MMSI = m.Near, m.Own
	if n.locked[id] {
		return
	}
	r.Name, r.NameFrom = m.displayName()
}

func (m *stationMeta) displayName() (string, string) {
	switch {
	case m.StaffName != "":
		return m.StaffName, "staff"
	case m.Name != "":
		return m.Name, "operator"
	case m.VesselName != "":
		return m.VesselName, "vessel"
	case m.ownName != "":
		return m.ownName, "vessel"
	}
	return "", ""
}

// clientMax bounds a stored User-Agent product. AIS-catcher/0.61 and signalk-aiscast/1.4.0 are well inside it,
// and a node's aiscast/<revision>-modified fits.
const clientMax = 64

// clientProduct is the leading product of a User-Agent, its name and version such as AIS-catcher/0.61, and ""
// for one that is absent, too long, or holds anything but the characters a product is written in. The rest of
// the header, which describes the machine, is never kept.
func clientProduct(ua string) string {
	f := strings.Fields(ua) // a tab separates a product from what follows as a space does
	if len(f) == 0 || len(f[0]) > clientMax {
		return ""
	}
	p := f[0]
	for _, r := range p {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-._+/", r)) {
			return ""
		}
	}
	return p
}

// knownFeeders are the products a receiver description or an MQTT client id may name. Both are text an operator
// can type, and a shape alone would publish a vessel's number or a person's callsign written as name/123, so a
// name outside this list names nothing. A User-Agent is not held to it: software writes that.
var knownFeeders = map[string]bool{"AIS-catcher": true, "docker-shipfeeder": true}

// feederProduct is name/version as a client, or "" unless name is a known feeder and version starts with a digit
// and holds no slash.
func feederProduct(name, version string) string {
	if !knownFeeders[name] || version == "" || version[0] < '0' || version[0] > '9' || strings.Contains(version, "/") {
		return ""
	}
	return clientProduct(name + "/" + version)
}

// receiverProduct is the client an AIS-catcher envelope's receiver description names, in the form a User-Agent
// product takes: "AIS-catcher v0.71" is AIS-catcher/0.71.
func receiverProduct(description string) string {
	f := strings.Fields(description)
	if len(f) < 2 {
		return ""
	}
	return feederProduct(f[0], strings.TrimPrefix(f[1], "v"))
}

// clientIDProduct is the client an MQTT client id names when a feeder set it to its product and version, as
// docker-shipfeeder/2026.10. Most client ids are random or name a host, and name nothing.
func clientIDProduct(id string) string {
	name, version, ok := strings.Cut(id, "/")
	if !ok || feederProduct(name, version) != id {
		return ""
	}
	return id
}

// mintedBy names what asked for a token: "web" for a browser page, which sends an Origin and whose User-Agent
// names only the browser, else the request's User-Agent product. /v1/stats publishes the value, and a page's
// host can name one station's operator, so no host is kept.
func mintedBy(r *http.Request) string {
	if r.Header.Get("Origin") != "" {
		return "web"
	}
	return clientProduct(r.Header.Get("User-Agent"))
}

// noteFeed records how a token's station last fed and with what. It is called for each accepted ingest request,
// so it writes nothing itself: a change waits for the next flush.
func (n *stationNames) noteFeed(id, via, client string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if m := n.m[id]; m != nil && m.Via == via && m.Client == client {
		return
	}
	m := n.meta(id)
	m.Via, m.Client = via, client
	n.dirty[id] = true
}

// noteMint records what asked for the tokens of the given stations. The caller saves them.
func (n *stationNames) noteMint(ids []string, by string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, id := range ids {
		n.meta(id).MintedBy = by
		n.dirty[id] = true
	}
}

// decideOwn picks a station's own vessel from the MMSIs it sent as !AIVDO and when it last sent each. Only
// MMSIs with a known country count. With none, the previous decision stands (a moored boat may be silent for
// days); with two inside ownSettle, there is no own vessel until one has had the hour alone.
func decideOwn(cands map[uint32]int64, now time.Time) (mmsi uint32, decided bool) {
	var latest uint32
	var latestT int64
	n := 0
	for m, t := range cands {
		if flagOf(m) == "" {
			continue
		}
		n++
		if t > latestT {
			latest, latestT = m, t
		}
	}
	if n == 0 {
		return 0, false
	}
	settle := now.Add(-ownSettle).Unix()
	for m, t := range cands {
		if m != latest && flagOf(m) != "" && t > settle {
			return 0, true
		}
	}
	return latest, true
}

// runStationNames refreshes own vessels every minute and coverage labels every labelEvery minutes, and
// saves what changed. The first label pass waits a minute, for stations to report after a restart.
func (p *Pipeline) runStationNames() {
	for i := 0; ; i++ {
		now := time.Now()
		p.refreshOwn(now)
		if i%labelEvery == 1 {
			p.refreshLabels(now)
		}
		if err := p.names.flush(); err != nil {
			log.Printf("station names: %v", err)
		}
		time.Sleep(time.Minute)
	}
}

func (p *Pipeline) refreshOwn(now time.Time) {
	// Until the candidates from before the start are back, a station's may be only part of them, so nothing is
	// decided; the vessels already decided keep their names.
	owns := p.stations.ownShips()
	if p.stations.ownPending.Load() {
		owns = nil
	}
	type pick struct {
		id   string
		mmsi uint32
	}
	var picks []pick
	n := p.names
	n.mu.Lock()
	for id, cands := range owns {
		mmsi, decided := decideOwn(cands, now)
		m := n.meta(id)
		if decided && m.Own != mmsi {
			m.Own = mmsi
			n.dirty[id] = true
		}
	}
	for id, m := range n.m {
		if m.Own != 0 {
			picks = append(picks, pick{id, m.Own})
		}
	}
	n.mu.Unlock()
	names := map[string]string{}
	for _, pk := range picks { // outside the lock: the vessel record is a SQLite read
		if name, _, err := p.vesselName(pk.mmsi); err == nil {
			names[pk.id] = name
		}
	}
	n.mu.Lock()
	for id, name := range names {
		if m := n.m[id]; m != nil {
			m.ownName = name
		}
	}
	n.mu.Unlock()
}

// refreshLabels labels each volunteer station by the place nearest the median of its finest coverage cells over
// the coverage map's window, its own ship's included as every position it heard is, for those with at least
// labelMinPoints cells.
func (p *Pipeline) refreshLabels(now time.Time) {
	p.vmu.RLock()
	var s stationSeries
	if p.ch != nil {
		s = p.ch.series
	}
	p.vmu.RUnlock()
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	first, last := coverageWindow(now) // the coverage map's complete days, today's partial one left out
	points, err := s.stationPoints(ctx, first, last)
	if err != nil {
		log.Printf("station labels: %v", err)
		return
	}
	labels := make(map[string]string, len(points))
	for id, pts := range points {
		if len(pts) < labelMinPoints {
			continue
		}
		lats, lons := make([]float64, len(pts)), make([]float64, len(pts))
		for i, pt := range pts {
			lats[i], lons[i] = pt[0], pt[1]
		}
		lat, lon := medianPoint(lats, lons)
		labels[id] = nearLabel(lat, lon)
	}
	n := p.names
	n.mu.Lock()
	defer n.mu.Unlock()
	for id, l := range labels {
		if m := n.meta(id); m.Near != l {
			m.Near = l
			n.dirty[id] = true
		}
	}
}

// ---- names at mint ----

// normalizeName trims a name and collapses its whitespace. It returns "" for a name that breaks the
// character rules: letters, marks, digits, spaces, and a little punctuation, so no control characters,
// bidi overrides, emoji, URLs, or addresses.
func normalizeName(s string) (string, error) {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "", nil
	}
	if n := len([]rune(s)); n > nameMaxRunes {
		return "", errors.New("a name is at most " + strconv.Itoa(nameMaxRunes) + " characters")
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsDigit(r) && !strings.ContainsRune(" .,'-&()/#", r) {
			return "", errors.New("a name may use letters, digits, spaces, and . , ' - & ( ) / #")
		}
	}
	lower := strings.ToLower(s)
	if strings.Contains(lower, "www.") {
		return "", errors.New("a name may not be a web address")
	}
	if reservedName(lower) {
		return "", errors.New("that name is reserved")
	}
	return s, nil
}

// reservedName: names that would pass a station off as the project's own, or as an authority. The brand
// words are refused anywhere; the rest only as whole words, so "Badminton Bay" passes.
func reservedName(lower string) bool {
	for _, w := range []string{"open waters", "openwaters", "aiscast"} {
		if strings.Contains(lower, w) {
			return true
		}
	}
	words := " " + strings.Join(strings.FieldsFunc(lower, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }), " ") + " "
	for _, w := range []string{"official", "admin", "moderator", "uscg", "coast guard", "noaa"} {
		if strings.Contains(words, " "+w+" ") {
			return true
		}
	}
	return false
}

// firstSigned is when, by the server's clock, a signed mint was first accepted for the station id: unix
// seconds, 0 if never. A record from before SignedAt was kept has only SignedTS, and answers 1, as old as
// can be. SignedTS itself is the client's own ts and is never used for this.
func (n *stationNames) firstSigned(id string) int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	m := n.m[id]
	switch {
	case m == nil:
		return 0
	case m.SignedAt > 0:
		return m.SignedAt
	case m.SignedTS > 0:
		return 1
	}
	return 0
}

// signedBefore reports whether a signed mint has been accepted for the station id: its key has held a token.
func (n *stationNames) signedBefore(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	m := n.m[id]
	return m != nil && m.SignedTS > 0
}

// checkMint decides whether a signed mint for the station id may go ahead: the signature must verify, and its ts
// must be within mintSkew and later than the last one accepted for the key, so a request is never accepted twice.
func (n *stationNames) checkMint(id string, k mintKey, req mintRequest, now time.Time) error {
	if d := now.Sub(time.Unix(req.TS, 0)); d > mintSkew || d < -mintSkew { // before the signature: it costs nothing
		return errors.New("ts must be within 5 minutes of the server clock")
	}
	if !k.verify(mintSignature(req), req.Sig) {
		return errors.New("signature does not verify")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	m := n.m[id]
	if m != nil && req.TS <= m.SignedTS {
		return errors.New("ts must be later than the last signed request")
	}
	m = n.meta(id)
	m.SignedTS = req.TS
	if m.SignedAt == 0 {
		m.SignedAt = now.Unix()
	}
	n.dirty[id] = true
	return nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (n *stationNames) nameTaken(name string, mine map[string]bool) bool {
	for id, m := range n.m {
		if !mine[id] && (strings.EqualFold(m.Name, name) || strings.EqualFold(m.StaffName, name)) {
			return true
		}
	}
	return false
}

// applyNames stores a signed mint's names on its stations: the token's own, and the UDP station of the
// requester's address when it binds it. A name that breaks a rule is skipped and the reason returned; the
// mint still goes ahead, because a refused name must never stop a station sharing data. A line break is the
// exception: checkMintFields refuses it before here, since the signed lines could not tell it from the next field.
func (n *stationNames) applyNames(ids []string, req mintRequest, now time.Time) string {
	if req.Name == nil && req.VesselName == nil {
		return ""
	}
	name, err := normalizeName(deref(req.Name))
	if err != nil {
		return err.Error()
	}
	vessel, err := normalizeName(deref(req.VesselName))
	if err != nil {
		return err.Error()
	}
	n.wmu.Lock()
	defer n.wmu.Unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, id := range ids {
		if n.locked[id] {
			return "this station's name is locked"
		}
	}
	if req.Name != nil && name != "" {
		mine := map[string]bool{}
		for _, id := range ids {
			mine[id] = true
		}
		if n.nameTaken(name, mine) {
			return "another station already has that name"
		}
	}
	day := now.Add(-24 * time.Hour).Unix()
	key := ids[0]
	recent := n.changes[key][:0]
	for _, t := range n.changes[key] {
		if t > day {
			recent = append(recent, t)
		}
	}
	if len(recent) >= nameChangesDay {
		n.changes[key] = recent
		return "too many name changes today"
	}
	n.changes[key] = append(recent, now.Unix())
	for _, id := range ids {
		m := n.meta(id)
		if req.Name != nil && m.Name != name {
			m.Name = name
			m.StaffName = ""
		}
		if req.VesselName != nil {
			m.VesselName = vessel
		}
		n.dirty[id] = true
	}
	return ""
}

// stationsSchema is the stations table in the vessel record.
const stationsSchema = `
CREATE TABLE IF NOT EXISTS stations (
	id          TEXT    PRIMARY KEY,           -- base station id: station:ed25519:<key>, station:mldsa44:<key hash>, udp:<hash>, mmsi:<n>
	near        TEXT    NOT NULL DEFAULT '',   -- coverage label
	own         INTEGER NOT NULL DEFAULT 0,    -- own vessel's MMSI, from its !AIVDO
	name        TEXT    NOT NULL DEFAULT '',   -- chosen by the operator
	staff_name  TEXT    NOT NULL DEFAULT '',   -- applied by staff
	staff_write_marker INTEGER NOT NULL DEFAULT 0, -- flips on writes that know about staff_name
	vessel_name TEXT    NOT NULL DEFAULT '',   -- sent by the Signal K plugin
	signed_ts   INTEGER NOT NULL DEFAULT 0,    -- ts of the last accepted signed mint
	signed_at   INTEGER NOT NULL DEFAULT 0,    -- first signed mint, unix seconds; unsigned mints refused after
	via         TEXT    NOT NULL DEFAULT '',   -- transport of the last accepted ingest request
	client      TEXT    NOT NULL DEFAULT '',   -- the software that request named
	minted_by   TEXT    NOT NULL DEFAULT ''    -- what asked for the last token
);`
