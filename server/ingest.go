package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

const maxBody = 1 << 20

// noAuth (INSECURE_NO_AUTH=1) turns authentication off: a caller with no token, or with one that does not verify,
// is an admin, and any feeder id and v0 API key is accepted. A token that verifies keeps its own role and restrictions. Local development only; never set it on a public host.
var noAuth = os.Getenv("INSECURE_NO_AUTH") == "1"

// anonymousAccess (ANONYMOUS_ACCESS: on when unset or "on", off when "off") is whether a request with no token
// gets the anonymous tier. Off, it is refused, for a server whose data may go only to the clients its operator
// gave a token: one that pulls a source its terms keep to the operator's own product.
var anonymousAccess, anonymousAccessErr = parseAnonymousAccess(os.LookupEnv("ANONYMOUS_ACCESS"))

// parseAnonymousAccess reads ANONYMOUS_ACCESS, as os.LookupEnv gives it. Any value but "on" or "off" is an error
// and counts as off, so neither a misspelled "off" nor a line left empty leaves the server open; main refuses to
// start on the error.
func parseAnonymousAccess(s string, set bool) (bool, error) {
	switch {
	case !set, s == "on":
		return true, nil
	case s == "off":
		return false, nil
	}
	return false, fmt.Errorf("ANONYMOUS_ACCESS=%q: want on or off", s)
}

// accessConflict is why the access settings as read cannot run: an unreadable ANONYMOUS_ACCESS, or anonymous
// access turned off on a server that INSECURE_NO_AUTH opens to everyone.
func accessConflict() error {
	if anonymousAccessErr != nil {
		return anonymousAccessErr
	}
	if !anonymousAccess && noAuth {
		return errors.New("ANONYMOUS_ACCESS=off with INSECURE_NO_AUTH=1: the second admits every caller as an admin")
	}
	return nil
}

// jsonaiscatcher is AIS-catcher's -H envelope; only the fields we use.
type jsonaiscatcher struct {
	Msgs     []catcherMessage `json:"msgs"`
	Receiver json.RawMessage  `json:"receiver,omitempty"` // read by receiverDescription, so its shape cannot refuse a post
}

// receiverDescription is the description in an envelope's receiver block, the software and its version as
// "AIS-catcher v0.71", or "" when the block is absent or shaped otherwise.
func receiverDescription(raw json.RawMessage) string {
	var r struct {
		Description string `json:"description"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return ""
	}
	return r.Description
}

// serveReceive accepts AIS-catcher HTTP output (jsonaiscatcher JSON, or plain NMEA lines), optionally gzip'd.
func (p *Pipeline) serveReceive(w http.ResponseWriter, r *http.Request) {
	// Terms with every response: a repeat sender who keeps posting after receiving them accepts the agreement.
	w.Header().Set("Link", "<"+agreementURL+`>; rel="terms-of-service"`)
	if preflight(w, r, corsHeaders) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	c, err := p.authorize(r, "publish")
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	id := c.Sub
	if p.limited(w, receiveLimit, id, banWho{}) { // ingest, like UDP and publish, is never struck: a feeder past its limit loses posts
		return
	}
	var rd io.Reader = http.MaxBytesReader(w, r.Body, maxBody)
	if r.Header.Get("Content-Encoding") == "gzip" {
		gz, err := gzip.NewReader(rd)
		if err != nil {
			http.Error(w, "bad gzip", http.StatusBadRequest)
			return
		}
		rd = io.LimitReader(gz, maxBody+1) // bound the decompressed size too
	}
	body, err := io.ReadAll(rd)
	if err != nil || len(body) > maxBody {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	now := time.Now()
	src := stationSource(id)
	lines := 0 // sentences handed to ingest: a post with none says nothing about how the station feeds
	client := clientProduct(r.Header.Get("User-Agent"))
	if bytes.HasPrefix(bytes.TrimSpace(body), []byte("{")) {
		n, receiver, ok := p.ingestCatcherLines(src, body, now)
		if !ok {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		lines = n
		if client == "" { // AIS-catcher sends no User-Agent and names itself in the envelope
			client = receiverProduct(receiver)
		}
	} else {
		sc := bufio.NewScanner(bytes.NewReader(body))
		for sc.Scan() {
			p.Ingest(Reception{Source: src, Station: src, RecvTime: now, Body: sc.Text()})
			if strings.TrimSpace(sc.Text()) != "" {
				lines++
			}
		}
	}
	if lines > 0 {
		p.names.noteFeed(src, "http", client)
	}
	w.WriteHeader(http.StatusOK)
}

// stationSource names an authenticated contributor by its token's sub alone. HTTP, MQTT, /v1/stream
// publishes, and the UDP port assigned to one token are one station: the transport is the feeder's business, not a fact about the data.
func stationSource(sub string) string { return "station:" + sub }

// ingestCatcher archives and ingests one jsonaiscatcher envelope; replay feeds archived envelopes back here.
func (p *Pipeline) ingestCatcher(src string, body []byte, now time.Time) bool {
	_, _, ok := p.ingestCatcherLines(src, body, now)
	return ok
}

// ingestCatcherLines is ingestCatcher that also counts the sentences the envelope carried and returns its
// receiver description.
func (p *Pipeline) ingestCatcherLines(src string, body []byte, now time.Time) (lines int, receiver string, ok bool) {
	var env jsonaiscatcher
	if err := json.Unmarshal(body, &env); err != nil {
		return 0, "", false
	}
	return p.ingestCatcherBatch(src, body, now, env)
}

func (p *Pipeline) ingestCatcherBatch(src string, body []byte, now time.Time, env jsonaiscatcher) (lines int, receiver string, ok bool) {
	receiver = receiverDescription(env.Receiver)
	now, ok = p.admit(now)
	if !ok {
		return 0, receiver, true // shutting down: dropped from both archives, never half recorded
	}
	defer p.release()
	if shadowSample("catcher") {
		shadowCheck("catcher", body, catcherKnown) // recursive: per-message fields ride the msgs subtree
	}
	p.arch.write(Reception{Source: src, Station: src, RecvTime: now, Body: string(body)}) // HTTP verbatim, MQTT minimized
	for _, m := range env.Msgs {
		st, _ := time.Parse("20060102150405", m.RxTime)
		observation := m.observation(p)
		for _, line := range m.NMEA {
			p.ingestMeasured(Reception{Source: src, Station: src, RecvTime: now, SourceTime: st, Body: line}, observation)
			if strings.TrimSpace(line) != "" {
				lines++
			}
		}
	}
	return lines, receiver, true
}

// stationSalt keys the UDP station ids and the access log’s client, track owner and vessel hashes. main replaces this random one with
// STATION_SALT, or with the salt kept in a file, so the ids stay the same across restarts.
var stationSalt = func() []byte {
	b := make([]byte, 16)
	rand.Read(b)
	return b
}()

// loadStationSalt reads the salt kept at path, making one on first start.
func loadStationSalt(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		raw := make([]byte, 16)
		rand.Read(raw)
		b = []byte(hex.EncodeToString(raw))
		if err = writeSynced(path+".tmp", b); err == nil {
			err = os.Rename(path+".tmp", path) // whole or absent, as the node key is
		}
	}
	if err != nil {
		return nil, err
	}
	if b = bytes.TrimSpace(b); len(b) < 16 {
		return nil, fmt.Errorf("%s: too short to be a station salt", path)
	}
	return b, nil
}

// udpStation names a UDP sender without exposing its address: station ids appear in public responses.
func udpStation(ip string) string {
	m := hmac.New(sha256.New, stationSalt)
	m.Write([]byte(ip))
	return "udp:" + hex.EncodeToString(m.Sum(nil)[:6])
}

// udpListener is one UDP ingest socket. A forwarder resolves its target name once and sends to that address
// until restarted, so a socket per address, counted apart, is the only way to see which name feeders use.
type udpListener struct {
	label, addr string
	datagrams   atomic.Int64
}

// parseUDPAddrs reads UDP_ADDR: comma-separated `[label=]host:port`. The label defaults to the address and
// is the metric series identity, so it must be unique. A malformed entry is an error rather than a skipped
// listener, because an empty address would bind an ephemeral port and the server would look healthy while
// nothing listens on 10110.
func parseUDPAddrs(s string) ([]*udpListener, error) {
	var ls []*udpListener
	labels := map[string]bool{}
	for _, e := range strings.Split(s, ",") {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		l := &udpListener{label: e, addr: e}
		if i := strings.Index(e, "="); i >= 0 {
			l.label, l.addr = e[:i], e[i+1:]
		}
		if _, _, err := net.SplitHostPort(l.addr); err != nil {
			return nil, fmt.Errorf("UDP_ADDR entry %q: %w", e, err)
		}
		if l.label == "" || labels[l.label] {
			return nil, fmt.Errorf("UDP_ADDR entry %q: label must be non-empty and unique", e)
		}
		labels[l.label] = true
		ls = append(ls, l)
	}
	return ls, nil
}

// listenUDP binds one listener. An IPv6 literal binds v6 only, so a v4 listener can hold the same port.
func listenUDP(l *udpListener) (net.PacketConn, error) {
	network := "udp"
	if strings.HasPrefix(l.addr, "[") {
		network = "udp6"
	}
	return net.ListenPacket(network, l.addr)
}

// runUDP accepts raw NMEA datagrams from anyone, naming each station by a keyed hash of its sender's address. A station
// with a token can have a port of its own instead (station_ports.go).
func runUDP(p *Pipeline, l *udpListener) {
	pc, err := listenUDP(l)
	if err != nil {
		log.Printf("udp %s: %v", l.label, err)
		return
	}
	serveUDP(p, l, pc)
}

func serveUDP(p *Pipeline, l *udpListener, pc net.PacketConn) {
	buf := make([]byte, 4096)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			log.Printf("udp %s: %v", l.label, err)
			return
		}
		l.datagrams.Add(1)
		ip, _, _ := net.SplitHostPort(from.String())
		src := udpStation(ip)
		now := time.Now()
		for _, line := range strings.Split(string(buf[:n]), "\n") {
			if !udpLimit.allow(ip) {
				p.refuse("udp", "")
				break
			}
			p.Ingest(Reception{Source: src, Station: src, RecvTime: now, Body: line})
		}
		p.stations.noteNet(netKey(ip), src)
	}
}
