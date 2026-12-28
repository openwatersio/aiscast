package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BertoldVdb/go-ais"
	"github.com/coder/websocket"
)

const maxPublishFrame = 1000 // sentences per publish frame; the rest are dropped and counted

// Context takeover keeps each connection's 32 KB deflate window, about 1.2 MB of compressor state per
// connection. It pays for itself: a /v1 frame is ~800 bytes and compresses about 1.5x on its own but
// about 5.5x against the frames before it, and no takeover also costs more CPU per frame, since the
// compressor resets for every message. BenchmarkCompression* measures the three modes.
var wsOpts = &websocket.AcceptOptions{OriginPatterns: []string{"*"}, CompressionMode: websocket.CompressionContextTakeover}

// v1Opts also offers the mqtt subprotocol: /v1/stream carries MQTT for a client that asks for it (mqtt.go).
var v1Opts = &websocket.AcceptOptions{OriginPatterns: []string{"*"}, CompressionMode: websocket.CompressionContextTakeover, Subprotocols: []string{"mqtt"}}

// Vars so tests can shrink them; atomic because a handler's pingLoop can outlive its test and read while
// the next test writes.
var pingEvery, pingTimeout, writeTimeout atomic.Int64

func init() {
	pingEvery.Store(int64(30 * time.Second))
	pingTimeout.Store(int64(10 * time.Second))
	// A stream write blocks only when the client has stopped draining its socket. The fan-out queue holds
	// subBuffer global events, about 1.5 s at production rates, so a client stalled longer than that has
	// already overflowed and is closed on its next event; waiting past it only drops more of its events.
	// MQTT keeps its own 10 s deadline: it only ingests, so its writes are acknowledgements, never fan-out.
	writeTimeout.Store(int64(2 * time.Second))
}

// pingLoop ends the handler when the peer stops answering pings, so a dropped link (NAT/VPN timeout, half-open
// socket behind a proxy) releases its stream slots instead of holding them until TCP gives up. Ping only
// completes while the handler's Read loop is running; every stream handler has one.
func (p *Pipeline) pingLoop(ctx context.Context, c *websocket.Conn, cancel context.CancelFunc) {
	defer cancel()
	t := time.NewTicker(time.Duration(pingEvery.Load()))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, pc := context.WithTimeout(ctx, time.Duration(pingTimeout.Load()))
			err := c.Ping(pctx)
			pc()
			if err != nil {
				if ctx.Err() == nil { // peer is gone; skip the close handshake it would never answer
					p.stats.pingTimeouts.Add(1)
					c.CloseNow()
				}
				return
			}
		}
	}
}

// noteSlow records a stream that ended with its fan-out queue overflowed, whether the overflow check or a
// write deadline closed it. aiscast_client_drops_total counts events, so one stalled link reads as dozens
// a second; this counts the clients and names them, so a flaky feeder can be told from a stall shared by many.
func (p *Pipeline) noteSlow(sub *subscriber, protocol string, c *Claims, r *http.Request) {
	if !sub.overflow.Load() {
		return
	}
	p.streams.closedSlow(protocol, c)
	who := c.Sub
	if c.Role == "anonymous" {
		who = "anon" // its sub carries the full address
	}
	network, _ := clientNet(clientIP(r))
	log.Printf("stream: %s %s client too slow: sub=%q net=%s", protocol, tierOf(c), who, network)
}

// ---- /v0/stream: aisstream.io wire protocol. Frozen; nothing here may deviate. ----

// aisstream's subscription object; encoding/json matches keys case-insensitively, as aisstream does.
type v0Sub struct {
	APIKey             string
	BoundingBoxes      [][][]float64
	FiltersShipMMSI    []string
	FilterMessageTypes []string
}

type bbox [4]float64 // minLat, minLon, maxLat, maxLon

func (b bbox) contains(lat, lon float64) bool {
	return lat >= b[0] && lat <= b[2] && lon >= b[1] && lon <= b[3]
}

type v0Filter struct {
	boxes []bbox
	mmsi  map[uint32]bool
	types map[string]bool
	// admits is "" for an allowance that admits the subscription, or the aisstream refusal.
	admits func(*Claims) string
}

const (
	errBadKey    = "Api Key Is Not Valid"
	errMalformed = "Subscription Object Is Malformed"
)

const (
	errBoxDenied   = "Bounding Box Not Allowed For This Key"
	errMMSIsDenied = "Too Many MMSI Filters For This Key"
)

// parseV0Sub validates an aisstream subscription against the token in APIKey. The claims of the first of the
// token's allowances that admits it come back so the caller can enforce connection caps, with the filter's
// admits for moving between them; with INSECURE_NO_AUTH any non-empty key is an anonymous admin.
func (p *Pipeline) parseV0Sub(data []byte, ip string) (*v0Filter, *Claims, string) {
	var s v0Sub
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, nil, errMalformed
	}
	if s.APIKey == "" {
		return nil, nil, errBadKey
	}
	c, err := p.auth.verify(s.APIKey, time.Now())
	if err != nil {
		if !noAuth {
			return nil, nil, errBadKey
		}
		c = &Claims{Sub: "anon", Role: "admin"}
	}
	c = p.effective(c, ip) // earned feeder tier applies on /v0 too
	if !c.may("subscribe") || !c.allowsIP(ip) {
		return nil, nil, errBadKey
	}
	if len(s.BoundingBoxes) == 0 {
		return nil, nil, errMalformed
	}
	f := &v0Filter{}
	for _, box := range s.BoundingBoxes {
		if len(box) != 2 || len(box[0]) != 2 || len(box[1]) != 2 {
			return nil, nil, errMalformed
		}
		b := bbox{min(box[0][0], box[1][0]), min(box[0][1], box[1][1]), max(box[0][0], box[1][0]), max(box[0][1], box[1][1])}
		if b[0] < -90 || b[2] > 90 || b[1] < -180 || b[3] > 180 {
			return nil, nil, errMalformed
		}
		f.boxes = append(f.boxes, b)
	}
	f.admits = func(c *Claims) string {
		if len(s.FiltersShipMMSI) > 50 && c.MMSIs <= 50 && !p.auth.isAccountToken(c) && c.Allowance == "" { // aisstream caps the list at 50 unless the token's mmsis claim raises it
			return errMalformed
		}
		for _, b := range f.boxes {
			if !c.allowsBox(b) {
				return errBoxDenied
			}
		}
		// an MMSI filter bounds the traffic by the list, not the box, so the area cap does not apply to it
		if len(s.FiltersShipMMSI) == 0 && !c.allowsArea(f.boxes) {
			return errBoxDenied
		}
		if !c.allowsMMSIs(len(s.FiltersShipMMSI)) {
			return errMMSIsDenied
		}
		return ""
	}
	c, msg := choose(c, f.admits)
	if msg != "" {
		return nil, nil, msg
	}
	if len(s.FiltersShipMMSI) > 0 {
		f.mmsi = map[uint32]bool{}
		for _, m := range s.FiltersShipMMSI {
			n, err := strconv.ParseUint(m, 10, 32)
			if err != nil || len(m) != 9 {
				return nil, nil, errMalformed
			}
			f.mmsi[uint32(n)] = true
		}
	}
	if len(s.FilterMessageTypes) > 0 {
		f.types = map[string]bool{}
		for _, t := range s.FilterMessageTypes {
			if f.types[t] {
				return nil, nil, errMalformed // duplicates are rejected upstream
			}
			f.types[t] = true
		}
	}
	return f, c, ""
}

func (f *v0Filter) match(ev *Event) bool {
	if f.mmsi != nil && !f.mmsi[ev.MMSI] || f.types != nil && !f.types[ev.Type] || !ev.HasPos {
		return false
	}
	for _, b := range f.boxes {
		if b.contains(ev.Lat, ev.Lon) {
			return true
		}
	}
	return false
}

// renderV0 produces the aisstream envelope. The packet is round-tripped through a map so keys come out
// sorted, matching aisstream's output; MetaData is a map for the same reason.
func (ev *Event) renderV0() []byte {
	ev.v0Once.Do(func() {
		b, _ := json.Marshal(ev.Packet)
		var m map[string]any
		json.Unmarshal(b, &m)
		meta := map[string]any{
			"MMSI": ev.MMSI, "MMSI_String": ev.MMSI, "ShipName": ev.Name,
			"latitude": ev.Lat, "longitude": ev.Lon, "time_utc": ev.Time.UTC().String(),
		}
		ev.v0, _ = json.Marshal(map[string]any{"Message": map[string]any{ev.Type: m}, "MessageType": ev.Type, "MetaData": meta})
	})
	return ev.v0
}

func wsWriteJSON(ctx context.Context, c *websocket.Conn, v any) error {
	b, _ := json.Marshal(v)
	return wsWrite(ctx, c, b)
}

func wsWrite(ctx context.Context, c *websocket.Conn, b []byte) error {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(writeTimeout.Load()))
	defer cancel()
	return c.Write(ctx, websocket.MessageText, b)
}

func websocketCompressed(w http.ResponseWriter) bool {
	return strings.Contains(w.Header().Get("Sec-WebSocket-Extensions"), "permessage-deflate")
}

func (p *Pipeline) serveV0(w http.ResponseWriter, r *http.Request) {
	// The token arrives after the handshake, so a penalty is checked once it does. The connect limit's
	// refusals strike no one: every /v0 caller has a token, and striking its address would hold the
	// tokenless neighbors there while most tokens pass an address penalty.
	if p.limited(w, wsConnectLimit, limitKey(r), banWho{}) {
		return
	}
	c, err := websocket.Accept(w, r, wsOpts)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(64 << 10)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go p.pingLoop(ctx, c, cancel)
	// Accept sets the extensions header only when the client's permessage-deflate offer was taken.
	compressed := websocketCompressed(w)
	confirm, _ := json.Marshal(map[string]any{"MessageType": "SubscriptionConfirmation",
		"Message": map[string]bool{"CompressionEnabled": compressed}})

	var filter atomic.Pointer[v0Filter]
	var pace atomic.Pointer[pacer] // the resend reader swaps it when the subscription moves to another allowance
	pace.Store(&pacer{})
	var mu sync.Mutex // the slot and its metric, which the resend reader changes while the handler may be exiting
	var slot *streamSlot
	var untrack func()
	var sub *subscriber // registered on the first subscription, before it is confirmed
	defer func() {
		if sub != nil {
			p.unsubscribe(sub)
		}
		mu.Lock()
		if slot != nil {
			slot.release()
			untrack()
		}
		mu.Unlock()
	}()
	ip := clientIP(r)
	current := func() *Claims {
		mu.Lock()
		defer mu.Unlock()
		if slot == nil {
			return nil
		}
		return slot.claims()
	}
	accessLog := subscriptionLog{p: p, r: r}
	readSub := func(timeout time.Duration) bool {
		rctx := ctx
		if timeout > 0 {
			var tc context.CancelFunc
			rctx, tc = context.WithTimeout(ctx, timeout)
			defer tc()
		}
		_, data, err := c.Read(rctx)
		if err != nil {
			return false
		}
		f, cl, msg := p.parseV0Sub(data, ip)
		owner := current()
		// A resend keeps the token. One that names another token is refused when either token's limits come from
		// an entitlement, since the stream is counted, paced, and watched as the first.
		if msg == "" && owner != nil && owner.Sub != cl.Sub &&
			(p.auth.isAccountToken(owner) || p.auth.isAccountToken(cl) || len(owner.choices()) > 1 || len(cl.choices()) > 1) {
			msg = errBadKey
		}
		if msg == "" {
			noteClaims(r, cl)
		}
		reason := ""
		if msg == "" && owner == nil {
			if wait, key := p.bans.hold(whoAt(ip, cl)); wait > 0 {
				msg = p.bans.heldText(key, wait)
				reason = fmt.Sprintf("held: retry in %d s", retrySecs(wait)) // a close reason holds 123 bytes
			}
		}
		refused := func(m string, full bool) string {
			if full {
				return "concurrent connections per user exceeded" // aisstream's wording
			}
			return m
		}
		if msg == "" && owner == nil {
			s, m, full := openStream(cl, ip, f.admits)
			if m != "" {
				msg = refused(m, full)
			} else {
				mu.Lock()
				slot = s
				untrack = p.streams.open("v0", slot.claims())
				untrackCompression := p.streams.openWebSocket("v0", compressed)
				rel := untrack
				untrack = func() { rel(); untrackCompression() }
				mu.Unlock()
				pace.Store(&pacer{n: s.claims().Rate})
				p.watchAccess(ctx, cancel, current)
			}
		} else if msg == "" && owner.Sub == cl.Sub { // a resend may move the stream to another of the token's allowances
			mu.Lock()
			changed, m, full := slot.take(cl, f.admits)
			if changed {
				untrack()
				untrackCompression := p.streams.openWebSocket("v0", compressed)
				rel := p.streams.open("v0", slot.claims())
				untrack = func() { rel(); untrackCompression() }
				pace.Store(&pacer{n: slot.claims().Rate})
			}
			mu.Unlock()
			if m != "" {
				msg = refused(m, full)
			}
		}
		if msg != "" {
			wsWriteJSON(ctx, c, map[string]string{"error": msg})
			if reason == "" {
				reason = msg
			}
			c.Close(websocket.StatusPolicyViolation, reason)
			return false
		}
		filter.Store(f) // resend replaces the subscription
		if sub == nil {
			sub = p.subscribe() // before the confirmation, so nothing after it is missed
		}
		accessLog.accepted(cl, http.StatusSwitchingProtocols, f.boxes, slices.Collect(maps.Keys(f.mmsi)), nil)
		return wsWrite(ctx, c, confirm) == nil // aisstream confirms every accepted subscription, whatever its type filter
	}
	if !readSub(3 * time.Second) { // aisstream's subscribe deadline
		return
	}
	go func() {
		defer cancel()
		for readSub(0) {
		}
	}()

	defer func() { p.noteSlow(sub, "v0", current(), r) }() // read at exit, not when deferred
	for {
		select {
		case <-ctx.Done():
			c.Close(websocket.StatusNormalClosure, "")
			return
		case ev := <-sub.ch:
			if sub.overflow.Load() {
				c.Close(websocket.StatusPolicyViolation, "client too slow")
				return
			}
			if !filter.Load().match(ev) {
				continue
			}
			if !pace.Load().allow(time.Now()) {
				p.stats.thinned.Add(1)
				continue
			}
			b := ev.renderV0()
			if wsWrite(ctx, c, b) != nil {
				return
			}
			p.fanout.v0.add(len(b))
		}
	}
}

// ---- /v1/stream: one socket, both directions. Peers, feeders, and chart clients all speak this. ----
// ponytail: minimal envelope of our own; revisit against NIP-01 before any second implementation exists.

type v1Frame struct {
	Type     string          `json:"type"`               // "subscribe" | "unsubscribe" | "publish" | "register"
	BBox     []bbox          `json:"bbox,omitempty"`     // subscribe: [minLat,minLon,maxLat,maxLon]...; empty = everything
	MMSI     []uint32        `json:"mmsi,omitempty"`     // subscribe: vessels to follow wherever they are (ORed with bbox)
	IMO      []uint32        `json:"imo,omitempty"`      // subscribe: vessels to follow by IMO number, for the tiers mayRaw admits
	ENI      json.RawMessage `json:"eni,omitempty"`      // subscribe: refused whatever it holds, since a stream does not follow by ENI
	NMEA     []string        `json:"nmea,omitempty"`     // publish: tagged or bare sentences
	Replay   bool            `json:"replay,omitempty"`   // publish: an offline backlog; stale TAG times are archived, not emitted
	Snapshot bool            `json:"snapshot,omitempty"` // subscribe: first replay the last known events for vessels already tracked
	Own      *bool           `json:"own,omitempty"`      // subscribe: false leaves out what this token's own stations published; absent or true sends it
	Pubkey   string          `json:"pubkey,omitempty"`   // register: base64url public key
	Alg      string          `json:"alg,omitempty"`      // register: ed25519 (the default) or mldsa44
	TTL      *int64          `json:"ttl,omitempty"`      // register: seconds until the token expires; absent = never
	BindIP   bool            `json:"bind_ip,omitempty"`  // register: claim this connection's UDP station for the token (as /v1/keys bind_ip)

	// register, as on /v1/keys: names for the station, and the signature proving the key
	Name       *string `json:"name,omitempty"`
	VesselName *string `json:"vessel_name,omitempty"`
	TS         int64   `json:"ts,omitempty"`
	Sig        string  `json:"sig,omitempty"`
}

// v1Welcome is the first frame on every /v1/stream socket: the tier in effect for this connection, so a
// client can size its bbox, pace itself, and back off reconnects without discovering the limits by error.
// termsURL is the terms of use, delivered with every /v1/stream response and welcome frame. That endpoint
// serves readers and feeders alike, and the terms make the contributor agreement part of them.
const termsURL = "https://openwaters.io/terms/"

// agreementURL is the contributor agreement, delivered with every /v1/receive response, which only takes
// data in, so that persistent feeders get the agreement on every interaction.
const agreementURL = "https://openwaters.io/ais/contributor-agreement/"

type v1Welcome struct {
	Type   string   `json:"type"` // "welcome"
	Sub    string   `json:"sub"`
	Role   string   `json:"role"`
	Feeder bool     `json:"feeder,omitempty"` // this connection is earning the feeder tier: its personal token's station, or its network's UDP station, is feeding
	Terms  string   `json:"terms"`            // the terms of use, which include the contributor agreement; publishing data is acceptance
	Limits v1Limits `json:"limits"`
	// Allowances lists, in the order a subscription tries them, every allowance a subscribe frame can move the
	// socket to, when the token has more than one. Limits gives the one in effect.
	Allowances []v1Allowance `json:"allowances,omitempty"`
}

// v1Allowance is one allowance's stream limits, with v1Limits' semantics.
type v1Allowance struct {
	Allowance string  `json:"allowance"` // "plan", "feeder" or "own"
	Conns     int     `json:"conns,omitempty"`
	Rate      int     `json:"rate,omitempty"`
	Area      float64 `json:"area,omitempty"`
	MMSIs     int     `json:"mmsis,omitempty"`
}

// v1Limits: absent/0 = unlimited; area < 0 = MMSI-only subscriptions. Same semantics as the token claims.
type v1Limits struct {
	Conns          int     `json:"conns,omitempty"`
	Rate           int     `json:"rate,omitempty"`
	Area           float64 `json:"area,omitempty"`
	MMSIs          int     `json:"mmsis,omitempty"`
	BBox           []bbox  `json:"bbox,omitempty"` // subscriptions must fit inside one of these
	Publish        bool    `json:"publish"`
	PublishPerMin  int     `json:"publish_per_min,omitempty"`
	PublishFrame   int     `json:"publish_frame,omitempty"` // sentences accepted per publish frame
	ConnectsPerMin int     `json:"connects_per_min"`
}

type v1Event struct {
	Type        string     `json:"type"`
	ID          string     `json:"id,omitempty"` // absent on synthesized snapshot reconstructions
	Time        time.Time  `json:"time"`
	Source      string     `json:"source"`
	License     string     `json:"license"`     // the source's license tag, as in the archive layout
	Attribution string     `json:"attribution"` // credit line the consumer must display; always opens with the Open Waters AIS credit
	Station     string     `json:"station"`
	Channel     string     `json:"channel"`
	NMEA        []string   `json:"nmea,omitempty"` // absent on synthesized snapshot reconstructions
	MMSI        uint32     `json:"mmsi"`
	MsgType     string     `json:"msg_type"`
	Lat         *float64   `json:"lat,omitempty"`
	Lon         *float64   `json:"lon,omitempty"`
	PositionAt  *time.Time `json:"position_at,omitempty"` // only when lat and lon are the vessel's last known, not this message's own
	Message     ais.Packet `json:"message"`
	Synthesized bool       `json:"synthesized"`
}

func (p *Pipeline) serveV1(w http.ResponseWriter, r *http.Request) {
	// The terms of use with every response. The JSON welcome frame repeats them; an MQTT session
	// has no equivalent frame, so the header is the only place it can receive them.
	w.Header().Set("Link", "<"+termsURL+`>; rel="terms-of-service"`)
	// Not an upgrade: same URL, same claims and caps, one-way over SSE. This test only routes; the real
	// handshake validation is websocket.Accept's, which answers a malformed one with 400. Requiring GET is
	// what stops a POST from opening an unbounded stream.
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		if r.Method != http.MethodGet {
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		p.serveV1SSE(w, r)
		return
	}
	// Anonymous sockets may subscribe (the viewer), never publish. A supplied token must verify, and its
	// claims (cidr, conns, bbox) bind the socket whatever its role; publishing needs a publish role.
	probe := p.isProbe(requestToken(r))
	cl, claimsErr := p.socketClaims(r)
	// An MQTT socket without a request token identifies itself in CONNECT, after the upgrade, so its
	// connect limit is applied there, keyed by token like everyone else's. Until then it is an unidentified
	// socket waiting up to the CONNECT deadline, so a looser address-keyed ceiling bounds those.
	connectChecked := cl != nil || !offersMQTT(r)
	if !connectChecked {
		// Not held or struck: the address is all that is known, and the feeder tokens that CONNECT
		// names are not held by an address penalty. serveMQTT checks once CONNECT names the token.
		if p.limited(w, mqttAdmitLimit, limitKey(r), banWho{}) {
			return
		}
	} else if p.connectLimited(w, cl, r) {
		return
	}
	c, err := websocket.Accept(w, r, v1Opts)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(256 << 10)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go p.pingLoop(ctx, c, cancel)
	if c.Subprotocol() == "mqtt" {
		p.serveMQTT(ctx, c, r, cl, claimsErr)
		return
	}

	if err := claimsErr; err != nil {
		wsWriteJSON(ctx, c, map[string]string{"type": "error", "error": err.Error()})
		c.Close(websocket.StatusPolicyViolation, err.Error())
		return
	}
	cl = p.orAnonymous(cl, r)
	ip := clientIP(r)
	// The stream starts on the token's own allowance, and each subscription may move it to the first of the
	// token's allowances that admits that subscription (streamSlot.take).
	slot, msg := openIdle(cl, ip)
	if msg != "" {
		wsWriteJSON(ctx, c, map[string]string{"type": "error", "error": msg})
		return
	}
	p.watchAccess(ctx, cancel, slot.claims)
	// The exit release runs before cancel()/CloseNow() (defer LIFO), so the reader can be mid-register;
	// the slot refuses a take once released, and slotMu keeps the metric's swap and release exactly-once.
	untrack := p.streams.open("v1", slot.claims())
	var slotMu sync.Mutex
	closed := false

	// A JSON socket can publish without subscribing, and it can unsubscribe without disconnecting. Count
	// compression only while it has an accepted outbound subscription, like the fan-out cost this measures.
	compressed := websocketCompressed(w)
	var compressionMu sync.Mutex
	var untrackCompression func()
	compressionClosed := false
	trackCompression := func(active bool) {
		compressionMu.Lock()
		defer compressionMu.Unlock()
		if compressionClosed {
			return
		}
		if active && untrackCompression == nil && !probe {
			untrackCompression = p.streams.openWebSocket("v1", compressed)
		} else if !active && untrackCompression != nil {
			untrackCompression()
			untrackCompression = nil
		}
	}
	defer func() {
		compressionMu.Lock()
		compressionClosed = true
		if untrackCompression != nil {
			untrackCompression()
		}
		compressionMu.Unlock()
	}()
	var sub *subscriber
	defer func() {
		slotMu.Lock()
		closed = true
		if sub != nil {
			p.noteSlow(sub, "v1", slot.claims(), r)
		}
		slot.release()
		untrack()
		slotMu.Unlock()
	}()
	canPublish := cl.may("publish")
	var lastWelcome []byte // touched only by the reader goroutine and before it starts
	sendWelcome := func() error {
		w := welcomeFor(slot.claims(), canPublish, true)
		lastWelcome, _ = json.Marshal(w)
		return wsWriteJSON(ctx, c, w)
	}
	// welcomeChanged is whether the welcome differs from the last one sent, as it does when the token's own
	// allowance changed; moving between allowances alone changes nothing in it.
	welcomeChanged := func() bool {
		b, _ := json.Marshal(welcomeFor(slot.claims(), canPublish, true))
		return !bytes.Equal(b, lastWelcome)
	}
	if sendWelcome() != nil {
		return
	}
	var pace atomic.Pointer[pacer] // pointer, not value: the reader swaps it while the writer paces
	pace.Store(&pacer{n: slot.claims().Rate})
	// moved follows the stream onto the allowance take moved it to; false when the handler has exited.
	moved := func() bool {
		slotMu.Lock()
		defer slotMu.Unlock()
		if closed {
			return false
		}
		untrack()
		untrack = p.streams.open("v1", slot.claims())
		pace.Store(&pacer{n: slot.claims().Rate})
		return true
	}
	var subscription atomic.Pointer[v1Sub] // nil = not subscribed
	// Register with the fan-out before frames are read: an event broadcast between a snapshot replay
	// and a later registration would be in neither.
	sub = p.subscribe()
	sub.opened(cl)
	defer p.unsubscribe(sub)
	go func() {
		defer cancel()
		client := clientProduct(r.Header.Get("User-Agent"))
		accessLog := subscriptionLog{p: p, r: r}
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var f v1Frame
			if err := json.Unmarshal(data, &f); err != nil {
				wsWriteJSON(ctx, c, map[string]string{"type": "error", "error": "bad frame"})
				continue
			}
			switch f.Type {
			case "subscribe":
				if f.ENI != nil { // present at all, even [] or null: ignoring it would give a key with no area limit the whole feed
					wsWriteJSON(ctx, c, map[string]string{"type": "error", "error": errENINotStreamFilter})
					continue
				}
				b := f.BBox
				everything := len(b) == 0 && len(f.MMSI) == 0 && len(f.IMO) == 0
				if f.IMO != nil && len(f.IMO) == 0 { // as an empty imo= is refused: an empty list would widen to everything
					wsWriteJSON(ctx, c, map[string]string{"type": "error", "error": "imo needs at least one IMO number"})
					continue
				}
				if len(f.IMO) > 0 {
					f.IMO = slices.Compact(slices.Sorted(slices.Values(f.IMO))) // a repeated IMO counts once, as on SSE
				}
				cl = p.allowancesNow(cl, ip) // a plan bought, changed, or ended since the socket opened counts
				admits := func(o *Claims) string {
					denied := (everything && o.Area != 0) || (len(b) > 0 && !o.allowsArea(b))
					for _, x := range b {
						if !o.allowsBox(x) {
							denied = true
						}
					}
					if denied {
						return "bbox not allowed for this key"
					}
					if len(f.IMO) > 0 {
						if err := imoGate(o); err != nil {
							return err.Error()
						}
					}
					if !o.allowsMMSIs(len(f.MMSI) + len(f.IMO)) {
						return tooManyVessels(len(f.IMO), 0)
					}
					return ""
				}
				if _, msg := choose(cl, admits); msg != "" { // refused before the IMOs are checked, as it always was
					wsWriteJSON(ctx, c, map[string]string{"type": "error", "error": msg})
					continue
				}
				if msg := checkIMOs(f.IMO); len(f.IMO) > 0 && msg != "" {
					wsWriteJSON(ctx, c, map[string]string{"type": "error", "error": msg})
					continue
				}
				s := &v1Sub{boxes: b, everything: everything}
				if f.Own != nil && !*f.Own { // a node already has what its own stations heard
					s.own, s.ownRelayed = stationSource(cl.Sub), peerSource+":"+cl.Sub
				}
				if len(f.MMSI) > 0 {
					s.mmsi = map[uint32]bool{}
					for _, m := range f.MMSI {
						s.mmsi[m] = true
					}
				}
				if err := p.followIMOs(s, f.IMO); err != nil {
					msg := "vessel record unavailable"
					if errors.Is(err, errTooManyTerms) {
						msg = err.Error()
					} else {
						log.Printf("store: %v", err)
					}
					wsWriteJSON(ctx, c, map[string]string{"type": "error", "error": msg})
					continue
				}
				// Moved only once the subscription is known to work, so a refused one leaves the stream where it was.
				changed, msg, _ := slot.take(cl, admits)
				if msg != "" {
					wsWriteJSON(ctx, c, map[string]string{"type": "error", "error": msg})
					continue
				}
				if changed {
					if !moved() {
						return
					}
					if welcomeChanged() && sendWelcome() != nil { // the client hears its limits again
						return
					}
				}
				subscription.Store(s)
				trackCompression(true)
				accessLog.accepted(cl, http.StatusSwitchingProtocols, f.BBox, f.MMSI, f.IMO)
				if f.Snapshot { // replay after storing the live sub: a duplicate is possible, a gap is not
					for _, ev := range p.snapshotEvents(s) { // unpaced; bounded by the area claim like /v1/vessels
						if s.own != "" && (ev.Source == s.own || ev.Source == s.ownRelayed) {
							continue
						}
						if wsWrite(ctx, c, ev.renderV1JSON()) != nil {
							return
						}
					}
				}
			case "unsubscribe":
				subscription.Store(nil)
				trackCompression(false)
			case "publish":
				if !canPublish {
					msg := "publish requires a token"
					if cl.Role == "partner" {
						msg = errReadOnlyToken.msg
					} else if cl.Role != "anonymous" {
						msg = fmt.Sprintf("role %s may not publish", cl.Role)
					}
					wsWriteJSON(ctx, c, map[string]string{"type": "error", "error": msg})
					continue
				}
				now := time.Now()
				src := stationSource(cl.Sub)
				n, undecoded, fed := 0, 0, false
				for _, line := range f.NMEA {
					if n >= maxPublishFrame || (cl.Role != "peer" && !publishLimit.allow(cl.Sub)) { // a peer carries a whole network
						p.refuse("publish", tierOf(cl))
						break
					}
					taken, bad := p.Ingest(Reception{Source: src, Station: src, RecvTime: now, Body: line, Buffered: f.Replay, Published: true, Stations: cl.Role == "peer"})
					if !taken { // shutting down: left out of n, so a publisher that reads n keeps it
						break
					}
					if bad {
						undecoded++
					}
					n++
					fed = fed || strings.TrimSpace(line) != ""
				}
				if fed { // every frame, so a station another client fed meanwhile shows this one again
					p.names.noteFeed(src, "ws", client)
				}
				wsWriteJSON(ctx, c, map[string]any{"type": "ack", "n": n, "undecoded": undecoded})
			case "register":
				// In-band twin of POST /v1/keys, for clients that can't POST (sandboxed plugins). Mints a
				// personal token and upgrades this connection in place, so no reconnect is needed.
				errf := func(msg string) { wsWriteJSON(ctx, c, map[string]string{"type": "error", "error": msg}) }
				if cl.Role != "anonymous" && !(noAuth && cl.Sub == "anon") { // the INSECURE_NO_AUTH admin socket may still register (local dev)
					errf("already registered")
					continue
				}
				mreq := mintRequest{Pubkey: f.Pubkey, Alg: f.Alg, TTL: f.TTL, BindIP: f.BindIP, Name: f.Name, VesselName: f.VesselName, TS: f.TS, Sig: f.Sig}
				if wait, key := p.mintHeld(ip, mreq); wait > 0 { // before the mint limit, so a held frame is not counted there
					errf(p.mintHeldError(key, wait).msg)
					continue
				}
				if !keysLimit.allow(addrKey(ip)) { // before the mint, so spammed frames don't pay key derivation
					p.refuse("keys", "anonymous")
					p.bans.refused(whoAt(ip, nil), keysLimit, keysLimit.max, true)
					errf("rate limited")
					continue
				}
				tok, nc, nameErr, err := p.mintPersonal(ip, mintedBy(r), mreq)
				if err != nil {
					errf(err.Error())
					continue
				}
				ncl := p.effective(&nc, ip) // an already-feeding bound station earns the feeder tier now, as a reconnect would
				// Only the token's slot moves; the address's is kept, since the upgrade adds no stream.
				if _, msg := slot.takeIdle(ncl); msg != "" { // keep the anonymous claims and slot
					if msg == "stream closed" { // the handler exited and released while we were minting
						return
					}
					errf(msg)
					continue
				}
				if !moved() {
					return
				}
				p.watchAccess(ctx, cancel, slot.claims) // an anonymous socket was not watched
				cl, canPublish = ncl, ncl.may("publish")
				sub.opened(cl)
				key := map[string]any{"type": "key", "token": tok, "claims": nc, "signed": true} // as on /v1/keys
				if nameErr != "" {
					key["name_error"] = nameErr
				}
				wsWriteJSON(ctx, c, key)
				if sendWelcome() != nil {
					return
				}
			default:
				wsWriteJSON(ctx, c, map[string]string{"type": "error", "error": "unknown type"})
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			c.Close(websocket.StatusNormalClosure, "")
			return
		case ev := <-sub.ch:
			if sub.overflow.Load() {
				c.Close(websocket.StatusPolicyViolation, "client too slow")
				return
			}
			sp := subscription.Load()
			if sp == nil || !sp.match(ev) {
				continue
			}
			if !pace.Load().allow(time.Now()) {
				p.stats.thinned.Add(1)
				continue
			}
			b := ev.renderV1JSON()
			if wsWrite(ctx, c, b) != nil {
				return
			}
			p.fanout.v1.add(len(b))
		}
	}
}

func init() { log.SetFlags(log.LstdFlags | log.Lmicroseconds) }

// v1Sub is one socket's subscription: everything, a set of boxes, a set of MMSIs, or boxes OR MMSIs.
type v1Sub struct {
	everything bool
	boxes      []bbox
	mmsi       map[uint32]bool
	// what a query string asked for, for the access log: mmsi also holds the vessels its IMOs resolved to
	askedMMSI, askedIMO []uint32
	// imo counts the vessels followed for each IMO asked for, and joined holds the ones that reported it after
	// the subscription was made. Only the goroutine calling match may touch either.
	imo    map[uint32]int
	joined map[uint32]bool
	cut    bool   // maxMMSIsPerIMO left out vessels reporting an IMO asked for
	own    string // the subscriber's own station source, left out; "" when the subscription asks for its own
	// ownRelayed: the UDP senders the subscriber relayed as a node, peer:<sub>, left out with own
	ownRelayed string
}

func (s *v1Sub) match(ev *Event) bool {
	// A test report reaches only its own account (echoTest), so leaving out the sender's own would hide it from all.
	if s.own != "" && ev.MMSI != testMMSI && (ev.Source == s.own || ev.Source == s.ownRelayed) {
		return false
	}
	if s.everything || s.mmsi[ev.MMSI] || s.joined[ev.MMSI] || s.joins(ev) {
		return true
	}
	if ev.HasPos {
		for _, b := range s.boxes {
			if b.contains(ev.Lat, ev.Lon) {
				return true
			}
		}
	}
	return false
}

// joins follows the vessel a static report comes from when it names a followed IMO, up to maxMMSIsPerIMO for
// each, so a vessel first heard after the subscription is followed from its first message 5.
func (s *v1Sub) joins(ev *Event) bool {
	if s.imo == nil {
		return false
	}
	sd, ok := ev.Packet.(ais.ShipStaticData)
	if !ok || ev.MMSI == testMMSI { // a test report must not take a vessel's place in the count
		return false
	}
	n, ok := s.imo[sd.ImoNumber]
	if !ok || n >= maxMMSIsPerIMO {
		return false
	}
	s.imo[sd.ImoNumber] = n + 1
	if s.joined == nil {
		s.joined = map[uint32]bool{}
	}
	s.joined[ev.MMSI] = true
	return true
}

// renderV1JSON is the event's /v1 frame, marshaled once per event on first use; every subscriber then
// sends the same bytes.
func (ev *Event) renderV1JSON() []byte {
	ev.v1Once.Do(func() { ev.v1, _ = json.Marshal(renderV1(ev)) })
	return ev.v1
}

func renderV1(ev *Event) v1Event {
	out := v1Event{Type: "event", ID: ev.ID, Time: ev.Time.UTC(), Source: ev.Source, License: licenseOf(ev.Source), Attribution: attributionOf(ev.Source),
		Station: ev.Station, Channel: channelString(ev.Channel), NMEA: ev.Sentences, MMSI: ev.MMSI, MsgType: ev.Type, Message: ev.Packet, Synthesized: ev.Synthesized}
	if ev.HasPos {
		out.Lat, out.Lon = &ev.Lat, &ev.Lon
		if !ev.PosAt.Equal(ev.Time) {
			at := ev.PosAt.UTC()
			out.PositionAt = &at
		}
	}
	return out
}

func channelString(c byte) string {
	if c == 0 {
		return ""
	}
	return string(c)
}

// ---- /v1/stream over Server-Sent Events: the same feed for clients without a WebSocket ----

// welcomeFor builds the connection's welcome frame. Shared by both transports so the advertised limits
// cannot drift from the ones actually enforced. canPublish is a property of the transport as well as the
// token: SSE has no channel to publish on, so it advertises false however capable the token is.
// canMove is whether a subscribe frame can move the stream to another allowance, which only the socket can.
// On such a stream the limits are always the token's own allowance, so a client that does not read allowances
// never asks for more than its own; the shared allowances are listed in allowances.
func welcomeFor(cl *Claims, canPublish, canMove bool) v1Welcome {
	opts := cl.choices()
	if canMove {
		cl = cl.ownAllowance()
	}
	lim := v1Limits{Conns: cl.Conns, Rate: cl.Rate, Area: cl.Area, MMSIs: cl.MMSIs, BBox: cl.BBox,
		Publish: canPublish, ConnectsPerMin: wsConnectLimit.max}
	if cl.Role == "anonymous" {
		lim.ConnectsPerMin = anonConnectLimit.max
	}
	if canPublish {
		lim.PublishPerMin, lim.PublishFrame = publishLimit.max, maxPublishFrame
		if cl.Role == "peer" { // a peer carries a whole network
			lim.PublishPerMin = 0
		}
	}
	w := v1Welcome{Type: "welcome", Sub: cl.Sub, Role: cl.Role, Feeder: cl.Feeder, Terms: termsURL, Limits: lim}
	if canMove && len(opts) > 1 {
		for _, o := range opts {
			name := o.Allowance
			if name == "" {
				name = "own"
			}
			w.Allowances = append(w.Allowances, v1Allowance{Allowance: name, Conns: o.Conns, Rate: o.Rate, Area: o.Area, MMSIs: o.MMSIs})
		}
	}
	return w
}

// errENINotStreamFilter is the refusal of an eni on a stream, over SSE or a WebSocket subscribe frame.
const errENINotStreamFilter = "eni is not a stream filter; look vessels up on /v1/vessels"

// parseSSESub builds the fixed subscription from the query string of /v1/stream over SSE. Malformed input is
// refused rather than dropped: on a connection held open for hours a typo'd mmsi is indistinguishable from a
// subscription that legitimately never matches. An eni is refused for the same reason, since dropping it would give
// a key with no area limit the whole feed: ENI lookup is a list query on /v1/vessels, and the stream does not
// follow by ENI.
func (p *Pipeline) parseSSESub(r *http.Request, cl *Claims) (*v1Sub, int, string) {
	vals := r.URL.Query()
	if _, ok := vals["eni"]; ok {
		return nil, http.StatusBadRequest, errENINotStreamFilter
	}
	return p.parseSub(vals, cl, true)
}

// tooManyVessels is the refusal for a list of MMSIs, IMOs, and ENIs past the key's cap, which counts them all.
func tooManyVessels(imos, enis int) string {
	if enis > 0 {
		return "too many mmsi, imo, and eni for this key"
	}
	if imos > 0 {
		return "too many mmsi and imo for this key"
	}
	return "too many mmsi for this key"
}

// parseSub reads bbox, mmsi, imo, and eni from a query string, checks them against the claims, and resolves the
// IMOs and ENIs into the MMSIs followed. needFilter refuses a request with none from a key with an area limit; a search,
// capped by its own row limit, passes false. A refusal comes with its HTTP status.
func (p *Pipeline) parseSub(vals url.Values, cl *Claims, needFilter bool) (*v1Sub, int, string) {
	bad := func(msg string) (*v1Sub, int, string) { return nil, http.StatusBadRequest, msg }
	s := &v1Sub{}
	for _, q := range vals["bbox"] {
		var v [4]float64
		if n, _ := fmt.Sscanf(q, "%f,%f,%f,%f", &v[0], &v[1], &v[2], &v[3]); n != 4 {
			return bad("bbox=minLat,minLon,maxLat,maxLon")
		}
		// Corners are normalised, as /v0 normalises them: an inverted box has negative area and would
		// otherwise subtract from the total the area claim is checked against.
		b := bbox{min(v[0], v[2]), min(v[1], v[3]), max(v[0], v[2]), max(v[1], v[3])}
		if !(b[0] >= -90 && b[2] <= 90 && b[1] >= -180 && b[3] <= 180) { // negated so NaN, which fails every comparison, is refused
			return bad("bbox out of range")
		}
		if !cl.allowsBox(b) {
			return bad("bbox not allowed for this key")
		}
		s.boxes = append(s.boxes, b)
	}
	if q := vals.Get("mmsi"); q != "" {
		s.mmsi = map[uint32]bool{}
		for _, f := range strings.Split(q, ",") {
			n, err := strconv.ParseUint(strings.TrimSpace(f), 10, 32)
			if err != nil {
				return bad("mmsi=<mmsi>,<mmsi>,...")
			}
			s.mmsi[uint32(n)] = true
		}
	}
	var imos []uint32
	for _, q := range vals["imo"] { // every value, and an empty one refused: a dropped imo would widen the answer
		ids, msg := parseIMOs(q)
		if msg != "" {
			return bad(msg)
		}
		imos = append(imos, ids...)
	}
	if len(imos) > 0 {
		if err := imoGate(cl); err != nil {
			return nil, http.StatusForbidden, err.Error()
		}
		slices.Sort(imos)
		imos = slices.Compact(imos) // a repeated IMO counts once, as a repeated MMSI does
	}
	var enis []string
	for _, q := range vals["eni"] { // as imo is read: every value, and an empty one refused
		ids, msg := parseENIs(q)
		if msg != "" {
			return bad(msg)
		}
		enis = append(enis, ids...)
	}
	slices.Sort(enis)
	enis = slices.Compact(enis)
	s.everything = len(s.boxes) == 0 && len(s.mmsi) == 0 && len(imos) == 0 && len(enis) == 0
	if s.everything && cl.Area != 0 && needFilter {
		return bad("bbox or mmsi required for this key")
	}
	if !cl.allowsArea(s.boxes) {
		return bad("bbox not allowed for this key")
	}
	if !cl.allowsMMSIs(len(s.mmsi) + len(imos) + len(enis)) {
		return bad(tooManyVessels(len(imos), len(enis)))
	}
	s.askedMMSI, s.askedIMO = slices.Collect(maps.Keys(s.mmsi)), imos
	err := p.followIMOs(s, imos)
	if err == nil {
		err = p.followENIs(s, enis)
	}
	if err != nil {
		if errors.Is(err, errTooManyTerms) {
			return bad(err.Error())
		}
		log.Printf("store: %v", err)
		return nil, http.StatusInternalServerError, "vessel record unavailable"
	}
	return s, 0, ""
}

// serveV1SSE streams the same events as the socket to a plain GET. The subscription is fixed at connect time
// from the query string, since SSE gives the client no channel to change it on.
func (p *Pipeline) serveV1SSE(w http.ResponseWriter, r *http.Request) {
	cl, claimsErr := p.socketClaims(r)
	if p.connectLimited(w, cl, r) {
		return
	}
	if claimsErr != nil {
		http.Error(w, claimsErr.Error(), http.StatusUnauthorized)
		return
	}
	cl = p.orAnonymous(cl, r)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	// Each allowance is checked before its slot is taken, so a rejected request is cheap. The stream takes
	// the first of the token's allowances that admits the subscription and has a stream free.
	var s *v1Sub
	status := 0
	slot, msg, full := openStream(cl, clientIP(r), func(o *Claims) string {
		sub, st, m := p.parseSSESub(r, o)
		if m != "" && status == 0 {
			status = st
		}
		s = sub
		return m
	})
	if msg != "" {
		if full {
			status = http.StatusTooManyRequests
		}
		http.Error(w, msg, status)
		return
	}
	defer slot.release()
	cl = slot.claims()
	p.watchAccess(ctx, cancel, fixedClaims(cl))
	defer p.streams.open("sse", cl)()
	(&subscriptionLog{p: p, r: r}).accepted(cl, http.StatusOK, s.boxes, s.askedMMSI, s.askedIMO)

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Access-Control-Allow-Origin", "*")
	rc := http.NewResponseController(w)
	// Every write is deadlined. A client that stops reading fills its socket buffer, and an undeadlined
	// write to it never returns: the handler would never see overflow, never fire a keepalive, and never
	// run the releases above. The deadline turns that into a write error, which unwinds the handler.
	write := func(prefix string, b []byte) error {
		rc.SetWriteDeadline(time.Now().Add(time.Duration(writeTimeout.Load()))) // ErrNotSupported only off a real conn
		if _, err := fmt.Fprintf(w, "%s%s\n\n", prefix, b); err != nil {
			return err
		}
		return rc.Flush()
	}
	// One data: line per frame is always valid here — JSON escapes the newlines that would need more.
	send := func(v any) error {
		b, _ := json.Marshal(v)
		return write("data: ", b)
	}

	// Subscribed before the snapshot replay, as on the socket: an event broadcast between the replay and a
	// later registration would be in neither.
	fan := p.subscribe()
	fan.opened(cl)
	defer p.unsubscribe(fan)
	defer p.noteSlow(fan, "sse", cl, r)
	if send(welcomeFor(cl, false, false)) != nil {
		return
	}
	var snap []*Event
	if r.URL.Query().Get("snapshot") == "1" {
		snap = p.snapshotEvents(s)
	}

	pace := pacer{n: cl.Rate}
	keep := time.NewTicker(time.Duration(pingEvery.Load()))
	defer keep.Stop()
	// deliver sends one event from the fan-out; false ends the handler.
	deliver := func(ev *Event) bool {
		if fan.overflow.Load() {
			send(map[string]string{"type": "error", "error": "client too slow"}) // the socket's close 1008
			return false
		}
		if !s.match(ev) {
			return true
		}
		if !pace.allow(time.Now()) {
			p.stats.thinned.Add(1)
			return true
		}
		b := ev.renderV1JSON()
		if write("data: ", b) != nil {
			return false
		}
		p.fanout.sse.add(len(b))
		return true
	}
	for {
		if len(snap) > 0 {
			// Live events take priority over the replay. The fan-out buffer fills at the global event
			// rate rather than this subscription's, so a replay written as one uninterrupted burst
			// overflows a queue nobody is draining and disconnects the client that asked for it. The
			// socket avoids this by replaying on its reader goroutine while the writer drains; SSE
			// writes from one goroutine, so the two interleave here instead.
			select {
			case <-ctx.Done():
				return
			case ev := <-fan.ch:
				if !deliver(ev) {
					return
				}
			default:
				if write("data: ", snap[0].renderV1JSON()) != nil { // unpaced, like the socket's snapshot frame
					return
				}
				snap = snap[1:]
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-keep.C:
			if write(":", nil) != nil { // comment frame: keeps idle proxies from closing the stream
				return
			}
		case ev := <-fan.ch:
			if !deliver(ev) {
				return
			}
		}
	}
}
