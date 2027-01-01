package main

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Tiers, as documented in docs/limits.md. Tokens exist to bound load and recognise contribution, not to
// protect data: every limit here is a cost axis (streams, rate, area), never a secret. ANONYMOUS_ACCESS=off is the
// exception, where a token is what admits a caller at all.

const (
	anonConns, anonRate, anonArea             = 2, 20, 100.0 // per address, subscribe only
	personalConns, personalRate, personalArea = 2, 50, 400.0 // self-minted, no expiry unless the mint asks for a ttl
	feederConns, feederRate                   = 5, 200       // earned: a personal token whose station is feeding, or a connection from a feeding UDP network; area unlimited
	feederMinEvents24h                        = 1000         // events credited to the token's stations, or the network's UDP stations, in the last 24 h
	anonMMSIs, personalMMSIs, feederMMSIs     = 10, 50, 200  // vessels that may be named per request: by MMSI or IMO in a subscription, and by MMSI, IMO, or ENI in a list query
	addrMaxStreams                            = 32           // concurrent streams per address across all tokens; roomy for a shared egress (CGNAT, marina wifi)
	httpPerMinute                             = 120          // per address: the JSON endpoints share it
	anonAreaPerMinute, personalAreaPerMinute  = 20, 60       // per address, and the personal one per token as well: area and list queries on /v1/vessels, which the map's in-view list sends while panning
	anonTracksPerMinute                       = 12           // per address: a vessel page asks once per range
	historyPerMinute                          = 12           // per address, and per personal token as well: free tracks that start before trackWindow, which are how the archive is copied a vessel at a time
	connectsPerMinute, anonConnectsPerMinute  = 20, 10       // stream connects per token, and per address without one
	keysPerMinute, keysPerHour                = 10, 5        // per address: token requests a minute, and distinct keys given a token an hour
	tilesPerMinute                            = 600          // per address: a map view is ~20 tiles, refreshed every 10–30 s
	distinctTilesPer10Min                     = 600          // per address: distinct vessel tiles in the last 8 to 10 minutes; a map view is ~20, and the world at z5 is 1,024 (distinct.go, not enforced)
	distinctBoxesPer10Min                     = 100          // per address below the feeder tier: distinct area boxes on /v1/vessels and /mcp in the same window; 648 boxes of anonArea cover the world, and anonAreaPerMinute reaches this in 5 minutes (distinct.go, not enforced)
	udpLinesPerMinute                         = 30000        // ≈500 sentences/s per source address
	publishPerMinute                          = 6000         // sentences per token over /v1/stream and MQTT, and as many again on its station's UDP port
	implausibleKnots                          = 120.0        // positions implying faster than this are dropped
	implausibleJumpNM                         = 10.0         // ...but only once the jump is this far; nearer than that, source jitter dominates
	implausibleAircraftKnots                  = 600.0        // the same test for a SAR aircraft's own report (type 9): coastguard planes cruise at 200–300 kn
)

func anonymousClaims(ip string) *Claims {
	return &Claims{Sub: "anon:" + ip, Role: "anonymous", Conns: anonConns, Rate: anonRate, Area: anonArea, MMSIs: anonMMSIs}
}

func personalClaims(kid, sub string, now time.Time) Claims {
	return Claims{Kid: kid, Sub: sub, Role: "personal", Iat: now.Unix(), Conns: personalConns, Rate: personalRate, Area: personalArea, MMSIs: personalMMSIs}
}

// effective resolves the allowances of a connection from ip. Its own allowance comes first in what it returns
// (ownTier). A token in an account with a fresh entitlement feed can also use its account's plan and its
// account's feeder limits; those come back in the returned claims' options, in the order a request tries
// them: plan, feeder, own. A call site that does not choose among them uses the token's own allowance,
// which is never less than the token would have without an account. Claims effective already resolved are
// returned as they are.
func (p *Pipeline) effective(c *Claims, ip string) *Claims {
	resolved, _ := p.effectiveWithOwner(c, ip)
	return resolved
}

// Resolve the owner and allowances from one snapshot. A key can change hands during a history read.
func (p *Pipeline) effectiveWithOwner(c *Claims, ip string) (*Claims, string) {
	if c == nil || c.options != nil {
		return c, ""
	}
	own := p.ownTier(c, ip)
	shared, owner := p.sharedAllowances(own, time.Now())
	if len(shared) == 0 {
		return own, owner
	}
	if own == c {
		cp := *c
		own = &cp
	}
	opts := append(shared, own)
	for _, o := range opts {
		o.options = opts
	}
	return own, owner
}

// ownTier applies the earned feeder tier to a connection from ip: feeder limits and the raw feed when the
// token's own stations (personal only), or the UDP stations sending from ip's network (anonymous or personal),
// delivered feederMinEvents24h between them in the last 24 h. The network's stations are summed, so a receiver
// whose IPv6 address rotates keeps its count. Minted tokens are returned unchanged. A UDP station that sends
// !AIVDO has its events relabelled mmsi:<n> (see ownOf) and earns nothing here: that label is self-reported, so
// counting it would let one spoofed VDO borrow another station's count. Such a station feeds with a token instead.
func (p *Pipeline) ownTier(c *Claims, ip string) *Claims {
	// A node the operator lists in NODE_SUBS carries a whole network: the peer role, without rate, area or
	// vessel limits, and without the publish limit.
	if c.Role == "personal" && p.nodeSubs[c.Sub] {
		e := *c
		e.Role, e.Rate, e.Area, e.MMSIs = "peer", 0, 0, 0
		return &e
	}
	if c.Feeder || (c.Role != "personal" && c.Role != "anonymous") {
		return c
	}
	own := c.Role == "personal" && p.contributed24h(c) >= feederMinEvents24h
	if !own && p.stations.events24h(p.stations.netIDs(netKey(ip), udpStation(ip)), time.Now()) < feederMinEvents24h {
		return c
	}
	e := *c
	e.Feeder, e.FeederOwn = true, own
	e.Conns, e.Rate, e.Area, e.MMSIs = feederConns, feederRate, 0, feederMMSIs
	return &e
}

// sharedAllowances are the allowances own's account gives it: the plan's limits while the plan is active, then
// feeder limits while the account's stations together qualify (see entitlementCache.feeds). Both
// come with the raw feed and are counted under the account, so more keys do not multiply them. Personal tokens
// keep their role, and with it publishing, and a personal token keeps its bbox and its own request limit when it
// carries them. Only personal tokens and paid acct: tokens draw on an account: a peer already has no limits, a
// feeder token only publishes, and a hand-issued partner token keeps the limits it carries.
func (p *Pipeline) sharedAllowances(own *Claims, now time.Time) ([]*Claims, string) {
	if p.auth == nil || p.auth.entitlements == nil || !(own.Role == "personal" || p.auth.isAccountToken(own)) {
		return nil, ""
	}
	a := p.auth.entitlements.account(own.Sub, now)
	if a == nil {
		return nil, ""
	}
	base := Claims{Kid: own.Kid, Sub: own.Sub, Role: own.Role, Exp: own.Exp, Iat: own.Iat, CIDR: own.CIDR, UDP: own.UDP, UDPIDs: own.UDPIDs, BBox: own.BBox, RPM: own.RPM, Owner: a.id}
	var out []*Claims
	if a.plan != nil && now.Unix() < a.plan.AccessUntil {
		e := base
		e.Allowance, e.Conns, e.Area, e.MMSIs = "plan", a.plan.Conns, a.plan.Area, a.plan.MMSIs
		out = append(out, &e)
	}
	if p.auth.entitlements.feeds(a, now, func(ids []string) int64 { return p.stations.events24h(ids, now) }) {
		e := base
		e.Allowance, e.Feeder = "feeder", true
		e.Conns, e.Rate, e.Area, e.MMSIs = feederConns, feederRate, 0, feederMMSIs
		out = append(out, &e)
	}
	return out, a.id
}

// stillShared is whether the shared allowance cl uses still exists for its token, with the same limits.
func (p *Pipeline) stillShared(cl *Claims) bool {
	options, _ := p.sharedAllowances(cl.ownAllowance(), time.Now())
	for _, o := range options {
		if o.Allowance == cl.Allowance && o.Owner == cl.Owner && o.Conns == cl.Conns && o.Rate == cl.Rate && o.Area == cl.Area && o.MMSIs == cl.MMSIs {
			return true
		}
	}
	return false
}

// allowancesNow resolves c's allowances again from the current feed, for a long-lived stream whose claims were
// resolved when it opened. The token's own tier is resolved again too, so a token whose station has since
// earned the feeder tier gets it.
func (p *Pipeline) allowancesNow(c *Claims, ip string) *Claims {
	own := *c.ownAllowance()
	own.options = nil
	return p.effective(&own, ip)
}

// choices are c's allowances in the order a request tries them.
func (c *Claims) choices() []*Claims {
	if len(c.options) > 0 {
		return c.options
	}
	return []*Claims{c}
}

// ownAllowance is the token's own allowance among c's choices.
func (c *Claims) ownAllowance() *Claims {
	opts := c.choices()
	return opts[len(opts)-1]
}

// choose is the first of c's allowances that admits a request, by admits, which answers "" or why it refuses.
// When none does, it is c's first allowance with the first refusal. Limits from different allowances are
// never combined: a request is admitted whole by one of them.
func choose(c *Claims, admits func(*Claims) string) (*Claims, string) {
	opts := c.choices()
	first := ""
	for _, o := range opts {
		msg := admits(o)
		if msg == "" {
			return o, ""
		}
		if first == "" {
			first = msg
		}
	}
	return opts[0], first
}

// countKey is the key c's per-token limits count under: the token's subject for its own allowance, and the
// account and allowance for a shared one, so the account's keys share it. Subjects never hold a '#'.
func (c *Claims) countKey() string {
	if c.Owner != "" {
		return "owner#" + c.Owner + "/" + c.Allowance
	}
	return c.Sub
}

// demand is what a request asks of an allowance's limits, for choosing one.
type demand struct {
	boxes      []bbox
	vessels    int  // MMSIs, IMOs, and ENIs named
	imo        bool // looks vessels up by IMO
	needFilter bool // names no box or vessel, which a key with an area limit may not do
	byArea     bool // reads vessels by area, which an MMSI-only key may not do without naming vessels
	raw        bool // the raw feed
}

// refusal is why c does not admit d, or "".
func (d demand) refusal(c *Claims) string {
	for _, b := range d.boxes {
		if !c.allowsBox(b) {
			return "bbox not allowed for this key"
		}
	}
	switch {
	case d.needFilter && c.Area != 0:
		return "bbox or mmsi required for this key"
	case d.byArea && c.Area < 0:
		return "mmsi required for this key"
	case !c.allowsArea(d.boxes):
		return "bbox not allowed for this key"
	case !c.allowsMMSIs(d.vessels):
		return "too many vessels for this key"
	case (d.imo || d.raw) && !c.mayRaw():
		return errIMOTier.Error()
	}
	return ""
}

// demandOf reads a request's demand from its query string, for apiBudget to choose an allowance before the
// handler checks the request in full. Values it cannot read are left to the handler to refuse.
func demandOf(r *http.Request) demand {
	vals := r.URL.Query()
	var d demand
	for _, q := range vals["bbox"] {
		var v [4]float64
		if n, _ := fmt.Sscanf(q, "%f,%f,%f,%f", &v[0], &v[1], &v[2], &v[3]); n == 4 {
			d.boxes = append(d.boxes, bbox{min(v[0], v[2]), min(v[1], v[3]), max(v[0], v[2]), max(v[1], v[3])})
		}
	}
	// Counted as parseSub counts them: the distinct MMSIs of the first mmsi value, and the distinct IMOs and ENIs
	// of every value.
	ids := func(qs []string) []string {
		var out []string
		for _, q := range qs {
			for _, f := range strings.Split(q, ",") {
				if f = strings.TrimSpace(f); f != "" {
					out = append(out, f)
				}
			}
		}
		return out
	}
	if q := vals.Get("mmsi"); q != "" {
		d.vessels += distinctCount(ids([]string{q}))
	}
	d.vessels += distinctCount(ids(vals["imo"])) + distinctCount(ids(vals["eni"]))
	d.imo = vals.Has("imo")
	switch {
	case r.URL.Path == "/v1/vessels" && !vals.Has("q"):
		d.needFilter = len(d.boxes) == 0 && d.vessels == 0
	case strings.HasPrefix(r.URL.Path, "/v1/vessels/tiles"):
		d.byArea = !vals.Has("mmsi") && !vals.Has("imo")
	}
	return d
}

// contributed24h sums the last 24 h of events over the stations a token owns: its own station, and the UDP
// stations of the addresses in its udp claim and of any single addresses in its cidr claim.
func (p *Pipeline) contributed24h(c *Claims) int64 {
	ids := []string{stationSource(c.Sub)}
	for _, s := range append(c.UDP[:len(c.UDP):len(c.UDP)], c.CIDR...) {
		if ip := net.ParseIP(strings.TrimSuffix(strings.TrimSuffix(s, "/32"), "/128")); ip != nil {
			ids = append(ids, udpStation(ip.String()))
		}
	}
	return p.stations.events24h(ids, time.Now())
}

// netKey is the network a reader shares with the receiver it feeds from: an IPv4 address, or an IPv6 /64, so
// rotating privacy addresses still match. "" for anything unparseable.
func netKey(ip string) string {
	a := net.ParseIP(ip)
	if a == nil {
		return ""
	}
	if v4 := a.To4(); v4 != nil {
		return v4.String()
	}
	return a.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// ---- concurrent stream accounting: per token sub and per address ----

type connCounter struct {
	mu sync.Mutex
	n  map[string]int
}

var (
	conns     = &connCounter{n: map[string]int{}} // per token sub
	addrConns = &connCounter{n: map[string]int{}} // per address, all tokens
)

// acquire returns false when key already has max live entries (max <= 0 = unlimited).
func (cc *connCounter) acquire(key string, max int) (func(), bool) {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	if max > 0 && cc.n[key] >= max {
		return nil, false
	}
	cc.n[key]++
	return func() {
		cc.mu.Lock()
		cc.n[key]--
		if cc.n[key] == 0 {
			delete(cc.n, key)
		}
		cc.mu.Unlock()
	}, true
}

// streamSlot is a stream's place: one of the address's streams, and one of the concurrent streams of the
// allowance it uses. A stream can move to another of its token's allowances when its subscription changes.
type streamSlot struct {
	mu      sync.Mutex
	ip      string
	cl      *Claims // the allowance in use; nil until one is taken
	rel     func()
	relAddr func()
	closed  bool
}

// openIdle takes a stream that asks nothing of an allowance yet, such as a socket before its first subscription
// or one that only publishes: the token's own allowance, or the first other one with a stream free when its own
// are all in use. A subscription then moves it to the first allowance that admits it (take).
func openIdle(c *Claims, ip string) (s *streamSlot, msg string) {
	s, msg, full := openStream(c, ip, ownOnly)
	if full && len(c.choices()) > 1 && msg != "concurrent streams per address exceeded" {
		s, msg, _ = openStream(c, ip, nil)
	}
	return s, msg
}

// ownOnly admits only the token's own allowance.
func ownOnly(o *Claims) string {
	if o.Allowance != "" {
		return "not the token's own"
	}
	return ""
}

// takeIdle moves the stream to c as openIdle opens one: to the token's own allowance, or to a shared one when
// the token's own streams are full.
func (s *streamSlot) takeIdle(c *Claims) (changed bool, msg string) {
	changed, msg, full := s.take(c, ownOnly)
	if full && len(c.choices()) > 1 {
		changed, msg, _ = s.take(c, nil)
	}
	return changed, msg
}

// openStream takes one of the address's streams and the first of c's allowances that admits the stream, by
// admits (nil admits any), and has a stream free. msg says why it was refused; full is true when the refusal
// was a stream cap rather than admits.
func openStream(c *Claims, ip string, admits func(*Claims) string) (s *streamSlot, msg string, full bool) {
	relAddr, ok := addrConns.acquire(addrKey(ip), addrMaxStreams)
	if !ok {
		return nil, "concurrent streams per address exceeded", true
	}
	s = &streamSlot{ip: ip, relAddr: relAddr}
	if _, msg, full := s.take(c, admits); msg != "" {
		relAddr()
		return nil, msg, full
	}
	return s, "", false
}

// slotKey is the key c's concurrent streams count under. Anonymous claims are keyed by address, since their
// subject holds the full address and the cap is per addrKey.
func slotKey(c *Claims, ip string) string {
	if c.Role == "anonymous" {
		return "anon:" + addrKey(ip)
	}
	return c.countKey()
}

// take moves the stream to the first of c's allowances that admits it and has a stream free, keeping its place
// when that is the allowance it already uses. changed says whether the limits in effect changed. When none can
// take it, the stream keeps the place it had, and msg says why: the stream cap when an allowance that admits it
// is full, so a client knows to retry later, and otherwise the first allowance's refusal, with full true for a cap.
func (s *streamSlot) take(c *Claims, admits func(*Claims) string) (changed bool, msg string, full bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, "stream closed", false
	}
	capMsg := ""
	for _, o := range c.choices() {
		if admits != nil {
			if m := admits(o); m != "" {
				if msg == "" {
					msg = m
				}
				continue
			}
		}
		key := slotKey(o, s.ip)
		if s.cl != nil && slotKey(s.cl, s.ip) == key {
			changed = s.cl.Conns != o.Conns || s.cl.Rate != o.Rate || s.cl.Area != o.Area || s.cl.MMSIs != o.MMSIs || s.cl.Feeder != o.Feeder
			s.cl = o
			return changed, "", false
		}
		rel, ok := conns.acquire(key, o.Conns)
		if !ok {
			if capMsg == "" {
				capMsg = "concurrent connections per key exceeded"
				if o.Role == "anonymous" {
					capMsg = "concurrent streams per address exceeded"
				}
			}
			continue
		}
		if s.rel != nil {
			s.rel()
		}
		s.cl, s.rel = o, rel
		return true, "", false
	}
	if capMsg != "" {
		return false, capMsg, true
	}
	return false, msg, false
}

// claims is the allowance the stream uses.
func (s *streamSlot) claims() *Claims {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cl
}

// release gives back both places, once; a take after it refuses.
func (s *streamSlot) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	if s.rel != nil {
		s.rel()
	}
	s.relAddr()
}

// acquireStream takes a stream that never subscribes, as openIdle does, and returns only its release.
func acquireStream(c *Claims, ip string) (func(), error) {
	s, err := acquireStreamSlot(c, ip)
	if err != nil {
		return nil, err
	}
	return s.release, nil
}

// acquireStreamSlot is acquireStream returning the stream's place, whose claims say which allowance it uses.
func acquireStreamSlot(c *Claims, ip string) (*streamSlot, error) {
	s, msg := openIdle(c, ip)
	if msg != "" {
		return nil, errors.New(msg)
	}
	return s, nil
}

// distinctCount is how many different values xs holds.
func distinctCount[T comparable](xs []T) int {
	seen := make(map[T]bool, len(xs))
	for _, x := range xs {
		seen[x] = true
	}
	return len(seen)
}
