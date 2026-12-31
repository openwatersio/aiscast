package main

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// How many different vessels a free caller may read older history for: trackVesselsFree in any trackVesselsKeep, with
// the last trackWindow outside it. A plan on trial has trackVesselsTrial, and a paid one no limit. A person looks up a few vessels and comes back to them, which costs nothing more;
// copying the archive means a new vessel every time.
//
// The counts are rows of the vessel record, so a restart keeps them. A row holds a keyed hash of the caller, the vessel
// and the time it was first counted, for trackVesselsKeep and no longer. A row is written only for an answer that held
// an older position, so a refused, failed or empty request costs the caller nothing and the disk nothing, and the rate
// limits bound how fast rows arrive. trackVesselsMax bounds the table.

const (
	trackVesselsFree  = 100
	trackVesselsTrial = 500
	trackVesselsKeep  = 30 * 24 * time.Hour
	trackVesselsMax   = 2_000_000 // rows, about 150 MB; past it new vessels are answered uncounted
)

const trackVesselsSchema = `
CREATE TABLE IF NOT EXISTS track_vessels (
	who  BLOB    NOT NULL, -- keyed hash of the account, token or address the vessel counts for
	mmsi INTEGER NOT NULL,
	at   INTEGER NOT NULL, -- unix seconds the vessel was first counted
	PRIMARY KEY (who, mmsi)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS track_vessels_at ON track_vessels (at);`

// trackVessels admits older-history requests against the counts.
type trackVessels struct {
	mu      sync.Mutex
	reading map[string]map[uint32]int // by who: vessels being read, which take a place until the read ends
	rows    atomic.Int64              // rows in the table, as of the last sweep and the writes since
	logged  time.Time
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

// trackVesselsLimit is how many vessels cl may read older history for, 0 for no limit. A contributor who tries a plan
// keeps what contributing earned, so a trial counts only when nothing else the token draws on is past the free tiers.
func trackVesselsLimit(cl *Claims) int {
	switch {
	case lowTier(cl):
		return trackVesselsFree
	case !cl.Trial:
		return 0
	}
	for _, o := range cl.choices() {
		if !lowTier(o) && !o.Trial {
			return 0
		}
	}
	return trackVesselsTrial
}

// trackCallers are who cl's older history counts for: its account, so another token of the account adds nothing, or
// without one its address, and its token as well when it has one. A token the feed cannot place counts alone, so
// that a neighbor's use of the address does not refuse a signed-in caller during an outage of the accounts service.
func (p *Pipeline) trackCallers(cl *Claims, addr string, now time.Time) []string {
	if cl.Trial { // apart from the account's free count, which a trial neither uses up nor starts with
		return []string{trackWho("trial", cmp.Or(cl.Owner, cl.Sub))}
	}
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

// takeTrackVessel admits cl, at addr, to mmsi's track from from, or says why not and how long until a place frees.
// The caller settles the place it gets.
func (p *Pipeline) takeTrackVessel(cl *Claims, addr string, mmsi uint32, from, now time.Time) (place *trackPlace, msg string, wait time.Duration) {
	limit := trackVesselsLimit(cl)
	if limit == 0 || !pastTrackWindow(from, now) || p.store == nil {
		return nil, "", 0
	}
	place = &trackPlace{p: p, who: p.trackCallers(cl, addr, now), mmsi: mmsi, now: now}
	t := &p.trackVessels
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, who := range place.who {
		used, first, counted, err := p.store.trackVesselsOf(who, mmsi, now)
		if err != nil {
			log.Printf("track vessels: %v", err) // a limit that cannot be read refuses nobody
			return nil, "", 0
		}
		reading := t.reading[who]
		if counted || reading[mmsi] > 0 {
			continue
		}
		if used+len(reading) >= limit {
			wait := time.Minute // places held by reads under way, which may yet come back
			if used >= limit {
				wait = first.Add(trackVesselsKeep).Sub(now)
			}
			return nil, trackVesselsText(cl), wait
		}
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

// settle ends the read, and counts the vessel when the answer held a position from before the last trackWindow. The
// row is written before the place is given up, so a request in between finds one or the other, and outside the lock,
// since the write can wait for the record's other writers.
func (pl *trackPlace) settle(points []trackPoint, err error) {
	if pl == nil {
		return
	}
	t := &pl.p.trackVessels
	full := t.rows.Load() >= trackVesselsMax
	counts := err == nil && len(points) > 0 && pastTrackWindow(points[0].ts, pl.now)
	if counts && !full {
		n, err := pl.p.store.countTrackVessel(pl.who, pl.mmsi, pl.now)
		if err != nil {
			log.Printf("track vessels: %v", err)
		}
		t.rows.Add(n)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if counts && full && time.Since(t.logged) > time.Hour {
		t.logged = time.Now()
		log.Printf("track vessels: table full at %d rows; new vessels are not counted", trackVesselsMax)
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
func trackVesselsText(cl *Claims) string {
	if cl.Trial {
		return fmt.Sprintf("history limit: %d different vessels while a plan is on trial for tracks that start more than 48 hours ago, counted per account. "+
			"The vessels already counted, and every vessel's last 48 hours, stay open. The limit ends when the plan is paid. Limits and plans: %s", trackVesselsTrial, limitsURL)
	}
	return fmt.Sprintf("history limit: %d different vessels in 30 days for tracks that start more than 48 hours ago. "+
		"The vessels already counted, and every vessel's last 48 hours, stay open. The count is per account; without one it is per address and per token, "+
		"and signing in at %s gives you a count no one at your address shares. Limits and plans: %s", trackVesselsFree, accountURL, limitsURL)
}

// refuseTrackVessel answers a request takeTrackVessel refused.
func (p *Pipeline) refuseTrackVessel(w http.ResponseWriter, cl *Claims, msg string, wait time.Duration) {
	p.refuse("track_vessels", tierOf(cl))
	w.Header().Set("Retry-After", strconv.Itoa(retrySecs(wait)))
	http.Error(w, msg, http.StatusTooManyRequests)
}

// trackVesselsOf is how many vessels count for who, when the first was counted, and whether mmsi is among them.
func (s *store) trackVesselsOf(who string, mmsi uint32, now time.Time) (used int, first time.Time, counted bool, err error) {
	var at int64
	err = s.db.QueryRow(`SELECT count(*), coalesce(min(at), 0), coalesce(max(mmsi = ?), 0) FROM track_vessels WHERE who = ? AND at > ?`,
		mmsi, []byte(who), now.Add(-trackVesselsKeep).Unix()).Scan(&used, &at, &counted)
	return used, time.Unix(at, 0), counted, err
}

// countTrackVessel counts mmsi for each of who, and leaves the time of one already counted, so that coming back to a
// vessel does not hold its place for longer. It answers how many rows it added.
func (s *store) countTrackVessel(who []string, mmsi uint32, now time.Time) (added int64, err error) {
	for _, w := range who {
		var counted bool
		if _, _, counted, err = s.trackVesselsOf(w, mmsi, now); err != nil {
			return added, err
		}
		if counted {
			continue
		}
		if _, err = s.db.Exec(`INSERT OR REPLACE INTO track_vessels (who, mmsi, at) VALUES (?, ?, ?)`, []byte(w), mmsi, now.Unix()); err != nil {
			return added, err
		}
		added++
	}
	return added, nil
}

// sweepTrackVessels deletes the rows older than trackVesselsKeep and counts the rest.
func (p *Pipeline) sweepTrackVessels(now time.Time) error {
	if _, err := p.store.db.Exec(`DELETE FROM track_vessels WHERE at <= ?`, now.Add(-trackVesselsKeep).Unix()); err != nil {
		return err
	}
	var n int64
	if err := p.store.db.QueryRow(`SELECT count(*) FROM track_vessels`).Scan(&n); err != nil {
		return err
	}
	p.trackVessels.rows.Store(n)
	return nil
}

func (p *Pipeline) runTrackVessels() {
	for ; ; time.Sleep(time.Hour) {
		if err := p.sweepTrackVessels(time.Now()); err != nil {
			log.Printf("track vessels: %v", err)
		}
	}
}
