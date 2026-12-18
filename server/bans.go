package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---- escalating bans: strikes and penalties on top of the per-minute limits ----
//
// A fixed one-minute window forgets everything when it resets, so a client that ignores its 429s loses
// nothing by sending anyway. A strike is what it loses. A subject earns one in a minute where it keeps
// sending well past a limit (see strikeAfter). Each strike sets a penalty from banLadder, and during a
// penalty every request from the subject gets a 429 before its limit is counted or any work is done. Held
// requests are cheap and never strike: behind a shared address they are many clients' requests, not one
// client's. A caller that keeps going escalates when its penalty ends and it is refused again. A subject
// earns at most one strike a minute, and one strike is forgiven for every full day without one.
//
// Who earns the strike, and who a penalty holds, depends on the caller (see banWho):
//
//   - no token, or one that did not verify: the address (an IPv4 address, or an IPv6 /64)
//   - a personal token, including one its network lifts to the feeder tier: the token, and the address too,
//     since anyone can mint another token. An address penalty holds such a token only if the token has
//     strikes of its own or was issued after the penalty began, so neighbors behind a shared address who
//     already held tokens keep working. A key that held a token before the penalty may renew during it,
//     and its new token passes the same way (see mintHold).
//   - feeder, partner and paid tokens, and personal tokens whose own stations earn the feeder tier: the
//     token only, and only for a limit that counts by the token, since a per-address limit's refusals may
//     be its neighbors'. Their identity is earned or paid for, and revoking the token is the stronger tool.
//   - admin, peer and node tokens, tokens that carry their own request limit (rpm), and the loopback health
//     probe: never struck or held. An rpm is a budget the operator set for a service, such as the web
//     client's server; it still applies, and revocation answers misuse.
//
// When widenAt /64s inside one IPv6 /48 are under penalty at once, the /48 earns a strike of its own and its
// penalty holds every address inside it, as an address penalty would.
//
// State is in memory and bounded by banMaxSubjects. It is saved to a file on shutdown and once a minute when
// it changed, and restored at start (see bans_state.go), so a restart forgets only the current minute's
// refusal counts, and a crash also the strikes, lifts and renewals since the last save.

// banLadder is the penalty for the first, second, ... strike; strikes past the last stay at the last.
var banLadder = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 6 * time.Hour, 24 * time.Hour}

const (
	strikeDecay    = 24 * time.Hour // one strike is forgiven for each full day without a new one
	strikeFloor    = 10             // refusals in a minute that are always short of "well past", for limits below this
	widenAt        = 8              // /64s under penalty at once that widen an address penalty to their /48
	banMaxSubjects = 100000         // subjects with strikes, and refusal windows, held in memory
)

// strikeAfter is how many refusals from one limit inside a minute mark a caller as sending well past it:
// as many as the limit allows, and at least strikeFloor. A client that stops at its first 429 sends at
// most the requests it already had in flight, so it gets there only if it had twice its limit in flight at
// once; one that reaches it otherwise has sent twice its limit in a minute and ignored refusals on the way.
func strikeAfter(limit int) int { return max(limit, strikeFloor) }

// banMode is BANS: "on" holds, "log" (the default) records strikes and counts what it would hold while
// holding nothing, and "off" does neither.
type banMode int

const (
	bansLog banMode = iota
	bansOn
	bansOff
)

func banModeFromEnv() banMode {
	switch v := os.Getenv("BANS"); v {
	case "on":
		return bansOn
	case "off":
		return bansOff
	case "", "log":
	default:
		log.Printf("BANS=%q: want on, log or off; penalties are logged only", v)
	}
	return bansLog
}

func (m banMode) String() string { return [...]string{"log", "on", "off"}[m] }

// banClass says which subjects a caller's strikes go to and which penalties hold it.
type banClass int

const (
	banExempt   banClass = iota // never struck or held; the zero value, so a forgotten caller fails open
	banAddress                  // the address only
	banPersonal                 // the token and the address
	banToken                    // the token only
)

// banWho is a request's caller as the ban table sees it. Building one never resolves the earned tier: a
// token's tier came with its claims, and a tokenless request is the address whatever its network feeds.
type banWho struct {
	class banClass
	addr  string // addrKey of the client address
	sub   string // the token's sub, for banPersonal and banToken
	iat   int64  // the token's issue time, for banPersonal
}

// whoOf is the caller of a request whose token, if any, socketClaims has checked: cl is nil without one,
// and err is set for one that did not verify, which is charged to its address like no token at all.
func whoOf(r *http.Request, cl *Claims, err error) banWho {
	if err != nil {
		cl = nil
	}
	return whoAt(clientIP(r), cl)
}

// whoAt is whoOf for a caller known by its address and claims, as MQTT CONNECT and /v0/stream know it.
func whoAt(ip string, cl *Claims) banWho {
	if a := net.ParseIP(ip); a != nil && a.IsLoopback() {
		// clientIP is loopback only for the socket peer itself: Caddy's requests carry X-Forwarded-For,
		// and a client cannot add a loopback hop after Caddy's own. What is left is the health probe.
		return banWho{}
	}
	addr := addrKey(ip)
	if cl == nil {
		return banWho{class: banAddress, addr: addr}
	}
	switch {
	case cl.Role == "admin" || cl.Role == "peer" || cl.RPM != nil: // peer includes the nodes effective promotes
		return banWho{}
	case cl.Role == "anonymous":
		return banWho{class: banAddress, addr: addr}
	case cl.Role == "personal" && !cl.FeederOwn && cl.options == nil: // a tier its network earned is not the token's own; one its account gives it is
		return banWho{class: banPersonal, addr: addr, sub: cl.Sub, iat: cl.Iat}
	}
	return banWho{class: banToken, addr: addr, sub: cl.Sub}
}

// addrWho is the caller for a request that is about its address alone, such as minting a token.
func addrWho(r *http.Request) banWho { return whoAt(clientIP(r), nil) }

type banEntry struct {
	strikes      int
	last         time.Time       // the latest strike
	since, until time.Time       // the current or latest penalty
	renewed      map[string]bool // personal subs that held a token before this penalty and renewed during it
}

// maxRenewed caps an address penalty's renewed set: a campus NAT holds a few dozen token holders, and past
// the cap a renewed token is held until the penalty ends, as a new one is.
const maxRenewed = 256

func (e *banEntry) penalized(now time.Time) bool { return now.Before(e.until) }

// decayed is the strike count after forgiving one per full strikeDecay since the last strike.
func (e *banEntry) decayed(now time.Time) int {
	return max(0, e.strikes-int(now.Sub(e.last)/strikeDecay))
}

type refusalWindow struct {
	start time.Time
	n     int
}

// banTable is every subject's strikes and penalties. Keys are "a:" and an addrKey, "w:" and a /48, or
// "t:" and a token sub.
type banTable struct {
	mu       sync.Mutex
	mode     banMode
	m        map[string]*banEntry
	windows  map[string]*refusalWindow  // subject key + "|" + limiter id → refusals in the current minute
	wide     map[string]map[string]bool // "w:" key → "a:" keys inside it that have been penalized
	n        atomic.Int64               // len(m), read without the lock so a table with no subjects costs nothing
	pruned   time.Time
	full     bool
	strikes  map[[2]string]int64 // subject kind, reason
	held     map[[2]string]int64 // subject kind, mode
	nowFunc  func() time.Time    // tests move the clock
	logEvery time.Time
	changes  int64      // counts strikes, lifts and renewals, so save writes only what changed
	saved    int64      // changes at the last save
	saving   sync.Mutex // one save at a time
}

func (b *banTable) now() time.Time {
	if b.nowFunc != nil {
		return b.nowFunc()
	}
	return time.Now()
}

func (b *banTable) init() {
	if b.m == nil {
		b.m = map[string]*banEntry{}
		b.windows = map[string]*refusalWindow{}
		b.wide = map[string]map[string]bool{}
		b.strikes = map[[2]string]int64{}
		b.held = map[[2]string]int64{}
	}
}

// subjectKind is the metrics label for a key.
func subjectKind(k string) string {
	switch k[:2] {
	case "a:":
		return "address"
	case "w:":
		return "network"
	}
	return "token"
}

// wideKey is the "w:" key of the /48 holding an IPv6 /64 address key, "" for an IPv4 one.
func wideKey(addr string) string {
	pfx, ok := strings.CutSuffix(addr, "/64")
	if !ok {
		return ""
	}
	a := net.ParseIP(pfx)
	if a == nil {
		return ""
	}
	return "w:" + a.Mask(net.CIDRMask(48, 128)).String() + "/48"
}

// hold is how long the caller is held, 0 when it is not, and the key of the penalty that holds it, and
// counts the request in aiscast_ban_held_total. In log mode it counts what it would hold and returns 0.
func (b *banTable) hold(who banWho) (time.Duration, string) {
	return b.check(who, true)
}

// check is hold, counting the request only when count is set.
func (b *banTable) check(who banWho, count bool) (time.Duration, string) {
	if who.class == banExempt || b.mode == bansOff || b.n.Load() == 0 {
		return 0, ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	now := b.now()
	key, until := b.holdingLocked(who, now)
	if key == "" {
		return 0, ""
	}
	if count {
		b.held[[2]string{subjectKind(key), b.mode.String()}]++
	}
	if b.mode != bansOn {
		return 0, ""
	}
	return until.Sub(now), key
}

// holdingLocked finds the penalty that holds who, if any.
func (b *banTable) holdingLocked(who banWho, now time.Time) (string, time.Time) {
	under := func(k string) *banEntry {
		if e := b.m[k]; e != nil && e.penalized(now) {
			return e
		}
		return nil
	}
	if who.class == banPersonal || who.class == banToken {
		if e := under("t:" + who.sub); e != nil {
			return "t:" + who.sub, e.until
		}
		if who.class == banToken {
			return "", time.Time{}
		}
	}
	for _, k := range []string{"a:" + who.addr, wideKey(who.addr)} {
		if k == "" {
			continue
		}
		e := under(k)
		if e == nil {
			continue
		}
		if who.class == banPersonal {
			t := b.m["t:"+who.sub]
			if (t == nil || t.decayed(now) == 0) && (who.iat < e.since.Unix() || e.renewed[who.sub]) {
				continue // held a token before the penalty and has no strikes of its own
			}
		}
		return k, e.until
	}
	return "", time.Time{}
}

// mintHold is how long ip must wait before it may mint a token for the key sub, and the key of the penalty
// that holds it. first is when the server first gave the key a token (unix seconds, 0 for a new key; see
// stationNames.firstSigned). A penalty on the key's own token holds it anywhere. A penalty on the address or
// its /48 holds it unless the key held a token before the penalty began and has no strikes of its own, which
// is a renewal the penalty passes as it passes the old token. 0 in log mode. count counts a held request in
// aiscast_ban_held_total.
func (b *banTable) mintHold(ip, sub string, first int64, count bool) (time.Duration, string) {
	who := whoAt(ip, nil)
	if who.class == banExempt {
		return 0, ""
	}
	if first == 0 {
		first = math.MaxInt64 // a new key, held by any penalty
	}
	return b.check(banWho{class: banPersonal, addr: who.addr, sub: sub, iat: first}, count)
}

// renewed notes that sub was given a token at ip, so the address penalty holding ip, if any, passes the new
// token, whose issue time falls inside the penalty. It checks again, under the lock and against the penalty
// in force now, that the key held a token before that penalty began and has no strikes, since a penalty can
// begin while a mint is under way, and log mode lets every mint through. first is as for mintHold.
func (b *banTable) renewed(ip, sub string, first int64) {
	who := whoAt(ip, nil)
	if who.class == banExempt || b.n.Load() == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if t := b.m["t:"+sub]; first == 0 || (t != nil && (t.penalized(now) || t.decayed(now) > 0)) {
		return
	}
	for _, k := range []string{"a:" + who.addr, wideKey(who.addr)} {
		if e := b.m[k]; k != "" && e != nil && e.penalized(now) && first < e.since.Unix() && len(e.renewed) < maxRenewed {
			if e.renewed == nil {
				e.renewed = map[string]bool{}
			}
			if !e.renewed[sub] {
				e.renewed[sub] = true
				b.changes++
			}
		}
	}
}

// refused records that l refused the caller, and strikes each of the caller's subjects that has now been
// refused strikeAfter(max) times inside a minute. Refusals are counted per limiter, since the anonymous and
// personal budgets share a name. A subject already under penalty gains nothing: its refusals come from a
// token its address penalty passes, and it escalates only by going past a limit again once the penalty ends.
// That token's own strikes still count, from its own refusals, so a token that existed before the penalty
// and keeps going is held too. byAddr says the limit counts by address:
// the refusal is then the address's, and a personal token's too, since the token itself was refused, but
// not a feeder, partner or paid token's, whose strikes come only from limits of its own. A limit that counts
// by token leaves the address alone, since only the token went past it.
func (b *banTable) refused(who banWho, l *limiter, max int, byAddr bool) {
	if who.class == banExempt || b.mode == bansOff {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	now := b.now()
	var keys []string
	if who.class == banPersonal || (who.class == banToken && !byAddr) {
		keys = append(keys, "t:"+who.sub)
	}
	if who.class == banAddress || (who.class == banPersonal && byAddr) {
		keys = append(keys, "a:"+who.addr)
	}
	for _, k := range keys {
		if e := b.m[k]; e != nil && e.penalized(now) {
			continue
		}
		if w := wideKey(who.addr); strings.HasPrefix(k, "a:") && w != "" && b.m[w] != nil && b.m[w].penalized(now) {
			continue // held by its /48's penalty
		}
		rk := k + "|" + strconv.FormatInt(l.id, 10)
		w := b.windows[rk]
		if w == nil || now.Sub(w.start) >= time.Minute {
			if w == nil && !b.roomLocked(len(b.windows), now) {
				continue
			}
			w = &refusalWindow{start: now}
			b.windows[rk] = w
		}
		w.n++
		if w.n >= strikeAfter(max) { // strikeLocked gives one strike a minute at most
			b.strikeLocked(k, l.name, now)
		}
	}
}

// strike gives each of the caller's subjects a strike for reason. It is the entry point for a budget that
// spots a scraper by what it asks for rather than how often, such as distinct tiles or distinct boxes. It
// applies none of refused's rules, so such a caller must apply them itself: strike a token-class caller only
// for a budget that counts by its token, and strike no one a penalty already holds (check hold first).
func (b *banTable) strike(who banWho, reason string) {
	if who.class == banExempt || b.mode == bansOff {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	now := b.now()
	if who.class == banPersonal || who.class == banToken {
		b.strikeLocked("t:"+who.sub, reason, now)
	}
	if who.class == banAddress || who.class == banPersonal {
		b.strikeLocked("a:"+who.addr, reason, now)
	}
}

// strikeLocked adds a strike to key and sets its penalty, unless key had one in the last minute.
func (b *banTable) strikeLocked(key, reason string, now time.Time) {
	e := b.m[key]
	if e == nil {
		if !b.roomLocked(len(b.m), now) {
			return
		}
		e = &banEntry{}
		b.m[key] = e
		b.n.Store(int64(len(b.m)))
	} else if now.Sub(e.last) < time.Minute {
		return
	}
	e.strikes = e.decayed(now) + 1
	e.last = now
	b.changes++
	if !e.penalized(now) {
		e.since, e.renewed = now, nil
	}
	e.until = now.Add(banLadder[min(e.strikes, len(banLadder))-1])
	b.strikes[[2]string{subjectKind(key), reason}]++
	if w := wideKey(strings.TrimPrefix(key, "a:")); w != "" && strings.HasPrefix(key, "a:") {
		b.widenLocked(w, key, reason, now)
	}
}

// widenLocked strikes the /48 w when widenAt of its /64s are under penalty at once.
func (b *banTable) widenLocked(w, key, reason string, now time.Time) {
	in := b.wide[w]
	if in == nil {
		in = map[string]bool{}
		b.wide[w] = in
	}
	in[key] = true
	n := 0
	for k := range in {
		if e := b.m[k]; e != nil && e.penalized(now) {
			n++
		} else {
			delete(in, k)
		}
	}
	if n >= widenAt {
		b.strikeLocked(w, reason, now)
	}
}

// roomLocked says whether a map of size n may take another entry, first dropping what has run its course
// when it is full. A full table fails open, striking no new subject, and says so in the log; pruning runs at
// most once a minute, so a flood of new subjects cannot make every request walk the table.
func (b *banTable) roomLocked(n int, now time.Time) bool {
	if n < banMaxSubjects {
		return true
	}
	if now.Sub(b.pruned) >= time.Minute {
		b.pruned = now
		for k, e := range b.m {
			if !e.penalized(now) && e.decayed(now) == 0 {
				delete(b.m, k)
			}
		}
		for k, w := range b.windows {
			if now.Sub(w.start) >= time.Minute {
				delete(b.windows, k)
			}
		}
		for w, in := range b.wide {
			for k := range in {
				if b.m[k] == nil {
					delete(in, k)
				}
			}
			if len(in) == 0 {
				delete(b.wide, w)
			}
		}
		b.n.Store(int64(len(b.m)))
	}
	if len(b.m) < banMaxSubjects && len(b.windows) < banMaxSubjects {
		return true
	}
	if now.Sub(b.logEvery) >= time.Hour {
		b.logEvery = now
		log.Printf("bans: table full at %d subjects; new subjects are not struck", banMaxSubjects)
	}
	return false
}

// banKey is the table key for a subject of kind, as list reports them: an address (an IPv4 address, or an
// IPv6 address or /64), a network (an IPv6 /48), or a token sub. "" when subject is not of that kind.
func banKey(kind, subject string) string {
	switch kind {
	case "token":
		if subject != "" {
			return "t:" + subject
		}
	case "address":
		if net.ParseIP(subject) != nil {
			return "a:" + addrKey(subject)
		}
		if _, n, err := net.ParseCIDR(subject); err == nil && n.IP.To4() == nil {
			if ones, _ := n.Mask.Size(); ones == 64 {
				return "a:" + n.String()
			}
		}
	case "network":
		if _, n, err := net.ParseCIDR(subject); err == nil && n.IP.To4() == nil {
			if ones, _ := n.Mask.Size(); ones == 48 {
				return "w:" + n.String()
			}
		}
	}
	return ""
}

// lift removes the strikes and penalty at key, answering whether it had any. Lifting an address leaves a
// penalty on its /48 in place.
func (b *banTable) lift(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	_, ok := b.m[key]
	delete(b.m, key)
	if ok {
		b.changes++
	}
	for rk := range b.windows {
		if strings.HasPrefix(rk, key+"|") {
			delete(b.windows, rk)
		}
	}
	b.n.Store(int64(len(b.m)))
	return ok
}

// banRow is one subject in GET /v1/admin/bans.
type banRow struct {
	Subject string    `json:"subject"`
	Kind    string    `json:"kind"`
	Strikes int       `json:"strikes"`
	Until   time.Time `json:"until"`
	Held    bool      `json:"held"`
}

// list is every subject with strikes left, penalized ones first, then by latest penalty end.
func (b *banTable) list() []banRow {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	rows := []banRow{}
	for k, e := range b.m {
		if s := e.decayed(now); s > 0 || e.penalized(now) {
			rows = append(rows, banRow{Subject: k[2:], Kind: subjectKind(k), Strikes: s, Until: e.until.UTC(), Held: e.penalized(now)})
		}
	}
	slices.SortFunc(rows, func(a, c banRow) int {
		if a.Held != c.Held {
			if a.Held {
				return -1
			}
			return 1
		}
		return c.Until.Compare(a.Until)
	})
	return rows
}

// penalized counts subjects under penalty by kind, for /metrics.
func (b *banTable) penalized() map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	out := map[string]int{"address": 0, "network": 0, "token": 0}
	for k, e := range b.m {
		if e.penalized(now) {
			out[subjectKind(k)]++
		}
	}
	return out
}

func (b *banTable) counters() (strikes, held map[[2]string]int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	strikes, held = map[[2]string]int64{}, map[[2]string]int64{}
	for k, v := range b.strikes {
		strikes[k] = v
	}
	for k, v := range b.held {
		held[k] = v
	}
	return strikes, held
}

// held answers a held caller with a 429 that names the penalty, returning true when it did. It runs before
// a request's limit and before any of its work.
func (p *Pipeline) held(w http.ResponseWriter, who banWho) bool {
	wait, key := p.bans.hold(who)
	if wait <= 0 {
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(retrySecs(wait)))
	http.Error(w, p.bans.heldText(key, wait), http.StatusTooManyRequests)
	return true
}

// heldText is what a held caller reads, over HTTP, in a stream's error frame, or from a refused mint.
func (b *banTable) heldText(key string, wait time.Duration) string {
	b.mu.Lock()
	var d time.Duration
	strikes := 0
	if e := b.m[key]; e != nil {
		strikes = e.strikes
		d = banLadder[min(max(strikes, 1), len(banLadder))-1]
	}
	b.mu.Unlock()
	whose := map[string]string{"address": "this address", "network": "this address's network", "token": "this token"}[subjectKind(key)]
	return fmt.Sprintf("held: %s is under a %s penalty (strike %d) for continuing to send past a rate limit after being refused. Retry in %d s. Every request is refused until then; a client that keeps sending past its limits after that gets a longer penalty, and one that waits for Retry-After does not. Limits: %s",
		whose, penaltyText(d), strikes, retrySecs(wait), limitsURL)
}

// penaltyText names a ladder step the way docs/limits.md does.
func penaltyText(d time.Duration) string {
	if d >= time.Hour {
		return fmt.Sprintf("%d-hour", int(d/time.Hour))
	}
	return fmt.Sprintf("%d-minute", int(d/time.Minute))
}

// serveBans is /v1/admin/bans for an admin token: GET lists the subjects with strikes, DELETE
// ?kind=&subject= lifts one, so a mistaken penalty ends without a restart.
func (p *Pipeline) serveBans(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if _, err := p.authorize(r, "admin"); err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"mode": p.bans.mode.String(), "subjects": p.bans.list()})
	case http.MethodDelete:
		q := r.URL.Query()
		key := banKey(q.Get("kind"), q.Get("subject"))
		if key == "" {
			http.Error(w, "kind (address, network or token) and a subject of that kind are required", http.StatusBadRequest)
			return
		}
		if !p.bans.lift(key) {
			http.Error(w, "no strikes for that subject", http.StatusNotFound)
			return
		}
		log.Printf("bans: lifted %s", key)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "GET, DELETE")
		http.Error(w, "GET or DELETE", http.StatusMethodNotAllowed)
	}
}
