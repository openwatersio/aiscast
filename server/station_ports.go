package main

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/adrianmo/go-nmea"
)

// Station ports: a UDP port of its own for a station whose receiver can only send plain NMEA over UDP and so
// cannot carry a token. The port names the station: whatever arrives on it, from any address, is filed under
// station:<sub>, as that token's HTTP, WebSocket and MQTT data is.
//
// Anyone who knows a port can send as its station, so a port appears only in the answer to its own token, never
// in a log, a metric or a public response. Asking with rotate moves the station off a port others have learned.
// One sender can reach every port by trying them all, so nothing sent to one decides a station's own vessel, and with
// it the station's name (portLine).
//
// A port stays its station's, heard or not, until the range has no unused port left. Then pickLocked reclaims
// the ones least likely to be missed. A port a station left rests for as long as there are others to give, since
// a receiver may still be sending to it.

const (
	defaultStationPorts = "20000-29999" // below Linux's ephemeral ports, which start at 32768

	portRotationsPerDay = 3                    // per station
	portsPerDay         = 10                   // assigned to one caller: an IPv4 address or an IPv6 /48
	portsPer30Days      = 50                   // likewise
	portCallerKeep      = 30 * 24 * time.Hour  // how long a port remembers the keyed hash of its caller
	portReuseAfter      = 24 * time.Hour       // the least a left port rests, and a port never heard is kept
	portSilentKeep      = 365 * 24 * time.Hour // how long a port that was heard is kept once silent; a boat can be laid up for a season
	portHeardEvery      = time.Hour            // how stale the saved time a port was last heard may be
	portReadBuffer      = 32 << 10             // bytes a port's socket queues, which Linux doubles: a flood of the whole range then holds megabytes by the hundred, not gigabytes
	portBindTries       = 16                   // ports tried for one request before giving up
)

const stationPortsSchema = `
CREATE TABLE IF NOT EXISTS station_ports (
	port        INTEGER PRIMARY KEY,
	sub         TEXT    NOT NULL,             -- the token subject whose station the port is
	caller      TEXT    NOT NULL DEFAULT '',  -- keyed hash of the address that asked, cleared after 30 days
	assigned_at INTEGER NOT NULL,             -- unix seconds, as are the others
	heard_at    INTEGER NOT NULL DEFAULT 0,   -- the last sentence, to the hour; 0 = never
	released_at INTEGER NOT NULL DEFAULT 0    -- when its station left it; 0 = still the station's
);`

// stationPortRange reads STATION_UDP_HOST and STATION_UDP_PORTS. An empty host is the feature off. A value that
// does not parse is an error rather than off, since every station's port would close without a word.
func stationPortRange(host, ports string) (lo, hi int, err error) {
	if strings.ContainsAny(host, "/ \t") || strings.Contains(host, ":") && net.ParseIP(host) == nil {
		return 0, 0, fmt.Errorf("STATION_UDP_HOST=%q: want a host name or an address, with no port", host)
	}
	a, b, ok := strings.Cut(ports, "-")
	lo, errLo := strconv.Atoi(strings.TrimSpace(a))
	hi, errHi := strconv.Atoi(strings.TrimSpace(b))
	if !ok || errLo != nil || errHi != nil || lo < 1024 || hi > 65535 || lo > hi {
		return 0, 0, fmt.Errorf("STATION_UDP_PORTS=%q: want <first>-<last> within 1024-65535", ports)
	}
	return lo, hi, nil
}

// stationPortsClear is an error when a listener of UDP_ADDR has a port in the stations' range: whichever of the two
// bound it first would file the other's data as its own.
func stationPortsClear(shared []*udpListener, lo, hi int) error {
	for _, l := range shared {
		_, name, _ := net.SplitHostPort(l.addr)
		if port, err := net.LookupPort("udp", name); err == nil && lo <= port && port <= hi {
			return fmt.Errorf("UDP_ADDR entry %q is within STATION_UDP_PORTS (%d-%d): move one of them", l.label, lo, hi)
		}
	}
	return nil
}

type stationPort struct {
	port     int
	sub      string
	caller   string
	assigned int64 // unix seconds, as are the rest
	released int64
	heard    atomic.Int64
	saved    int64          // heard as the record has it
	conn     net.PacketConn // nil while not listening
}

func listenStationPort(port int) (net.PacketConn, error) {
	pc, err := net.ListenPacket("udp", ":"+strconv.Itoa(port))
	if err == nil {
		pc.(*net.UDPConn).SetReadBuffer(portReadBuffer) // best effort: the port works with the default too
	}
	return pc, err
}

type stationPorts struct {
	host   string
	lo, hi int
	db     *sql.DB
	listen func(port int) (net.PacketConn, error)
	now    func() time.Time

	datagrams atomic.Int64

	mu     sync.Mutex // held across the write to the record, so requests are answered in the order it has them
	byPort map[int]*stationPort
	bySub  map[string]*stationPort // the port each station holds
}

// newStationPorts reads the assignments back from the record. One outside lo-hi is left there and not opened: the
// firewall goes with the range, and its station gets a new port when it next asks.
func newStationPorts(host string, lo, hi int, db *sql.DB) (*stationPorts, error) {
	sp := &stationPorts{host: host, lo: lo, hi: hi, db: db, now: time.Now, byPort: map[int]*stationPort{}, bySub: map[string]*stationPort{},
		// One socket for both families, as the wildcard address gives on a host with IPv6.
		listen: listenStationPort}
	rows, err := db.Query(`SELECT port, sub, caller, assigned_at, heard_at, released_at FROM station_ports WHERE port BETWEEN ? AND ?`, lo, hi)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		s := &stationPort{}
		if err := rows.Scan(&s.port, &s.sub, &s.caller, &s.assigned, &s.saved, &s.released); err != nil {
			return nil, err
		}
		s.heard.Store(s.saved)
		sp.byPort[s.port] = s
		if s.released == 0 {
			sp.bySub[s.sub] = s
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err // with some ports missing, they would be given to other stations
	}
	return sp, nil
}

// forgetPortCallers clears the callers older than portCallerKeep from the whole table, ports outside the range included.
func forgetPortCallers(db *sql.DB, now time.Time) error {
	_, err := db.Exec(`UPDATE station_ports SET caller = '' WHERE caller != '' AND assigned_at < ?`, now.Add(-portCallerKeep).Unix())
	return err
}

// runForgetPortCallers runs whenever there is a record, since one holds callers after the feature is turned off too.
func runForgetPortCallers(db *sql.DB) {
	for ; ; time.Sleep(time.Hour) {
		if err := forgetPortCallers(db, time.Now()); err != nil {
			log.Printf("station ports: %v", err)
		}
	}
}

// portCaller names who asks for ports, for the limits on how many one caller is given: an IPv4 address or an IPv6
// /48, hashed. A /48 rather than the /64 other limits count by, since one is free to anyone from a tunnel broker and
// holds more /64s than the range has ports. The label keeps the hash from matching a UDP station id.
func portCaller(ip string) string {
	key := addrKey(ip)
	if w := wideKey(key); w != "" {
		key = w
	}
	m := hmac.New(sha256.New, stationSalt)
	m.Write([]byte("station-port\x00" + key))
	return hex.EncodeToString(m.Sum(nil)[:12])
}

// portErr is a socket error without the address net.OpError prints, which holds the port.
func portErr(err error) error {
	var oe *net.OpError
	if errors.As(err, &oe) {
		return oe.Err
	}
	return err
}

// portRefusal is why a station was given no port, safe to show the client.
type portRefusal struct {
	status int
	msg    string
	retry  time.Duration
}

func (e *portRefusal) Error() string { return e.msg }

// openLocked starts listening on a port its station holds. A revoked subject's stays closed.
func (p *Pipeline) openLocked(s *stationPort) error {
	if s.conn != nil || p.auth.isRevoked(s.sub) {
		return nil
	}
	pc, err := p.ports.listen(s.port)
	if err != nil {
		return portErr(err)
	}
	s.conn = pc
	go p.serveStationPort(s, pc)
	return nil
}

func (s *stationPort) close() {
	if s.conn != nil {
		s.conn.Close()
		s.conn = nil
	}
}

// openStationPorts listens on every assigned port that is not open yet, and closes the ones whose token the entitlement
// feed has revoked since. One that cannot be bound stays its
// station's, and the next minute's pass tries it again.
func (p *Pipeline) openStationPorts() (open, failed int) {
	sp := p.ports
	sp.mu.Lock()
	defer sp.mu.Unlock()
	var first error
	for _, s := range sp.bySub {
		if p.auth.isRevoked(s.sub) {
			s.close()
		}
		if err := p.openLocked(s); err != nil {
			failed++
			first = cmp.Or(first, err)
		} else if s.conn != nil {
			open++
		}
	}
	if failed > 0 {
		log.Printf("station ports: %d of %d did not open: %v", failed, len(sp.bySub), first)
	}
	return open, failed
}

// runStationPorts retries ports that did not open, closes revoked ones, and saves when each was last heard.
func (p *Pipeline) runStationPorts() {
	for range time.Tick(time.Minute) {
		p.openStationPorts()
		if err := p.ports.save(false); err != nil {
			log.Printf("station ports: %v", err)
		}
	}
}

// save writes when ports were last heard, those that moved by portHeardEvery or every one that moved with all set,
// and drops callers older than portCallerKeep from memory, as forgetPortCallers does from the record.
func (sp *stationPorts) save(all bool) error {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	forget := sp.now().Add(-portCallerKeep).Unix()
	var heard []*stationPort
	times := map[*stationPort]int64{}
	for _, s := range sp.byPort {
		if h := s.heard.Load(); h != s.saved && (all || s.saved == 0 || h-s.saved >= int64(portHeardEvery/time.Second)) {
			heard, times[s] = append(heard, s), h
		}
		if s.caller != "" && s.assigned < forget {
			s.caller = ""
		}
	}
	if len(heard) == 0 {
		return nil
	}
	tx, err := sp.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, s := range heard {
		if _, err := tx.Exec(`UPDATE station_ports SET heard_at = ? WHERE port = ?`, times[s], s.port); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, s := range heard {
		s.saved = times[s]
	}
	return nil
}

// stationPortFor is the port of sub's station, assigning one when it has none or when rotate asks for another. ip is
// the address that asked.
func (p *Pipeline) stationPortFor(sub, ip string, rotate bool) (int, error) {
	sp := p.ports
	sp.mu.Lock()
	defer sp.mu.Unlock()
	now := sp.now()
	have := sp.bySub[sub]
	if have != nil && !rotate {
		if err := p.openLocked(have); err != nil {
			log.Printf("station ports: %s's did not open: %v", stationSource(sub), err)
			return 0, &portRefusal{status: http.StatusServiceUnavailable, retry: time.Minute, msg: `this station's port cannot be opened right now; try again, or send {"rotate": true} for another`}
		}
		return have.port, nil
	}
	caller := portCaller(ip)
	if err := sp.refusedLocked(sub, caller, have != nil, now); err != nil {
		return 0, err
	}
	s, err := sp.pickLocked(sub, now)
	if err != nil {
		return 0, err
	}
	s.sub, s.caller, s.assigned = sub, caller, now.Unix()
	if err := sp.assignLocked(s, now); err != nil {
		s.close()
		log.Printf("station ports: %v", err)
		return 0, &portRefusal{status: http.StatusInternalServerError, msg: "could not save the port; try again"}
	}
	if old := sp.byPort[s.port]; old != nil && sp.bySub[old.sub] == old {
		delete(sp.bySub, old.sub)
	}
	if have != nil {
		have.released = now.Unix()
		have.close()
	}
	sp.byPort[s.port], sp.bySub[sub] = s, s
	go p.serveStationPort(s, s.conn)
	return s.port, nil
}

// refusedLocked is the limit a request for a new port is past, if any. The counts come from the ports themselves: one
// counts until another station gets it, portReuseAfter at the soonest, so only a full range loosens the 30-day limit.
func (sp *stationPorts) refusedLocked(sub, caller string, rotating bool, now time.Time) error {
	day, month := now.Add(-24*time.Hour).Unix(), now.Add(-portCallerKeep).Unix()
	var rotated, inDay, inMonth []int64
	for _, s := range sp.byPort {
		if s.sub == sub && s.released > day {
			rotated = append(rotated, s.released)
		}
		if s.caller == caller && s.assigned > day {
			inDay = append(inDay, s.assigned)
		}
		if s.caller == caller && s.assigned > month {
			inMonth = append(inMonth, s.assigned)
		}
	}
	// past refuses when max of at fall inside the window that began at since, until enough of them leave it.
	past := func(at []int64, max int, since int64, msg string) error {
		if len(at) < max {
			return nil
		}
		slices.Sort(at)
		return &portRefusal{status: http.StatusTooManyRequests, retry: time.Duration(at[len(at)-max]-since) * time.Second, msg: msg}
	}
	if rotating {
		if err := past(rotated, portRotationsPerDay, day, fmt.Sprintf("a station can change its port %d times a day", portRotationsPerDay)); err != nil {
			return err
		}
	}
	if err := past(inDay, portsPerDay, day, fmt.Sprintf("this address has been given %d ports today", portsPerDay)); err != nil {
		return err
	}
	return past(inMonth, portsPer30Days, month, fmt.Sprintf("this address has been given %d ports in 30 days", portsPer30Days))
}

// pickLocked opens a port for sub: a random one never assigned, so that knowing one port does not give away the next. With none left it reclaims, the longest unused first: ports their stations left, then ports
// silent for portSilentKeep, then ports never heard.
func (sp *stationPorts) pickLocked(sub string, now time.Time) (*stationPort, error) {
	var unused []int
	for port := sp.lo; port <= sp.hi; port++ {
		if sp.byPort[port] == nil {
			unused = append(unused, port)
		}
	}
	rand.Shuffle(len(unused), func(i, j int) { unused[i], unused[j] = unused[j], unused[i] })
	for _, port := range unused[:min(len(unused), portBindTries)] {
		pc, err := sp.listen(port)
		if err == nil {
			return &stationPort{port: port, conn: pc}, nil
		}
		// Short of sockets, say. Reclaiming would free one, at the cost of a station that still holds its port.
		if !errors.Is(err, syscall.EADDRINUSE) {
			log.Printf("station ports: a new one did not open: %v", portErr(err))
			return nil, &portRefusal{status: http.StatusServiceUnavailable, retry: time.Minute, msg: "no port can be opened right now; try again"}
		}
	}
	if len(unused) > portBindTries {
		log.Printf("station ports: %d unused ports in a row are in use by something else", portBindTries)
		return nil, &portRefusal{status: http.StatusServiceUnavailable, retry: time.Minute, msg: "no port can be opened right now; try again"}
	}
	type reclaim struct {
		s     *stationPort
		kind  int
		since int64
	}
	var old []reclaim
	rested, silent := now.Add(-portReuseAfter).Unix(), now.Add(-portSilentKeep).Unix()
	for _, s := range sp.byPort {
		switch h := s.heard.Load(); {
		case s.sub == sub && s.released == 0: // the port a rotation is leaving
		case s.released > 0:
			if s.released <= rested {
				old = append(old, reclaim{s, 0, s.released})
			}
		case h > 0:
			if h <= silent {
				old = append(old, reclaim{s, 1, h})
			}
		case s.assigned <= rested:
			old = append(old, reclaim{s, 2, s.assigned})
		}
	}
	slices.SortFunc(old, func(a, b reclaim) int { return cmp.Or(a.kind-b.kind, cmp.Compare(a.since, b.since)) })
	for _, r := range old[:min(len(old), portBindTries)] {
		r.s.close() // reopened by the next minute's pass should the new assignment not be saved
		if pc, err := sp.listen(r.s.port); err == nil {
			return &stationPort{port: r.s.port, conn: pc}, nil
		}
	}
	log.Printf("station ports: none left to assign, with %d of %d held", len(sp.bySub), sp.hi-sp.lo+1)
	return nil, &portRefusal{status: http.StatusServiceUnavailable, retry: time.Hour, msg: "no ports left"}
}

// assignLocked saves s as its station's port and any other port the station held as left, the ones outside the
// range included, all or nothing.
func (sp *stationPorts) assignLocked(s *stationPort, now time.Time) error {
	tx, err := sp.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE station_ports SET released_at = ? WHERE sub = ? AND released_at = 0`, now.Unix(), s.sub); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO station_ports (port, sub, caller, assigned_at) VALUES (?, ?, ?, ?)`, s.port, s.sub, s.caller, s.assigned); err != nil {
		return err
	}
	return tx.Commit()
}

// aisSentence is the type of the AIS sentence line is shaped as, "VDM" or "VDO", after any TAG block, or "".
func aisSentence(line string) string {
	line = strings.TrimSpace(line)
	if rest, ok := strings.CutPrefix(line, `\`); ok {
		_, line, _ = strings.Cut(rest, `\`)
	}
	if len(line) > 7 && line[0] == '!' && (line[3:7] == "VDM," || line[3:7] == "VDO,") {
		return line[3:6]
	}
	return ""
}

// portLine is a line sent to a station port as it is to be ingested, and whether it is to be. An own-ship !--VDO
// becomes the same report as !--VDM here, before the archive, so that live, in a replay, on a hub or on a node it is
// a vessel the station heard and never the station's own.
func portLine(line string) (string, bool) {
	line = strings.TrimSpace(line)
	typ := aisSentence(line)
	if typ == "" {
		return "", false
	}
	parse := func(line string) (vdm nmea.VDMVDO, ok bool) {
		s, err := nmea.Parse(stripTrailingFields(line)) // as ingestLine does
		if err != nil {
			return vdm, false
		}
		vdm, ok = s.(nmea.VDMVDO)
		return vdm, ok
	}
	vdm, ok := parse(line)
	if !ok {
		// Makes no event. A VDM is left to be counted as a parse error. A corrupt VDO is dropped, so that the archive holds
		// no own-ship claim from a port for a more lenient reader to believe.
		return line, typ == "VDM"
	}
	// The assembler tells a VDO's fragments from a VDM's by one bit of a key that a longer sequence id spills into, and
	// would join this fragment to an own-ship message the station sent with its token.
	if vdm.MessageID < 0 || vdm.MessageID > 9 {
		return "", false
	}
	// Whoever sends a line chooses its TAG block. A udp: or mmsi: source would file it as a node's relayed sender, apart
	// from the station and from BLOCKED_STATIONS.
	tag := vdm.TagBlock.Source
	if strings.HasPrefix(tag, "udp:") || strings.HasPrefix(tag, "mmsi:") {
		return "", false
	}
	if vdm.Type == nmea.TypeVDO {
		if tag == "self" {
			return "", false // built from GPS, which only a VDO can say: as a VDM it would pass for a reception
		}
		line = ownShipToVDM(line)
		if vdm, ok = parse(line); !ok || vdm.Type == nmea.TypeVDO {
			return "", false // a $ or ! in a field hides the sentence's start from ownShipToVDM
		}
	}
	return line, true
}

// serveStationPort ingests what arrives on s's port until pc closes. The source is station:<sub>, never udp:, and the
// sender's address decides nothing but its own limit.
func (p *Pipeline) serveStationPort(s *stationPort, pc net.PacketConn) {
	src := stationSource(s.sub)
	who := banWho{class: banToken, sub: s.sub}
	buf := make([]byte, 4096)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				log.Printf("station ports: %s: %v", src, portErr(err))
				p.ports.mu.Lock()
				if s.conn == pc {
					s.close() // the next minute's pass reopens it
				}
				p.ports.mu.Unlock()
			}
			return
		}
		p.ports.datagrams.Add(1)
		if wait, _ := p.bans.hold(who); wait > 0 || p.auth.isRevoked(s.sub) { // a revoked one closes on the next minute's pass
			continue
		}
		ip, _, _ := net.SplitHostPort(from.String())
		now := time.Now()
		fed := false
		for _, line := range strings.Split(string(buf[:n]), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			// The port first: a flood from made-up addresses then adds no more of them to udpLimit than it allows.
			if !stationPortLimit.allow(s.sub) {
				p.refuse("station_port", "")
				break
			}
			if !udpLimit.allow(ip) {
				p.refuse("udp", "")
				break
			}
			line, ok := portLine(line)
			if !ok {
				continue // what scanners send is not the station's: it would open an archive file for one never heard
			}
			p.Ingest(Reception{Source: src, Station: src, RecvTime: now, Body: line, Published: true})
			fed = true
		}
		if fed {
			s.heard.Store(p.ports.now().Unix())
			p.names.noteFeed(src, "udp", "")
		}
	}
}

// serveUDPPort answers POST /v1/udp-port with the port of the token's station.
func (p *Pipeline) serveUDPPort(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Link", "<"+agreementURL+`>; rel="terms-of-service"`)
	p.api(corsHeaders, p.assignUDPPort)(w, r)
}

func (p *Pipeline) assignUDPPort(w http.ResponseWriter, r *http.Request) {
	answer := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(v)
	}
	fail := func(status int, msg string) { answer(status, map[string]string{"error": msg}) }
	if r.Method != http.MethodPost {
		fail(http.StatusMethodNotAllowed, "POST only")
		return
	}
	// A personal token an operator locked to an address does not get a port, which takes data from any.
	cl, err := p.socketClaims(r)
	if err != nil || cl == nil || cl.Role != "personal" || len(cl.CIDR) > 0 && !cl.boundCIDR() {
		fail(http.StatusUnauthorized, "a personal token is required")
		return
	}
	var req struct {
		Rotate bool `json:"rotate"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		fail(http.StatusBadRequest, "bad json")
		return
	}
	if p.ports == nil {
		fail(http.StatusServiceUnavailable, "this server does not assign station ports")
		return
	}
	port, err := p.stationPortFor(cl.Sub, clientIP(r), req.Rotate)
	if err != nil {
		var ref *portRefusal
		errors.As(err, &ref)
		if ref.retry > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(retrySecs(ref.retry)))
		}
		fail(ref.status, ref.msg)
		return
	}
	answer(http.StatusOK, map[string]any{"host": p.ports.host, "port": port})
}

// counts is how many ports stations hold, how many of those are open, and how many were left and rest.
func (sp *stationPorts) counts() (held, open, left int) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	for _, s := range sp.bySub {
		if s.conn != nil {
			open++
		}
	}
	return len(sp.bySub), open, len(sp.byPort) - len(sp.bySub)
}
