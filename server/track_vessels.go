package main

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// How many different vessels a free caller may open older history for: trackVesselsFree in any trackVesselsKeep. An
// account whose plan is on trial may open trackVesselsTrial, and a paid one any number. A vessel once opened stays open for trackVesselsKeep, and its last trackWindow is always open. A person looks up a few
// vessels and comes back to them, which costs nothing more; copying the archive means a new vessel every time.
//
// The counts are rows of the vessel record, so a restart keeps them: a keyed hash of the caller, the vessel, and when
// it was opened, deleted by the first hourly sweep after trackVesselsKeep. A row is written only for an answer that held an older position,
// so a refused, failed or empty request costs the caller nothing, and the rate limits bound how fast rows arrive.

const (
	trackVesselsFree  = 100
	trackVesselsTrial = 500
	trackVesselsKeep  = 30 * 24 * time.Hour
	trackVesselsMax   = 2_000_000 // rows, about 150 MB; the sweep drops the oldest past it, which shortens trackVesselsKeep
)

const trackVesselsSchema = `
CREATE TABLE IF NOT EXISTS track_vessels (
	who  BLOB    NOT NULL, -- keyed hash of the account, token or address that opened the vessel
	mmsi INTEGER NOT NULL,
	at   INTEGER NOT NULL, -- unix seconds
	PRIMARY KEY (who, mmsi)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS track_vessels_at ON track_vessels (at);`

// trackVessels holds the vessels being read, by caller. They take a place until the read ends, so requests in flight
// together cannot each take the last one.
type trackVessels struct {
	mu      sync.Mutex
	reading map[string]map[uint32]int
	written int64 // how many places have become rows
}

// trackPlace is one admitted request's hold on the vessel it reads. A nil one is a request that is not counted.
type trackPlace struct {
	p    *Pipeline
	who  []string
	mmsi uint32
	now  time.Time
}

// trackWho is a counted caller as the table names it. The label keeps the hash from matching any other the server makes.
func trackWho(kind, id string) string {
	m := hmac.New(sha256.New, stationSalt)
	m.Write([]byte("track-vessels\x00" + kind + "\x00" + id))
	return string(m.Sum(nil)[:12])
}

// trackVesselsLimit is how many vessels cl may open older history for, 0 for no limit, and the plan on trial that sets
// it, if one does. It goes by everything the token draws on, not the allowance this request was given: a contributor
// who tries a plan keeps what contributing earned, and no request can step from a trial to the free vessels.
func trackVesselsLimit(cl *Claims) (limit int, trial *Claims) {
	for _, o := range cl.choices() {
		switch {
		case lowTier(o):
		case o.Trial:
			if trial == nil { // the account's comes before a subscription token's own, which it shares a count with
				trial = o
			}
		default:
			return 0, nil
		}
	}
	if trial != nil {
		return trackVesselsTrial, trial
	}
	return trackVesselsFree, nil
}

// trackCallers are who cl opens vessels as: its account, so another token of the account adds nothing, or without one
// its address, and its token as well when it has one. A token the feed cannot place counts alone, so that a neighbor's
// use of the address does not refuse a new account during an outage of the accounts service.
func (p *Pipeline) trackCallers(cl *Claims, addr string, now time.Time) []string {
	var who []string
	placed := true
	if cl.Role == "personal" {
		if p.auth.knowsAccounts() {
			var a *account
			if a, placed = p.auth.entitlements.lastAccount(cl.Sub, now); a != nil {
				return []string{trackWho("account", a.id)}
			}
		}
		who = append(who, trackWho("token", cl.Sub))
	}
	if placed && addr != "" { // no address when an MCP client is in this process
		who = append(who, trackWho("address", addr))
	}
	return who
}

// takeTrackVessel admits cl, at addr, to mmsi's track from from, or says why not and how long until there is room.
// The caller settles the place it gets.
func (p *Pipeline) takeTrackVessel(cl *Claims, addr string, mmsi uint32, from, now time.Time) (place *trackPlace, msg string, wait time.Duration) {
	limit, trial := trackVesselsLimit(cl)
	if limit == 0 || !pastTrackWindow(from, now) || p.store == nil {
		return nil, "", 0
	}
	place = &trackPlace{p: p, who: p.trackCallers(cl, addr, now), mmsi: mmsi, now: now}
	if trial != nil { // apart from the account's free vessels, which a trial neither uses up nor starts with
		place.who = []string{trackWho("trial", cmp.Or(trial.Owner, trial.Sub))}
	}
	opened := make([]map[uint32]int64, len(place.who))
	read := func() (err error) {
		for i, who := range place.who {
			if opened[i], err = p.store.trackVesselsOf(who, now); err != nil {
				return err
			}
		}
		return nil
	}
	// The rows are read outside the lock, so a slow read holds up no other caller. A place that became a row meanwhile
	// would be in neither, so they are then read again, under the lock.
	t := &p.trackVessels
	t.mu.Lock()
	written := t.written
	t.mu.Unlock()
	err := read()
	t.mu.Lock()
	defer t.mu.Unlock()
	if err == nil && t.written != written {
		err = read()
	}
	if err != nil {
		log.Printf("track vessels: %v", err) // a limit that cannot be read refuses nobody
		return nil, "", 0
	}
	for i, who := range place.who { // with two, both must have room, and the wait is the longer one's
		if _, ok := opened[i][mmsi]; ok || t.reading[who][mmsi] > 0 {
			continue
		}
		used, first := len(opened[i]), now.Unix()
		for _, at := range opened[i] {
			first = min(first, at)
		}
		for m := range t.reading[who] {
			if _, ok := opened[i][m]; !ok {
				used++
			}
		}
		if used < limit {
			continue
		}
		msg = trackVesselsText(trial != nil)
		if len(opened[i]) < limit {
			wait = max(wait, time.Minute) // a read under way may yet give its place back
		} else {
			wait = max(wait, time.Unix(first, 0).Add(trackVesselsKeep).Sub(now))
		}
	}
	if msg != "" {
		return nil, msg, wait
	}
	if t.reading == nil {
		t.reading = map[string]map[uint32]int{}
	}
	for _, who := range place.who {
		if t.reading[who] == nil {
			t.reading[who] = map[uint32]int{}
		}
		t.reading[who][mmsi]++
	}
	return place, "", 0
}

// settle ends the read, and opens the vessel when the answer held a position from before the last trackWindow. The
// row is written before the place is given up, so a request in between finds one or the other.
func (pl *trackPlace) settle(points []trackPoint, err error) {
	if pl == nil {
		return
	}
	opens := err == nil && len(points) > 0 && pastTrackWindow(points[0].ts, pl.now)
	if opens {
		if err := pl.p.store.openTrackVessel(pl.who, pl.mmsi, pl.now); err != nil {
			log.Printf("track vessels: %v", err)
		}
	}
	t := &pl.p.trackVessels
	t.mu.Lock()
	defer t.mu.Unlock()
	if opens {
		t.written++
	}
	for _, who := range pl.who {
		if t.reading[who][pl.mmsi]--; t.reading[who][pl.mmsi] <= 0 {
			delete(t.reading[who], pl.mmsi)
		}
		if len(t.reading[who]) == 0 {
			delete(t.reading, who)
		}
	}
}

// pastTrackWindow is whether t is older history, with trackStep's minute of slack for a client asking for exactly 48 hours.
func pastTrackWindow(t, now time.Time) bool { return t.Before(now.Add(-trackWindow - time.Minute)) }

// trackVesselsText is the refusal. It starts with "history limit:", which tells it from a rate limit's for a client.
func trackVesselsText(trial bool) string {
	if trial {
		return fmt.Sprintf("history limit: %d different vessels in 30 days for tracks that start more than 48 hours ago, while your account's plan is on trial. "+
			"The vessels already opened, and every vessel's last 48 hours, stay open. The limit ends when the plan is paid. Limits and plans: %s", trackVesselsTrial, limitsURL)
	}
	return fmt.Sprintf("history limit: %d different vessels in 30 days for tracks that start more than 48 hours ago. "+
		"The vessels already opened, and every vessel's last 48 hours, stay open. The count is per account; without one it is per address and per token, "+
		"and signing in at %s gives you a count no one at your address shares. Limits and plans: %s", trackVesselsFree, accountURL, limitsURL)
}

// refuseTrackVessel answers a request takeTrackVessel refused.
func (p *Pipeline) refuseTrackVessel(w http.ResponseWriter, cl *Claims, msg string, wait time.Duration) {
	p.refuse("track_vessels", tierOf(cl))
	w.Header().Set("Retry-After", strconv.Itoa(retrySecs(wait)))
	http.Error(w, msg, http.StatusTooManyRequests)
}

// trackVesselsOf are the vessels who has open, and when each was opened.
func (s *store) trackVesselsOf(who string, now time.Time) (map[uint32]int64, error) {
	rows, err := s.db.Query(`SELECT mmsi, at FROM track_vessels WHERE who = ? AND at > ?`, []byte(who), now.Add(-trackVesselsKeep).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	open := map[uint32]int64{}
	for rows.Next() {
		var mmsi uint32
		var at int64
		if err := rows.Scan(&mmsi, &at); err != nil {
			return nil, err
		}
		open[mmsi] = at
	}
	return open, rows.Err()
}

// openTrackVessel opens mmsi for all of who or, on an error, for none. One already open keeps its time, so that coming
// back to a vessel does not hold its place for longer.
func (s *store) openTrackVessel(who []string, mmsi uint32, now time.Time) error {
	if len(who) == 0 {
		return nil
	}
	var args []any
	for _, w := range who {
		args = append(args, []byte(w), mmsi, now.Unix())
	}
	values := strings.Join(slices.Repeat([]string{"(?, ?, ?)"}, len(who)), ", ")
	_, err := s.db.Exec(`INSERT INTO track_vessels (who, mmsi, at) VALUES `+values+`
		ON CONFLICT (who, mmsi) DO UPDATE SET at = excluded.at WHERE at <= ?`, append(args, now.Add(-trackVesselsKeep).Unix())...)
	return err
}

// sweepTrackVessels deletes the rows older than trackVesselsKeep, and the oldest past max.
func (s *store) sweepTrackVessels(now time.Time, max int) error {
	if _, err := s.db.Exec(`DELETE FROM track_vessels WHERE at <= ?`, now.Add(-trackVesselsKeep).Unix()); err != nil {
		return err
	}
	res, err := s.db.Exec(`DELETE FROM track_vessels WHERE (who, mmsi) IN (SELECT who, mmsi FROM track_vessels ORDER BY at DESC LIMIT -1 OFFSET ?)`, max)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("track vessels: over %d rows; dropped the %d oldest before their 30 days", max, n)
	}
	return nil
}

func runTrackVessels(s *store) {
	for ; ; time.Sleep(time.Hour) {
		if err := s.sweepTrackVessels(time.Now(), trackVesselsMax); err != nil {
			log.Printf("track vessels: %v", err)
		}
	}
}
