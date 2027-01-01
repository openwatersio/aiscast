package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Access tokens: Ed25519-signed claims, verified with the issuer's public key. The server never holds a key that
// can mint broad tokens; the CLI (cmd/aiscast-key) does. Format: "ak1.<b64url claims JSON>.<b64url signature>".
//
//	{"kid":"2026-08","sub":"station-42","role":"feeder","exp":1787000000,"iat":...,
//	 "bbox":[[s,w,n,e]],"cidr":["203.0.113.0/24"],"conns":2,"rate":50,"area":400,"rpm":600}
//
// Roles: personal (subscribe, small limits), feeder (publish/receive), peer (publish+subscribe), partner
// (subscribe, negotiated limits), admin (everything). bbox limits what may be subscribed; cidr limits where
// from; udp names the addresses whose UDP stations the token owns, without limiting where it is used from; conns caps concurrent WebSockets per sub; rate thins each connection to n msg/s; area caps the total
// subscribed bbox area in square degrees (negative = no bbox subscriptions at all, only MMSI lists). Unset claims
// are unlimited; personal tokens get 2/50/400. rpm is the exception: unset leaves the token's HTTP requests on the
// per-address limit, a positive value counts them per sub at that many a minute, and 0 lifts the limit.

const tokenPrefix = "ak1."

type Claims struct {
	Kid  string   `json:"kid"`
	Sub  string   `json:"sub"`
	Role string   `json:"role"`
	Exp  int64    `json:"exp"`
	Iat  int64    `json:"iat,omitempty"`
	BBox []bbox   `json:"bbox,omitempty"`
	CIDR []string `json:"cidr,omitempty"`
	UDP  []string `json:"udp,omitempty"` // addresses whose UDP stations this token owns (bind_ip); not a lock
	// UDPIDs are the station ids of the addresses in UDP, so the accounts service can link those stations to the
	// key's account without learning an address.
	UDPIDs []string `json:"udp_ids,omitempty"`
	Conns  int      `json:"conns,omitempty"`
	Rate   int      `json:"rate,omitempty"`  // messages per second per connection; excess is thinned, not disconnected
	Area   float64  `json:"area,omitempty"`  // max total subscribed bbox area, square degrees; 0 = unlimited, <0 = MMSI-only
	MMSIs  int      `json:"mmsis,omitempty"` // max vessels named per request (0 = unlimited): MMSIs, IMOs, and on a list query ENIs, each IMO or ENI counting once however many vessels it follows
	RPM    *int     `json:"rpm,omitempty"`   // HTTP requests per minute per sub (nil = per-address default, 0 = unlimited)

	Feeder    bool `json:"-"` // earned for this connection: the token's station, or a UDP station on its network, is feeding (see tiers.go)
	FeederOwn bool `json:"-"` // Feeder, earned by the token's own stations rather than its network's

	// Allowance names a shared allowance from the token's account, "plan" or "feeder", counted under Owner;
	// "" is the token's own (see tiers.go).
	Allowance string `json:"-"`
	Owner     string `json:"-"`
	// options are every allowance the token has, in the order a request tries them, this one among them.
	// nil when the token has only its own.
	options []*Claims
}

// allowsMMSIs: a subscription may follow at most this many vessels by MMSI or IMO, and a list query name at most this many by MMSI, IMO, or ENI (0 = unlimited).
func (c *Claims) allowsMMSIs(n int) bool { return c.MMSIs <= 0 || n <= c.MMSIs }

// allowsArea: the total area of the requested boxes must not exceed the claim (0 = unlimited, <0 = no boxes).
func (c *Claims) allowsArea(boxes []bbox) bool {
	if c.Area == 0 {
		return true
	}
	if c.Area < 0 { // MMSI-only: no boxes at all, so a zero-area line box cannot slip under the cap
		return len(boxes) == 0
	}
	total := 0.0
	for _, b := range boxes {
		total += math.Abs((b[2] - b[0]) * (b[3] - b[1]))
	}
	return total <= c.Area
}

// pacer thins a connection to at most n events per second. ponytail: fixed one-second window.
type pacer struct {
	n    int
	sec  int64
	sent int
}

func (p *pacer) allow(now time.Time) bool {
	if p.n <= 0 {
		return true
	}
	if s := now.Unix(); s != p.sec {
		p.sec, p.sent = s, 0
	}
	p.sent++
	return p.sent <= p.n
}

func (c *Claims) may(action string) bool {
	switch c.Role {
	case "admin":
		return true
	case "feeder":
		return action == "publish"
	case "peer", "personal": // personal: self-minted for a device key; publishes as itself, never a trust upgrade
		return action == "publish" || action == "subscribe"
	case "partner", "anonymous":
		return action == "subscribe"
	}
	return false
}

// mayRaw: the deduplicated raw feed is for feeders (minted, or earned by contribution), peers, partners, admins,
// and tokens using their account's plan.
func (c *Claims) mayRaw() bool {
	switch c.Role {
	case "feeder", "peer", "partner", "admin":
		return true
	}
	return c.Feeder || c.Allowance == "plan"
}

// allowsBox: the requested box must lie inside one of the claim's boxes (no claim boxes = anywhere).
func (c *Claims) allowsBox(b bbox) bool {
	if len(c.BBox) == 0 {
		return true
	}
	for _, a := range c.BBox {
		if b[0] >= a[0] && b[1] >= a[1] && b[2] <= a[2] && b[3] <= a[3] {
			return true
		}
	}
	return false
}

// boundCIDR: a token from the personal issuer whose cidr is one plain address got it from bind_ip before the
// udp claim existed. It proves ownership of that address's UDP station, like udp, and does not lock the token
// there. An operator-minted cidr (aiscast-key -cidr) is signed by another kid and stays a lock.
func (c *Claims) boundCIDR() bool {
	return c.Role == "personal" && len(c.CIDR) == 1 && net.ParseIP(c.CIDR[0]) != nil && c.Kid != "" && c.Kid == personalKid()
}

func (c *Claims) allowsIP(ip string) bool {
	if len(c.CIDR) == 0 || c.boundCIDR() {
		return true
	}
	addr := net.ParseIP(ip)
	for _, s := range c.CIDR {
		if _, n, err := net.ParseCIDR(s); err == nil && n.Contains(addr) {
			return true
		}
		if net.ParseIP(s) != nil && net.ParseIP(s).Equal(addr) {
			return true
		}
	}
	return false
}

var subShape = regexp.MustCompile(`^[A-Za-z0-9_.:=/+-]{1,128}$`).MatchString

// validSub is a subject a token may carry. None ends in ".png": the web client serves a station's
// share card at its page's address with ".png" added (client/app/lib/shareCard.server.tsx), so a
// station named that way would lose its page to another station's card.
func validSub(s string) bool {
	return subShape(s) && !strings.HasSuffix(strings.ToLower(s), ".png")
}

func signToken(priv ed25519.PrivateKey, c Claims) (string, error) {
	if !validSub(c.Sub) || c.Role == "" {
		return "", errors.New("claims need sub and role")
	}
	body, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	b64 := base64.RawURLEncoding.EncodeToString(body)
	sig := ed25519.Sign(priv, []byte(tokenPrefix+b64))
	return tokenPrefix + b64 + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// verifier holds the trusted issuer public keys by kid and the revocation list.
type verifier struct {
	keys          map[string]ed25519.PublicKey
	revoked       map[string]bool
	accountIssuer string
	entitlements  *entitlementCache
	spared        map[string]bool // NODE_SUBS: subjects the entitlement feed cannot revoke
}

// verifierFromEnv: ISSUER_PUBKEYS="kid:base64pub,kid:base64pub"; REVOKED_SUBS="sub,sub".
func verifierFromEnv() *verifier {
	v := &verifier{keys: map[string]ed25519.PublicKey{}, revoked: map[string]bool{}}
	for _, kv := range strings.Split(os.Getenv("ISSUER_PUBKEYS"), ",") {
		if kid, pub, ok := strings.Cut(strings.TrimSpace(kv), ":"); ok {
			if b, err := base64.RawURLEncoding.DecodeString(pub); err == nil && len(b) == ed25519.PublicKeySize {
				v.keys[kid] = ed25519.PublicKey(b)
			} else {
				log.Printf("ISSUER_PUBKEYS: bad key for kid %q", kid)
			}
		}
	}
	if key := os.Getenv("ACCOUNT_ISSUER_PUBKEY"); key != "" {
		kid, pub, ok := strings.Cut(key, ":")
		b, err := base64.RawURLEncoding.DecodeString(pub)
		if !ok || kid == "" || err != nil || len(b) != ed25519.PublicKeySize {
			log.Print("ACCOUNT_ISSUER_PUBKEY: invalid key")
		} else {
			pubKey := ed25519.PublicKey(b)
			_, personalKey := personalIssuer()
			collision := kid == personalKid() || (personalKey != nil && personalKey.Public().(ed25519.PublicKey).Equal(pubKey))
			for legacyKid, legacyKey := range v.keys {
				collision = collision || legacyKid == kid || legacyKey.Equal(pubKey)
			}
			if collision {
				log.Print("ACCOUNT_ISSUER_PUBKEY: use a key and kid distinct from existing issuers")
			} else {
				v.keys[kid] = pubKey
				v.accountIssuer = kid
				v.entitlements = &entitlementCache{}
			}
		}
	}
	for _, s := range strings.Split(os.Getenv("REVOKED_SUBS"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			v.revoked[s] = true
		}
	}
	if len(v.keys) == 0 && !noAuth {
		log.Printf("ISSUER_PUBKEYS unset: no token can verify; only INSECURE_NO_AUTH=1 would admit anyone")
	}
	if !anonymousAccess && !noAuth && v.keys[personalKid()] != nil {
		log.Printf("ANONYMOUS_ACCESS=off with PERSONAL_ISSUER_KEY set: anyone can still mint a personal token at /v1/keys and use it")
	}
	return v
}

var errBadToken = errors.New("invalid token")

// revokedStation is whether id is the station of a token subject in REVOKED_SUBS.
func (v *verifier) revokedStation(id string) bool {
	sub, ok := strings.CutPrefix(id, "station:")
	if relayed, isPeer := strings.CutPrefix(id, peerSource+":"); isPeer {
		// A node's relayed UDP senders, peer:<sub>/udp:<hash>, or peer:<sub> from a node the hub has not listed, go
		// with the node's token.
		sub, ok = relayed, true
	}
	if !ok || v == nil {
		return false
	}
	if v.isRevoked(sub) {
		return true
	}
	// A node's station, station:<sub>/<station>: only <sub>'s token can file one, so revoking it removes them all.
	owner, rest, nested := strings.Cut(sub, "/")
	return nested && nodeStation(owner, rest) && v.isRevoked(owner)
}

// nodeStation: <owner>/<rest> is a node's station rather than one subject holding a slash. A key subject never has
// a slash of its own, and a node's station ids are volunteer ids.
func nodeStation(owner, rest string) bool {
	return keySub(owner) || volunteer(rest)
}

// keySub is a subject minted for a client's own key, ed25519:<key> or mldsa44:<hash>, in base64url, so with no slash.
func keySub(sub string) bool {
	return strings.HasPrefix(sub, algEd25519+":") || strings.HasPrefix(sub, algMLDSA44+":")
}

func (v *verifier) verify(token string, now time.Time) (*Claims, error) {
	rest, ok := strings.CutPrefix(token, tokenPrefix)
	if !ok {
		return nil, errBadToken
	}
	b64, sigB64, ok := strings.Cut(rest, ".")
	if !ok {
		return nil, errBadToken
	}
	body, err := base64.RawURLEncoding.DecodeString(b64)
	if err != nil {
		return nil, errBadToken
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return nil, errBadToken
	}
	var c Claims
	if json.Unmarshal(body, &c) != nil || !validSub(c.Sub) || appSubject(c.Sub) {
		return nil, errBadToken
	}
	pub, ok := v.keys[c.Kid]
	if !ok || !ed25519.Verify(pub, []byte(tokenPrefix+b64), sig) {
		return nil, errBadToken
	}
	if c.Exp != 0 && now.Unix() > c.Exp { // no exp = never expires; misuse is handled by revocation
		return nil, errors.New("token expired")
	}
	if v.isRevoked(c.Sub) {
		return nil, errors.New("token revoked")
	}
	if v.isReplaced(&c) {
		return nil, errors.New("token replaced by a newer one")
	}
	if c.Kid == v.accountIssuer && v.accountIssuer != "" {
		if !accountSubject(c.Sub) || c.Role != "partner" || c.Exp != 0 {
			return nil, errBadToken
		}
		e, ok := v.entitlements.lookup(c.Sub, now)
		if !ok {
			return nil, errInactiveEntitlement
		}
		return &Claims{
			Kid: c.Kid, Sub: c.Sub, Role: c.Role, Iat: c.Iat, Exp: c.Exp,
			Conns: e.Conns, Area: e.Area, MMSIs: e.MMSIs,
		}, nil
	}
	if v.accountIssuer != "" && strings.HasPrefix(c.Sub, "acct:") {
		return nil, errBadToken
	}
	return &c, nil
}

// appSubject is a subject in the app: namespace, reserved for the users of an app's account. No token with one
// verifies, whoever signed it.
func appSubject(sub string) bool { return strings.HasPrefix(sub, "app:") }

// errReadOnlyToken refuses a send from a token that can only read: a paid or hand-issued partner token.
var errReadOnlyToken = forbiddenError{"this token can only read; send data with a station's token, from " + mcpTokenURL}

// requestToken finds a token in Authorization: Bearer, Basic auth (either field), or ?key=.
func requestToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	if u, pw, ok := r.BasicAuth(); ok { // AIS-catcher USERPWD "anything:token" or "token:"
		if strings.HasPrefix(pw, tokenPrefix) {
			return pw
		}
		if strings.HasPrefix(u, tokenPrefix) {
			return u
		}
	}
	return r.URL.Query().Get("key")
}

// authorize: token from the request, verified, role allows action, IP allowed. With INSECURE_NO_AUTH a missing or
// bad token yields an anonymous admin identity (local development only).
func (p *Pipeline) authorize(r *http.Request, action string) (*Claims, error) {
	c, err := p.authorizeToken(requestToken(r), clientIP(r), action)
	noteClaims(r, c)
	return c, err
}

// forbiddenError marks a token that verified but may not do this, here or from this address, as distinct
// from one that did not verify at all; MQTT CONNECT answers the two with different return codes.
type forbiddenError struct{ msg string }

func (e forbiddenError) Error() string { return e.msg }

// authorizeToken is authorize for a token that did not arrive in an HTTP request (MQTT CONNECT).
func (p *Pipeline) authorizeToken(tok, ip, action string) (*Claims, error) {
	c, err := p.auth.verify(tok, time.Now())
	if err != nil {
		if noAuth {
			return &Claims{Sub: "anon", Role: "admin"}, nil
		}
		return nil, err
	}
	c = p.effective(c, ip)
	if !c.may(action) {
		if action == "publish" && c.Role == "partner" {
			return nil, errReadOnlyToken
		}
		return nil, forbiddenError{fmt.Sprintf("role %s may not %s", c.Role, action)}
	}
	if !c.allowsIP(ip) {
		return nil, forbiddenError{"token not valid from this address"}
	}
	return c, nil
}

// verifiedKey holds the claims api() already verified for a request, nil for a tokenless one, so the handler
// it wraps does not verify the same token again. api() refuses a token that did not verify, so no error is kept.
type verifiedKey struct{}

func withVerified(r *http.Request, c *Claims) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), verifiedKey{}, c))
}

// errTokenRequired refuses a request with no token while ANONYMOUS_ACCESS is off.
var errTokenRequired = errors.New("a token is required: this server does not serve anonymous requests")

// socketClaims verifies the token on a WebSocket request. No token → anonymous (nil, nil), or errTokenRequired
// while ANONYMOUS_ACCESS is off. A token that is present but invalid, or not valid from this address, is an
// error: it must never degrade to anonymous access.
func (p *Pipeline) socketClaims(r *http.Request) (*Claims, error) {
	if c, ok := r.Context().Value(verifiedKey{}).(*Claims); ok {
		return c, nil
	}
	tok := requestToken(r)
	if tok == "" || p.isProbe(tok) {
		if tok == "" && !anonymousAccess && !noAuth {
			return nil, errTokenRequired
		}
		return nil, nil
	}
	c, err := p.auth.verify(tok, time.Now())
	if err != nil {
		if noAuth {
			return &Claims{Sub: "anon", Role: "admin"}, nil
		}
		return nil, err
	}
	noteClaims(r, c)
	if !c.allowsIP(clientIP(r)) {
		return nil, errors.New("token not valid from this address")
	}
	resolved, owner := p.effectiveWithOwner(c, clientIP(r))
	// The routes that read tracks. The access line keeps an /mcp request's owner only if it called the track tool.
	track := r.Method == http.MethodGet && r.Pattern == "/v1/vessels/{mmsi}/track" || r.Method == http.MethodPost && r.Pattern == "/mcp"
	if p.trackUsage && owner != "" && track {
		if n, ok := r.Context().Value(accessNoteKey{}).(*accessNote); ok {
			n.trackOwner = usageID("owner", owner)
		}
	}
	return resolved, nil
}

// orAnonymous fills in the anonymous tier for a tokenless request, with the feeder tier when the request's
// network feeds by UDP. Handlers with a connect limit apply it after that check, so anonymous connects stay
// keyed by address across every endpoint.
func (p *Pipeline) orAnonymous(cl *Claims, r *http.Request) *Claims {
	if cl != nil {
		return cl
	}
	if noAuth {
		return &Claims{Sub: "anon", Role: "admin"}
	}
	ip := clientIP(r)
	return p.effective(anonymousClaims(ip), ip)
}

// requestClaims is socketClaims with the anonymous tier filled in, for handlers without a connect limit.
func (p *Pipeline) requestClaims(r *http.Request) (*Claims, error) {
	cl, err := p.socketClaims(r)
	if err != nil {
		return nil, err
	}
	return p.orAnonymous(cl, r), nil
}

// ---- personal tokens: POST /v1/keys {"pubkey": ..., "ts": ..., "sig": ...} ----
// The server holds a separate personal-tier issuer key (PERSONAL_ISSUER_KEY, base64 seed); what it mints is
// bounded by personalClaims, so a compromised box can only hand out personal-tier access.

// personalKid is the personal issuer's kid, without deriving its key.
func personalKid() string {
	kid, _, _ := strings.Cut(os.Getenv("PERSONAL_ISSUER_KEY"), ":")
	return kid
}

var personalIssuer = func() (string, ed25519.PrivateKey) {
	kid, seed, ok := strings.Cut(os.Getenv("PERSONAL_ISSUER_KEY"), ":")
	if !ok {
		return "", nil
	}
	b, err := base64.RawURLEncoding.DecodeString(seed)
	if err != nil || len(b) != ed25519.SeedSize {
		log.Printf("PERSONAL_ISSUER_KEY: bad seed")
		return "", nil
	}
	return kid, ed25519.NewKeyFromSeed(b)
}

var keysLimit = newLimiter("keys", keysPerMinute) // personal-token requests per address per minute: one is all a client needs

// mintBudget bounds how many new keys one address is given a token for in an hour. A key that has had a token
// before never counts (see mintPersonal), so a client renewing a short ttl is not refused: what it bounds is
// minting many identities to multiply the per-token limits.
type mintBudget struct {
	mu   sync.Mutex
	seen map[string]*mintWindow
}

type mintWindow struct {
	start time.Time
	subs  map[string]*mintPlace
}

// mintPlace is one key's place in an address's hour.
type mintPlace struct {
	w       *mintWindow
	sub     string
	pending int  // requests for the key still minting
	minted  bool // one of them was given a token, so the place is spent
}

// reserve takes one of addr's places for sub, in one step so that requests arriving together cannot each see
// room. It answers nil, with how long until the hour ends, when addr has none left. Requests for a key that
// already holds a place share it. Every caller that gets a place settles it when its mint ends.
func (b *mintBudget) reserve(addr, sub string, now time.Time) (*mintPlace, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.seen) > 10000 { // drop the windows that have ended, so idle addresses do not accumulate
		for k, w := range b.seen {
			if now.Sub(w.start) > time.Hour {
				delete(b.seen, k)
			}
		}
	}
	if b.seen == nil {
		b.seen = map[string]*mintWindow{}
	}
	w := b.seen[addr]
	if w == nil || now.Sub(w.start) > time.Hour {
		w = &mintWindow{start: now, subs: map[string]*mintPlace{}}
		b.seen[addr] = w
	}
	pl := w.subs[sub]
	if pl == nil {
		if len(w.subs) >= keysPerHour {
			return nil, time.Hour - now.Sub(w.start)
		}
		pl = &mintPlace{w: w, sub: sub}
		w.subs[sub] = pl
	}
	pl.pending++
	return pl, 0
}

// settle ends one request's hold on the place reserve gave it. The place is given back only once every
// request sharing it has ended and none was given a token, so a failing request cannot free a place that
// another request for the same key mints on, whichever of them asked first. It acts on the place itself, not
// on whatever the address holds for the key now, which may be a place in a later hour.
func (b *mintBudget) settle(pl *mintPlace, minted bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	pl.pending--
	pl.minted = pl.minted || minted
	if pl.pending <= 0 && !pl.minted && pl.w.subs[pl.sub] == pl {
		delete(pl.w.subs, pl.sub)
	}
}

// mintRequest asks for a personal token, over POST /v1/keys or the /v1/stream register frame. ts and sig prove
// the requester holds the key: sig signs mintSignature with it, and every request must carry them.
type mintRequest struct {
	Pubkey     string  `json:"pubkey"`
	Alg        string  `json:"alg,omitempty"`         // ed25519 (the default) or mldsa44
	BindIP     bool    `json:"bind_ip"`               // also claim the requester's address, so its UDP station counts as this token's
	Name       *string `json:"name,omitempty"`        // the operator's name for the station; "" clears it
	VesselName *string `json:"vessel_name,omitempty"` // the boat's name, from the Signal K plugin; "" clears it
	TTL        *int64  `json:"ttl,omitempty"`         // seconds until the token expires; absent = never, and present must be in range
	TS         int64   `json:"ts,omitempty"`          // unix seconds
	Sig        string  `json:"sig,omitempty"`         // base64url signature by pubkey
}

// mintError is a refused mint: the message is safe to show the client, and status is what /v1/keys answers.
type mintError struct {
	status int
	msg    string
	retry  time.Duration // for a 429: how long until the request can succeed
}

func (e *mintError) Error() string { return e.msg }

// mintPersonal is the one mint path behind both POST /v1/keys and /v1/stream's register frame, so the two
// transports cannot drift (same claims, same bind_ip behaviour, same client-safe error strings). nameErr says
// why a requested name was not stored; the token is issued regardless. by is mintedBy of the request.
func (p *Pipeline) mintPersonal(ip, by string, req mintRequest) (token string, c Claims, nameErr string, err error) {
	kid, priv := personalIssuer()
	if priv == nil {
		return "", Claims{}, "", mintErrorf(http.StatusNotImplemented, "personal tokens not enabled")
	}
	k, kerr := parseMintKey(req.Alg, req.Pubkey)
	if kerr != nil {
		return "", Claims{}, "", kerr
	}
	if k.ed != nil && p.renameAuth.key.Equal(k.ed) {
		return "", Claims{}, "", mintErrorf(http.StatusForbidden, "this key is reserved for staff station names")
	}
	if ferr := checkMintFields(req); ferr != nil {
		if req.Sig == "" {
			p.stats.keysRefusedUnsigned.Add(1)
		}
		return "", Claims{}, "", ferr
	}
	// An address under penalty mints no new keys. A key that held a token before the penalty began, with no
	// strikes of its own, may renew, so a neighbor whose short-lived token expires keeps working.
	// The transports ask mintHeld first, before charging the mint limit; this asks again, uncounted, since a
	// penalty can begin in between. first is read once, before checkMint stamps a first mint's time.
	sub := k.sub()
	first := p.names.firstSigned(stationSource(sub))
	if wait, key := p.bans.mintHold(ip, sub, first, false); wait > 0 {
		return "", Claims{}, "", p.mintHeldError(key, wait)
	}
	defer func() {
		if err == nil { // its new token carries the penalty's time, and must pass it like the old one
			p.bans.renewed(ip, sub, first)
		}
	}()
	now := time.Now()
	c = personalClaims(kid, sub, now)
	// A key the station record has signed for before is renewing, whatever address it comes from and however
	// long ago; only a new key takes a place in the address's hour.
	if !p.names.signedBefore(stationSource(c.Sub)) {
		place, wait := p.mintKeys.reserve(addrKey(ip), c.Sub, now)
		if place == nil {
			p.refuse("mint", "")
			return "", Claims{}, "", &mintError{status: http.StatusTooManyRequests, retry: wait, msg: fmt.Sprintf("rate limited: this address has been given tokens for %d new keys in the last hour. Retry in %d s. One token is all a client needs; keep it and send it again", keysPerHour, retrySecs(wait))}
		}
		defer func() { p.mintKeys.settle(place, err == nil) }()
	}
	if cerr := p.names.checkMint(stationSource(c.Sub), k, req, now); cerr != nil {
		return "", Claims{}, "", mintErrorf(http.StatusForbidden, cerr.Error())
	}
	if req.TTL != nil {
		c.Exp = now.Unix() + *req.TTL
	}
	if req.BindIP {
		c.UDP, c.UDPIDs = []string{ip}, []string{udpStation(ip)}
	}
	ids := []string{stationSource(c.Sub)}
	if req.BindIP {
		ids = append(ids, udpStation(ip))
	}
	nameErr = p.names.applyNames(ids, req, now)
	p.names.noteMint(ids, by)
	// The replay guard is saved before the token exists: a crash between the two must not let the next process
	// accept the same signed request again. Without a store (STORE=off) it lasts as long as the process.
	if werr := p.names.write(ids); werr != nil {
		log.Printf("stations: %v", werr)
		return "", Claims{}, "", mintErrorf(http.StatusInternalServerError, "could not save the station; try again")
	}
	token, serr := signToken(priv, c)
	if serr != nil { // a signing failure is ours, not the client's
		return "", Claims{}, "", mintErrorf(http.StatusInternalServerError, serr.Error())
	}
	p.stats.keysMinted.Add(1)
	return token, c, nameErr, nil
}

// mintHeld is how long a mint request from ip must wait for a penalty, and the penalty's key, checked before
// the request is charged to the mint limit, so a held request is not counted there. It counts the request
// in aiscast_ban_held_total. A request whose key does not parse is not held here; mintPersonal refuses it.
func (p *Pipeline) mintHeld(ip string, req mintRequest) (time.Duration, string) {
	k, err := parseMintKey(req.Alg, req.Pubkey)
	if err != nil {
		return 0, ""
	}
	sub := k.sub()
	return p.bans.mintHold(ip, sub, p.names.firstSigned(stationSource(sub)), true)
}

// mintHeldError is the refusal of a mint a penalty holds.
func (p *Pipeline) mintHeldError(key string, wait time.Duration) *mintError {
	msg := p.bans.heldText(key, wait)
	if !strings.HasPrefix(key, "t:") {
		msg = fmt.Sprintf("held: this address is under a penalty, and cannot be given a token for a new key, or for a key with strikes of its own, for %d s. A key that held a token before the penalty began may renew. Limits: %s", retrySecs(wait), limitsURL)
	}
	return &mintError{status: http.StatusTooManyRequests, retry: wait, msg: msg}
}

func (p *Pipeline) serveKeys(w http.ResponseWriter, r *http.Request) {
	if preflight(w, r, corsHeaders) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST {\"pubkey\": \"<base64url public key>\", \"ts\": <unix seconds>, \"sig\": \"<base64url signature>\"}", http.StatusMethodNotAllowed)
		return
	}
	// Minting is the address's act, whatever token the request carries. The penalty is checked once the key
	// is known, since a key that held a token before the penalty may renew, and before the mint limit, so a
	// held request is not counted there.
	var req mintRequest
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req) != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if wait, key := p.mintHeld(clientIP(r), req); wait > 0 {
		me := p.mintHeldError(key, wait)
		w.Header().Set("Retry-After", strconv.Itoa(retrySecs(me.retry)))
		http.Error(w, me.msg, me.status)
		return
	}
	if p.limited(w, keysLimit, limitKey(r), addrWho(r)) {
		return
	}
	tok, c, nameErr, err := p.mintPersonal(clientIP(r), mintedBy(r), req)
	if err != nil {
		var me *mintError
		errors.As(err, &me)
		if me.retry > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(retrySecs(me.retry)))
		}
		http.Error(w, me.msg, me.status)
		return
	}
	out := map[string]any{"token": tok, "claims": c, "signed": true} // lets a client tell this server from one that ignores sig
	if nameErr != "" {
		out["name_error"] = nameErr
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

// newIssuerKey makes an issuer keypair; used by the CLI and tests.
func newIssuerKey() (pub, seed string) {
	pk, sk, _ := ed25519.GenerateKey(rand.Reader)
	return base64.RawURLEncoding.EncodeToString(pk), base64.RawURLEncoding.EncodeToString(sk.Seed())
}
