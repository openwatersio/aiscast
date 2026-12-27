package main

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// /v1/nmea: the deduplicated stream as NMEA text, for feeders who want raw sentences back (AIS-catcher,
// OpenCPN, a Signal K input). One WebSocket text frame per message, sentences joined by "\r\n", each prefixed
// with a TAG block carrying the source (`s:`), the canonical time (`c:`), and the license tag (`t:`). Own-ship
// sentences go out as VDM, since the vessel is someone else's own ship, not the consumer's (see ownShipToVDM).
// Feeder tier or above: a feeder, peer, partner, or admin token, or a connection from a network that feeds by
// UDP (see effective); bbox via ?bbox=minLat,minLon,maxLat,maxLon (repeatable).

// nmeaRoles: reciprocity. Feeders get the raw feed back, personal and anonymous callers only once they earn the tier.
func (p *Pipeline) serveNMEA(w http.ResponseWriter, r *http.Request) {
	cl, err := p.socketClaims(r)
	if p.connectLimited(w, cl, r) {
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	cl = p.orAnonymous(cl, r)
	var boxes []bbox
	badBox := false
	for _, q := range r.URL.Query()["bbox"] {
		var b bbox
		if n, _ := fmt.Sscanf(q, "%f,%f,%f,%f", &b[0], &b[1], &b[2], &b[3]); n != 4 || slices.ContainsFunc(b[:], func(v float64) bool { return math.IsNaN(v) || math.IsInf(v, 0) }) {
			badBox = true
		}
		boxes = append(boxes, b)
	}
	const (
		badBoxMsg = "bbox=minLat,minLon,maxLat,maxLon (inside your token's bbox)"
		rawMsg    = "the feeder tier is required: a feeder, peer, partner, or admin token, an account's feeder or plan limits, or feed from this network (see docs/limits.md)"
	)
	// The stream takes the first of the token's allowances that admits it whole and has a stream free.
	admits := func(o *Claims) string {
		if !o.mayRaw() {
			return rawMsg
		}
		if badBox {
			return badBoxMsg
		}
		for _, b := range boxes {
			if !o.allowsBox(b) {
				return badBoxMsg
			}
		}
		if o.Area < 0 {
			return "this token may only follow vessels by MMSI; /v1/nmea is not available to it"
		}
		if !o.allowsArea(boxes) || (len(boxes) == 0 && o.Area > 0) {
			return "bbox required, and its total area must fit your token's area cap"
		}
		return ""
	}
	slot, msg, full := openStream(cl, clientIP(r), admits)
	switch {
	case full:
		http.Error(w, msg, http.StatusTooManyRequests)
		return
	case msg == rawMsg:
		http.Error(w, msg, http.StatusUnauthorized)
		return
	case msg != "":
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	defer slot.release()
	cl = slot.claims()
	defer p.streams.open("nmea", cl)()

	c, err := websocket.Accept(w, r, wsOpts)
	if err != nil {
		return
	}
	defer c.CloseNow()
	defer p.streams.openWebSocket("nmea", websocketCompressed(w))()
	(&subscriptionLog{p: p, r: r}).accepted(cl, http.StatusSwitchingProtocols, boxes, nil, nil)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	p.watchAccess(ctx, cancel, fixedClaims(cl))
	go p.pingLoop(ctx, c, cancel)
	go func() { // drain client frames (pings, closes); nothing is expected
		defer cancel()
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	}()
	sub := p.subscribe()
	sub.opened(cl)
	defer p.unsubscribe(sub)
	defer p.noteSlow(sub, "nmea", cl, r)
	pace := pacer{n: cl.Rate}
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
			if len(boxes) > 0 {
				hit := false
				for _, b := range boxes {
					if ev.HasPos && b.contains(ev.Lat, ev.Lon) {
						hit = true
						break
					}
				}
				if !hit {
					continue
				}
			}
			if !pace.allow(time.Now()) {
				p.stats.thinned.Add(1)
				continue
			}
			b := ev.renderNMEA()
			if wsWrite(ctx, c, b) != nil {
				return
			}
			p.fanout.nmea.add(len(b))
		}
	}
}

// ownShipToVDM rewrites an own-ship VDO sentence to VDM. The payload bits are identical between the two, but
// VDO means "this is the receiver's own vessel", so a consumer that honours the convention binds a re-broadcast
// contributor's VDO to itself: OpenCPN assigns it to the global own-ship position and drops the vessel from the
// target list and from CPA. Only the talker's last letter and the checksum change ('O'^'M' is 0x02).
//
// This is the raw feed's own rendering, not a change to the event: /v1/stream carries the sentence as it
// arrived, beside the `synthesized` flag and the station. That pairing is what a peer republishing those
// sentences needs, since ingest reconstructs `synthesized` from VDO plus the `s:self` tag (see Pipeline.ingest).
func ownShipToVDM(s string) string {
	i := strings.LastIndexAny(s, "!$")
	if i < 0 || len(s) < i+7 || s[i+3:i+6] != "VDO" || s[i+6] != ',' {
		return s
	}
	b := []byte(s)
	b[i+5] = 'M'
	if j := strings.LastIndexByte(s, '*'); j > i && len(s) >= j+3 {
		var cs byte
		for k := i + 1; k < j; k++ {
			cs ^= b[k]
		}
		const hexDigits = "0123456789ABCDEF"
		b[j+1], b[j+2] = hexDigits[cs>>4], hexDigits[cs&0xf]
	}
	return string(b)
}

// renderNMEA is the event's /v1/nmea frame, rendered once per event on first use; every subscriber then
// sends the same bytes.
func (ev *Event) renderNMEA() []byte {
	ev.nmeaOnce.Do(func() { ev.nmea = []byte(ev.nmeaText()) })
	return ev.nmea
}

// nmeaText renders the event's sentences with our TAG block; an incoming TAG block is replaced, the sentence kept.
func (ev *Event) nmeaText() string {
	lic := licenseOf(ev.Source)
	var sb strings.Builder
	for _, s := range ev.Sentences {
		if i := strings.LastIndexAny(s, "!$"); i > 0 {
			s = s[i:]
		}
		s = ownShipToVDM(s)
		sb.WriteString(tagBlock(map[byte]string{'s': tagSafe(ev.Station), 'c': fmt.Sprint(ev.Time.Unix()), 't': lic}))
		sb.WriteString(s)
		sb.WriteString("\r\n")
	}
	return sb.String()
}

var tagSeq atomic.Int64

// tagBlock builds a NMEA 4.10 TAG block with its checksum: \s:...,c:...,t:...*hh\
func tagBlock(fields map[byte]string) string {
	parts := []string{}
	for _, k := range []byte{'s', 'c', 't'} {
		if v := fields[k]; v != "" {
			parts = append(parts, string(k)+":"+v)
		}
	}
	body := strings.Join(parts, ",")
	var cs byte
	for i := 0; i < len(body); i++ {
		cs ^= body[i]
	}
	return fmt.Sprintf("\\%s*%02X\\", body, cs)
}

// tagSafe keeps a station id inside TAG-block rules: no commas, backslashes, asterisks; at most 15 chars.
func tagSafe(s string) string {
	r := strings.NewReplacer(",", "_", "\\", "_", "*", "_", ":", "_").Replace(s)
	if len(r) > 15 {
		r = r[len(r)-15:]
	}
	return r
}
