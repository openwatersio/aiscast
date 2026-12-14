package main

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// Every aiscast node is a client of the peers in its compiled-in list (peers_list.go). On start it mints a token
// for its node key at each, connects to the peer's stream, publishes its own volunteer receptions there, and
// subscribes to everything the peer serves. The peer needs nothing node-specific: a node is a client that publishes
// and subscribes on one token.
type peer struct{ Name, URL string }

// peerSource labels the volunteer receptions a node gets from a hub, as peer:<hub name>: counted, archived, and
// served, never published back.
const peerSource = "peer"

// nodeAgent names the software on every hub connection, so the hub's operator can tell nodes from other clients.
var nodeAgent = "aiscast/" + buildRevision

// peerable: what a node publishes to a hub is its own volunteers' receptions and own-ship reports, the AISHub rule.
// Feeds and aggregates (Kystverket, Digitraffic, AISHub) and what came from a hub are not the node's to publish, so
// data travels one hop and never loops. A UDP sender's TAG s: (udp: or mmsi:) tells the hub to file it apart
// from the node's token-fed stations.
func peerable(ev *Event) bool {
	return feedable(ev)
}

// loadNodeKey reads the node's ML-DSA-44 seed, creating it on first start. The key is the node's account on every
// hub: the token it mints, and the station its receptions are filed under there.
func loadNodeKey(path string) (*mldsa.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		seed := make([]byte, 32)
		rand.Read(seed)
		b = []byte(base64.RawURLEncoding.EncodeToString(seed))
		if err = writeSynced(path+".tmp", b); err == nil {
			err = os.Rename(path+".tmp", path) // whole or absent: a crash mid-write must not leave a seed that never loads
		}
	}
	if err != nil {
		return nil, err
	}
	seed, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(seed) != 32 {
		return nil, fmt.Errorf("%s: not a base64url ML-DSA-44 seed", path)
	}
	return mldsa.NewPrivateKey(mldsa.MLDSA44(), seed)
}

func writeSynced(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// nodeSub is the subject the node's token carries on a hub, and the hub's station id for it is station:<nodeSub>.
func nodeSub(key *mldsa.PrivateKey) string {
	return mintKey{alg: algMLDSA44, ml: key.PublicKey()}.sub()
}

// parseNodeSubs reads NODE_SUBS: the token subjects of the nodes this hub serves without stream limits.
func parseNodeSubs(s string) map[string]bool {
	m := map[string]bool{}
	for _, sub := range strings.Split(s, ",") {
		if sub = strings.TrimSpace(sub); sub != "" {
			m[sub] = true
		}
	}
	return m
}

// keysURL is the hub's POST /v1/keys, beside its stream.
func keysURL(stream string) (string, error) {
	u, err := url.Parse(stream)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	default:
		return "", fmt.Errorf("%s: not a ws or wss URL", stream)
	}
	u.Path = strings.TrimSuffix(u.Path, "/v1/stream") + "/v1/keys"
	return u.String(), nil
}

// mintToken asks the hub for a personal token for the node key, signed as every mint is. It never expires, so a
// node mints once per process and again only when the hub refuses the token.
func mintToken(ctx context.Context, pr peer, key *mldsa.PrivateKey, now time.Time) (string, error) {
	u, err := keysURL(pr.URL)
	if err != nil {
		return "", err
	}
	req := mintRequest{Alg: algMLDSA44, Pubkey: base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()), TS: now.Unix()}
	sig, err := key.Sign(nil, mintSignature(req), &mldsa.Options{})
	if err != nil {
		return "", err
	}
	req.Sig = base64.RawURLEncoding.EncodeToString(sig)
	body, _ := json.Marshal(req)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second) // a hub that never answers must not stop the retries
	defer cancel()
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("User-Agent", nodeAgent)
	resp, err := http.DefaultClient.Do(hr)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("mint: %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var out struct {
		Token string `json:"token"`
	}
	if json.Unmarshal(b, &out) != nil || out.Token == "" {
		return "", errors.New("mint: no token in the answer")
	}
	return out.Token, nil
}

var tagStation = strings.NewReplacer(",", "_", "*", "_", `\`, "_")

// tagLine replaces a sentence's TAG block with one naming its station, when there is one, and its time, so the
// receiving side keeps each station apart (as <source>/<station>) and takes the event's own time.
func tagLine(station string, t time.Time, line string) string {
	if strings.HasPrefix(line, `\`) {
		if i := strings.IndexByte(line[1:], '\\'); i >= 0 {
			line = line[i+2:]
		}
	}
	tag := "c:" + strconv.FormatInt(t.UnixMilli(), 10)
	if station != "" {
		tag = "s:" + tagStation.Replace(station) + "," + tag
	}
	var sum byte
	for i := 0; i < len(tag); i++ {
		sum ^= tag[i]
	}
	return fmt.Sprintf(`\%s*%02X\%s`, tag, sum, line)
}

// hubEvent is the part of a hub's event frame a node keeps.
type hubEvent struct {
	Source      string    `json:"source"`
	Station     string    `json:"station"`
	Time        time.Time `json:"time"`
	NMEA        []string  `json:"nmea"`
	Synthesized bool      `json:"synthesized"`
}

// fromHub is how a node files an event from hub pr, with the station its TAG s: should name. A volunteer's
// reception is peer:<hub>, its station kept as peer:<hub>/<station>. A feed's is <feed>:<hub>, so its license and
// credit, which go by the part before the colon, go with it, and its /metrics series stay apart from the node's
// own connection to that feed. An event under a source this node has no license for is dropped, since it could
// not be served on the right terms.
func fromHub(pr peer, ev hubEvent) (rx Reception, station string, ok bool) {
	src := ev.Source
	switch {
	case volunteer(src) || sourceKind(src) == peerSource:
		src, station = peerSource+":"+pr.Name, ev.Station
	case licenseOf(src) == "unspecified":
		return Reception{}, "", false
	default:
		if ev.Station != src {
			station = strings.TrimPrefix(ev.Station, src+"/") // a feed's receiver, such as kystverket/2573010
		}
		src = sourceKind(src) + ":" + pr.Name
	}
	// Relayed: the hub's time is the event's, however late it arrives. Published: replay takes the body as a line,
	// whatever the source's own format.
	return Reception{Source: src, Station: src, Synthesized: ev.Synthesized, Relayed: true, Published: true}, station, true
}

var errSelf = errors.New("this node")

// runPeer holds one hub connection for the life of the process, reconnecting with backoff. It ends only when the
// hub turns out to be this node, which is how a node skips its own entry in peers: a token this node's own issuer
// keys verify was minted here.
func runPeer(p *Pipeline, pr peer, key *mldsa.PrivateKey) {
	backoff := time.Second
	var token string
	for {
		start := time.Now()
		var err error
		if token == "" {
			token, err = mintToken(context.Background(), pr, key, time.Now())
			if err == nil {
				if _, verr := p.auth.verify(token, time.Now()); verr == nil {
					log.Printf("peer %s: %s is this node; not connecting to itself", pr.Name, pr.URL)
					return
				}
			}
		}
		if err == nil {
			err = p.peerOnce(context.Background(), pr, token)
			if errors.Is(err, errTokenRefused) {
				token = ""
			}
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		log.Printf("peer %s: %v (retry in %s)", pr.Name, err, backoff)
		time.Sleep(backoff)
		backoff = min(backoff*2, 5*time.Minute)
	}
}

var errTokenRefused = errors.New("the hub refused the node's token")

// peerFrame is any frame a hub sends: welcome, ack, error, or event.
type peerFrame struct {
	hubEvent
	Type  string `json:"type"`
	Error string `json:"error"`
	Sub   string `json:"sub"`
}

// resubscribeAfter is how long a node whose subscription the hub refused waits before reconnecting to ask again:
// limits are set when a connection opens, and a node earns the feeder tier, or is listed in NODE_SUBS, later.
var resubscribeAfter = time.Hour

// peerOnce holds one hub connection until it fails: it subscribes to everything the hub serves, less its own
// stations, and publishes its volunteer receptions, each under its own station.
func (p *Pipeline) peerOnce(ctx context.Context, pr peer, token string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	h := http.Header{"User-Agent": {nodeAgent}, "Authorization": {"Bearer " + token}}
	dctx, dcancel := context.WithTimeout(ctx, 30*time.Second)
	c, resp, err := websocket.Dial(dctx, pr.URL, &websocket.DialOptions{HTTPHeader: h})
	dcancel()
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return errTokenRefused
		}
		return err
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)
	go p.pingLoop(ctx, c, cancel) // a silently dropped link ends this connection
	read := func() (peerFrame, error) {
		var f peerFrame
		_, b, err := c.Read(ctx)
		if err == nil {
			err = json.Unmarshal(b, &f)
		}
		return f, err
	}
	w, err := read()
	if err != nil {
		return err
	}
	if w.Type == "error" && w.Error == "token revoked" { // a new token for the same key would be refused the same way
		return errors.New("the hub revoked this node's token")
	}
	if w.Type == "error" && strings.Contains(w.Error, "token") { // invalid or expired: the hub answers after the upgrade
		return fmt.Errorf("%w: %s", errTokenRefused, w.Error)
	}
	if w.Type != "welcome" {
		return fmt.Errorf("expected a welcome, got %q %s", w.Type, w.Error)
	}
	log.Printf("peer %s: connected as %s", pr.Name, w.Sub)
	// Everything but the node's own stations, live. No snapshot: it would hand a node with no newer report each
	// vessel's last position, however old, as current, and a hub restored from its record sends it without NMEA.
	no := false
	if err := wsWriteJSON(ctx, c, v1Frame{Type: "subscribe", Own: &no}); err != nil {
		return err
	}

	errc := make(chan error, 1)
	refused := make(chan string, 1)
	go func() {
		for {
			f, err := read()
			if err != nil {
				errc <- err
				return
			}
			switch f.Type {
			case "error":
				// The hub keeps the connection after a refused frame. A refused subscription is the one to act on.
				if strings.Contains(f.Error, "bbox") {
					select {
					case refused <- f.Error:
					default:
					}
				} else {
					log.Printf("peer %s: %s", pr.Name, f.Error)
				}
			case "event":
				rx, station, ok := fromHub(pr, f.hubEvent)
				if !ok || len(f.NMEA) == 0 {
					continue
				}
				now := time.Now()
				for _, line := range f.NMEA {
					r := rx
					r.RecvTime, r.Body = now, tagLine(station, f.Time, line)
					p.Ingest(r)
				}
			}
		}
	}()

	sub := p.tap()
	defer p.untap(sub)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var retry <-chan time.Time
	var batch []string
	for {
		select {
		case err := <-errc:
			return err
		case <-ctx.Done():
			return errors.New("no answer to ping")
		case msg := <-refused:
			log.Printf("peer %s: subscription refused (%s); publishing only. Ask the hub's operator to add %s to NODE_SUBS", pr.Name, msg, w.Sub)
			retry = time.After(resubscribeAfter)
		case <-retry:
			return errors.New("reconnecting to ask for the subscription again")
		case ev := <-sub.ch:
			if sub.overflow.Load() {
				return errors.New("fell behind the local stream")
			}
			if !peerable(ev) {
				continue
			}
			// A UDP sender goes by its address, not the MMSI its !AIVDO claimed: the hub's own-ship allowance is per
			// sender, and a sender cycling MMSIs would otherwise be a new station for each.
			at := ev.Station
			if strings.HasPrefix(ev.Sender, "udp:") {
				at = ev.Sender
			}
			for _, line := range ev.Sentences {
				batch = append(batch, tagLine(at, ev.Time, line))
			}
			if len(batch) < maxPublishFrame/2 {
				continue
			}
		case <-tick.C:
			if len(batch) == 0 {
				continue
			}
		}
		// Replay: each sentence carries its own reception time, which a backlog or a stalled link leaves past maxSkew.
		// Each TAG s: is a station of the node's own, filed on the peer as station:<node>/<station> once the peer
		// lists the node in NODE_SUBS. Until then the peer files them all as the node's one station.
		if err := wsWriteJSON(ctx, c, v1Frame{Type: "publish", NMEA: batch, Replay: true}); err != nil {
			return err
		}
		batch = nil
	}
}
