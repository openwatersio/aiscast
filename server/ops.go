package main

import (
	"context"
	_ "embed"
	"fmt"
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

//go:embed openapi.json
var openapiJSON []byte

// serveOpenAPI serves the hand-written OpenAPI document; openapi_test.go keeps it in sync with the mux.
func serveOpenAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write(openapiJSON)
}

const upstreamSilence = 2 * time.Minute

// serveHealth: 503 when the loopback probe has received nothing for upstreamSilence, i.e. the stream itself
// delivers no events to subscribers (the aisstream failure mode was a healthy-looking empty service). A single
// silent source is not an outage while the others keep the stream flowing; per-source ages are in /metrics.
func (p *Pipeline) serveHealth(w http.ResponseWriter, r *http.Request) {
	if last := p.probeLast.Load(); last != 0 && time.Since(time.Unix(last, 0)) > upstreamSilence {
		http.Error(w, fmt.Sprintf("no events delivered to subscribers for %s", time.Since(time.Unix(last, 0)).Truncate(time.Second)), http.StatusServiceUnavailable)
		return
	}
	fmt.Fprintln(w, "ok")
}

// serveRobots keeps search engines off the API entirely: crawlers were finding /v1/vessels and
// /v1/receive in the code samples on openwaters.io/ais/ and reporting the 4xx answers as site errors.
func serveRobots(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, "User-agent: *\nDisallow: /\n")
}

// ---- rate limiting: fixed one-minute window per key. ponytail: token bucket if burst shape ever matters. ----

type limiter struct {
	mu   sync.Mutex
	id   int64  // tells apart limits that share a name, for counting refusals toward a strike
	name string // the limit label on aiscast_limit_refusals_total
	max  int
	seen map[string]*window
}

type window struct {
	start time.Time
	n     int
}

var limiterIDs atomic.Int64

func newLimiter(name string, perMinute int) *limiter {
	return &limiter{id: limiterIDs.Add(1), name: name, max: perMinute, seen: map[string]*window{}}
}

func (l *limiter) allow(key string) bool { return l.allowMax(key, l.max) }

// allowMax is allow with a per-key max, for a token that carries its own limit.
func (l *limiter) allowMax(key string, max int) bool {
	ok, _ := l.check(key, max)
	return ok
}

// spent is whether key has used all of max in its current window, without counting a request.
func (l *limiter) spent(key string, max int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.seen[key]
	return w != nil && time.Since(w.start) <= time.Minute && w.n >= max
}

// refund takes back one request counted for key in its current window, for a request that a second limit then
// refused.
func (l *limiter) refund(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w := l.seen[key]; w != nil && time.Since(w.start) <= time.Minute && w.n > 0 {
		w.n--
	}
}

// check is allowMax that also says how long until the key's window ends, for Retry-After.
func (l *limiter) check(key string, max int) (bool, time.Duration) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.seen) > 10000 { // bound memory under a flood of distinct keys
		for k, w := range l.seen {
			if now.Sub(w.start) > time.Minute {
				delete(l.seen, k)
			}
		}
	}
	w := l.seen[key]
	if w == nil || now.Sub(w.start) > time.Minute {
		l.seen[key] = &window{start: now, n: 1}
		return true, time.Minute
	}
	w.n++
	return w.n <= max, time.Minute - now.Sub(w.start)
}

var (
	wsConnectLimit    = newLimiter("connect", envInt("WS_CONNECTS_PER_MIN", connectsPerMinute))     // per token, or per address on /v0/stream; a working client connects once; raise for load tests
	anonConnectLimit  = newLimiter("connect", envInt("WS_CONNECTS_PER_MIN", anonConnectsPerMinute)) // per address, connects without a token
	httpLimit         = newLimiter("http", httpPerMinute)                                           // per address, every HTTP GET endpoint but tiles
	anonAreaLimit     = newLimiter("area", anonAreaPerMinute)                                       // per address, /v1/vessels area and list queries without a token
	personalAreaLimit = newLimiter("area", personalAreaPerMinute)                                   // per address, the same with a personal token: tokens are free, so the address is what is scarce
	tokenAreaLimit    = newLimiter("area", personalAreaPerMinute)                                   // per token, on top of personalAreaLimit: a token used from many addresses gets one budget, not one at each
	anonTrackLimit    = newLimiter("track", anonTracksPerMinute)                                    // per address, /v1/vessels/{mmsi}/track without a token
	historyLimit      = newLimiter("history", historyPerMinute)                                     // per address, free tracks that start before trackWindow, with a personal token or without
	tokenHistoryLimit = newLimiter("history", historyPerMinute)                                     // per token, on top of historyLimit, as tokenAreaLimit is
	tileLimit         = newLimiter("tiles", tilesPerMinute)                                         // per address, /v1/vessels/tiles
	udpLimit          = newLimiter("udp", udpLinesPerMinute)                                        // per source address
	stationPortLimit  = newLimiter("station_port", publishPerMinute)                                // per station, lines on its own UDP port
	publishLimit      = newLimiter("publish", publishPerMinute)                                     // /v1/stream publish sentences per key per minute (a single receiver hears <75/s)
	receiveLimit      = newLimiter("receive", 600)                                                  // /v1/receive posts per feeder per minute (AIS-catcher posts ~4/min)
	mqttAdmitLimit    = newLimiter("connect", 200)                                                  // MQTT upgrades per address per minute before CONNECT names the token: a flood ceiling, loose enough that one egress can carry many feeders
)

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return v
	}
	return def
}

// trustCFHeaders: TRUST_CF_HEADERS=1 when Cloudflare proxies the hostname; otherwise CF-Connecting-IP is
// client-controlled and must not drive rate limiting or the network feeder tier (see effective). The origin is
// reachable directly through the UDP name, so turning this on also needs the origin to accept only Cloudflare.
var trustCFHeaders = os.Getenv("TRUST_CF_HEADERS") == "1"

// clientIP is the rate-limit key: Cloudflare's header when trusted, else the last X-Forwarded-For hop when the
// peer is loopback (only Caddy and a local browser ever are), else the socket peer. Non-loopback peers never get
// to name their own address via the header.
func clientIP(r *http.Request) string {
	if ip := r.Header.Get("CF-Connecting-IP"); trustCFHeaders && ip != "" {
		return ip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" && net.ParseIP(host).IsLoopback() {
		hops := strings.Split(xff, ",")
		if last := strings.TrimSpace(hops[len(hops)-1]); net.ParseIP(last) != nil {
			return last
		}
	}
	return host
}

// addrKey is the key every per-address limit counts by: an IPv4 address, or an IPv6 /64, since a host picks
// its own addresses inside the /64 it is given and could otherwise take a fresh budget with each one.
func addrKey(ip string) string {
	if k := netKey(ip); k != "" {
		return k
	}
	return ip
}

// limitKey is the request's addrKey.
func limitKey(r *http.Request) string { return addrKey(clientIP(r)) }

// connectLimited holds a stream request whose caller is under penalty, then applies the connect limit: per
// token when it presents one, so a neighbour behind the same egress cannot lock a token out of
// reconnecting, and the tighter anonymous one per address otherwise. A token in an account counts the connect
// against the first of its allowances with connects left, so its account's keys share the shared ones. A nil
// c is no token, or one that did not verify.
func (p *Pipeline) connectLimited(w http.ResponseWriter, c *Claims, r *http.Request) bool {
	who := whoOf(r, c, nil)
	if p.held(w, who) {
		return true
	}
	if c != nil {
		opts := c.choices()
		for _, o := range opts[:len(opts)-1] {
			if !wsConnectLimit.spent(o.countKey(), wsConnectLimit.max) {
				return p.limitedAs(w, wsConnectLimit, o.countKey(), wsConnectLimit.max, tierOf(o), who)
			}
		}
		own := opts[len(opts)-1]
		return p.limitedAs(w, wsConnectLimit, own.countKey(), wsConnectLimit.max, tierOf(own), who)
	}
	return p.limitedAs(w, anonConnectLimit, limitKey(r), anonConnectLimit.max, "anonymous", who)
}

// lowTier is the free tiers: no token, or a personal token that has not earned the feeder tier or drawn on its
// account's plan. A nil c is a request whose token did not verify, charged as anonymous.
func lowTier(c *Claims) bool {
	return c == nil || (!c.Feeder && c.Allowance != "plan" && (c.Role == "anonymous" || c.Role == "personal"))
}

// budget picks the limit a request counts against. tier resolves the caller's tier, nil for a token that did
// not verify; a budget that does not depend on the tier never calls it, since it reads the station counts.
type budget func(r *http.Request, tier func() *Claims) *limiter

// generalBudget is the limit the JSON endpoints share.
func generalBudget(*http.Request, func() *Claims) *limiter { return httpLimit }

// areaLimitFor is the budget of their own that area and list queries get below the feeder tier, nil from that
// tier up. They are the expensive answers, and polling them is how the whole picture is copied.
func areaLimitFor(c *Claims) *limiter {
	switch {
	case !lowTier(c):
		return nil
	case c == nil || c.Role == "anonymous":
		return anonAreaLimit
	}
	return personalAreaLimit
}

// secondLimitFor is the second budget a request counts against, and the key it counts under. An area or list
// query on the personal budget, and older history with a personal token, also count against the token's own,
// wherever the token is used from. Older history without a token also counts as a track request. Nil for any
// other budget, and nil while addr has spent l: the address budget then refuses the request, so a token flooding
// from one address earns the refusal for the address as well as itself, and a request the address refuses does
// not use up the token. The two windows start on their own, so a client that paces itself to keep them out of
// step is refused by the second alone.
func secondLimitFor(l *limiter, c *Claims, addr string) (second *limiter, key string) {
	if (l != personalAreaLimit && l != historyLimit) || l.spent(addr, l.max) {
		return nil, ""
	}
	switch {
	case l == personalAreaLimit:
		return tokenAreaLimit, c.countKey()
	case c == nil || c.Role == "anonymous":
		return anonTrackLimit, addr
	}
	return tokenHistoryLimit, c.countKey()
}

// trackLimitFor is the budget of their own that anonymous track requests get, nil for any token.
func trackLimitFor(c *Claims) *limiter {
	if c == nil || (c.Role == "anonymous" && !c.Feeder) { // anonymous claims have no account
		return anonTrackLimit
	}
	return nil
}

// freeHistory is whether the free tiers' limits on track history apply to c: nothing its token draws on is above
// them. It is by every allowance, not the one this request was given: a plan by MMSI only admits no box, so a
// stray bbox would otherwise put a paying customer on the token's own.
func freeHistory(c *Claims) bool {
	return c == nil || !slices.ContainsFunc(c.choices(), func(o *Claims) bool { return !lowTier(o) })
}

// historyLimitFor is trackLimitFor for a track that reaches older history (olderHistory): one budget for every
// free caller at an address, nil from the feeder tier up.
func historyLimitFor(c *Claims) *limiter {
	if freeHistory(c) {
		return historyLimit
	}
	return nil
}

// vesselsBudget counts an area or list query against areaLimitFor. A search counts as any other request.
func vesselsBudget(r *http.Request, tier func() *Claims) *limiter {
	if !r.URL.Query().Has("q") {
		if l := areaLimitFor(tier()); l != nil {
			return l
		}
	}
	return httpLimit
}

// trackBudget counts a track request against trackLimitFor, or historyLimitFor when it reaches older history. A
// range the handler will refuse counts as recent.
func trackBudget(r *http.Request, tier func() *Claims) *limiter {
	pick, vals, now := trackLimitFor, r.URL.Query(), time.Now()
	if from, _, _, msg := parseTrackRange(vals.Get("from"), vals.Get("to"), now); msg == "" && olderHistory(from, now) {
		pick = historyLimitFor
	}
	if l := pick(tier()); l != nil {
		return l
	}
	return httpLimit
}

// corsHeaders are the request headers a browser may send to the JSON endpoints: the token in Authorization,
// so a page never has to put it on the query string where it lands in logs and the address bar, and
// Content-Type for the JSON body /mcp takes.
const corsHeaders = "Authorization, Content-Type"

// preflight opens CORS on a public endpoint and answers a browser's preflight, returning true when it did so
// and the handler is done. allow names the request headers the preflight permits. No Allow-Methods: GET and
// POST are safelisted, and no endpoint takes another method.
func preflight(w http.ResponseWriter, r *http.Request, allow string) bool {
	hd := w.Header()
	hd.Set("Access-Control-Allow-Origin", "*")
	hd.Set("Access-Control-Allow-Headers", allow)
	hd.Set("Access-Control-Expose-Headers", "Retry-After") // not safelisted, so a page could not read when to come back
	hd.Set("Access-Control-Max-Age", "86400")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	return false
}

// api is apiBudget with the limit the JSON endpoints share.
func (p *Pipeline) api(allow string, h http.HandlerFunc) http.HandlerFunc {
	return p.apiBudget(allow, generalBudget, h)
}

// apiBudget wraps a public JSON handler with open CORS, the penalty check, and a request limit: the one pick
// chooses, per address, with a second one on top where secondLimitFor names it, or the token's own rpm per token
// sub when it carries one. A token that does not verify is charged to its address as anonymous and then refused,
// so no endpoint answers it as anonymous. The preflight is answered before the limit, so a client at the limit
// sees the 429 on its real request rather than an opaque CORS failure, and the 429 carries the origin header for
// the same reason.
func (p *Pipeline) apiBudget(allow string, pick budget, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if preflight(w, r, allow) {
			return
		}
		cl, err := p.socketClaims(r)
		if err == nil && cl != nil { // the first of the token's allowances that admits the request is the one it uses
			cl, _ = choose(cl, demandOf(r).refusal)
		}
		who := whoOf(r, cl, err)
		if p.held(w, who) {
			return
		}
		if rpm, ok := ownRPM(cl, err); ok {
			if rpm > 0 && p.limitedAs(w, httpLimit, cl.countKey(), rpm, tierOf(cl), who) {
				return
			}
		} else {
			tier := func() *Claims {
				if err != nil {
					return nil
				}
				return p.orAnonymous(cl, r)
			}
			name := func() string { // the earned tier, looked up only to label a refusal
				if c := tier(); c != nil {
					return tierOf(c)
				}
				return "anonymous"
			}
			l := pick(r, tier)
			// The second budget first: what a token's own refuses does not use up the address's budget, which
			// other tokens behind the same address share.
			second, key := secondLimitFor(l, cl, limitKey(r))
			if second != nil && p.limitedScope(w, second, key, second.max, name, who, second == anonTrackLimit) {
				return
			}
			if p.limitedBy(w, l, limitKey(r), l.max, name, who) {
				if second != nil { // requests arriving together spent the address after this one charged the second
					second.refund(key)
				}
				return
			}
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		h(w, withCaller(withVerified(r, cl), who))
	}
}

// callerKey carries the banWho apiBudget built into the handler, for a handler that charges a budget of
// its own, as /mcp does.
type callerKey struct{}

func withCaller(r *http.Request, who banWho) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), callerKey{}, who))
}

// callerFrom is the banWho apiBudget stored in ctx; the zero banWho, never struck, when there is none.
func callerFrom(ctx context.Context) banWho {
	who, _ := ctx.Value(callerKey{}).(banWho)
	return who
}

// ownRPM is the rpm claim of a token that verified, when it carries one. A token that did not verify has none,
// so it counts against its address and the handler then refuses it.
func ownRPM(c *Claims, err error) (int, bool) {
	if err != nil || c == nil || c.RPM == nil {
		return 0, false
	}
	return *c.RPM, true
}

// limited applies l to a caller whose tier the handler does not know yet.
func (p *Pipeline) limited(w http.ResponseWriter, l *limiter, key string, who banWho) bool {
	return p.limitedAs(w, l, key, l.max, "", who)
}

// limitedAs refuses a request past max with a 429 that says which limit it met, when to come back, and what
// to do instead, so a client that reads its errors has no reason to keep sending. A caller that keeps
// sending anyway earns a strike (see banTable.refused).
func (p *Pipeline) limitedAs(w http.ResponseWriter, l *limiter, key string, max int, tier string, who banWho) bool {
	return p.limitedBy(w, l, key, max, func() string { return tier }, who)
}

// limitedBy is limitedAs for a caller whose tier costs something to resolve: tierOf runs only on a refusal.
func (p *Pipeline) limitedBy(w http.ResponseWriter, l *limiter, key string, max int, tierOf func() string, who banWho) bool {
	return p.limitedScope(w, l, key, max, tierOf, who, key == who.addr)
}

// limitedScope is limitedBy for a limit whose key does not say whether it counts by address: byAddr says so,
// for the strike a refusal may earn. A token's subject is free text and can read like an address.
func (p *Pipeline) limitedScope(w http.ResponseWriter, l *limiter, key string, max int, tierOf func() string, who banWho, byAddr bool) bool {
	ok, wait := l.check(key, max)
	if ok {
		return false
	}
	tier := tierOf()
	p.refuse(l.name, tier)
	p.bans.refused(who, l, max, byAddr)
	w.Header().Set("Retry-After", strconv.Itoa(retrySecs(wait)))
	http.Error(w, refusalText(l, max, tier, wait), http.StatusTooManyRequests)
	return true
}

// retrySecs rounds a wait up to whole seconds, as Retry-After counts them.
func retrySecs(wait time.Duration) int { return int(wait/time.Second) + 1 }

// refusalText is what a refused caller reads, over HTTP or from an MCP tool.
func refusalText(l *limiter, max int, tier string, wait time.Duration) string {
	return fmt.Sprintf("rate limited: %s. Retry in %d s. %s", limitText(l, max, tier), retrySecs(wait), limitAdvice(l))
}

// limitText names a limit the way docs/limits.md does.
func limitText(l *limiter, max int, tier string) string {
	what := map[string]string{"http": "requests", "area": "area and list queries on /v1/vessels", "track": "track requests", "history": "older-history requests",
		"tiles": "tiles", "connect": "stream connections", "keys": "token requests", "receive": "posts"}[l.name]
	if what == "" {
		what = l.name
	}
	if tier == "anonymous" && l != historyLimit { // which a free token does not raise
		return fmt.Sprintf("%d %s a minute without a token", max, what)
	}
	if l == tokenAreaLimit || l == tokenHistoryLimit {
		return fmt.Sprintf("%d %s a minute for one token, counted across every address it is used from", max, what)
	}
	return fmt.Sprintf("%d %s a minute", max, what)
}

// limitAdvice points a refused client at the way that fits what it is doing.
func limitAdvice(l *limiter) string {
	switch l.name {
	case "area":
		return "For continuous updates subscribe to /v1/stream instead of polling. Limits and plans: " + limitsURL
	case "history":
		return "Older history is a track that starts more than 48 hours ago. One request covers up to 366 days, so ask for a long range once, not in pieces. Limits and plans: " + limitsURL
	case "connect":
		return "A client connects once and waits between reconnects. Limits: " + limitsURL
	}
	return "Limits and plans: " + limitsURL
}

// refuse counts a refusal, by the limit that made it and the caller's tier ("" when it is not known yet).
func (p *Pipeline) refuse(limit, tier string) {
	p.stats.rateLimited.Add(1)
	p.refusals.add(limit, tier)
}

// refusalCounter is aiscast_limit_refusals_total.
type refusalCounter struct {
	mu sync.Mutex
	n  map[[2]string]int64
}

func (c *refusalCounter) add(limit, tier string) {
	c.mu.Lock()
	if c.n == nil {
		c.n = map[[2]string]int64{}
	}
	c.n[[2]string{limit, tier}]++
	c.mu.Unlock()
}

func (c *refusalCounter) snapshot() map[[2]string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[[2]string]int64, len(c.n))
	for k, v := range c.n {
		out[k] = v
	}
	return out
}
