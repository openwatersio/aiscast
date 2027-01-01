package main

// The access log: who asked for what and what it cost; never a token, a full address, or a precise location (README: Access log).

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// accessLine is one request. Stream routes log when the stream closes, so ms is how long it stayed open; each
// subscription a stream accepts is a line of its own, with subscribeSuffix on its route.
type accessLine struct {
	TrackOwner string        `json:"track_owner,omitempty"`
	Track      *trackUsage   `json:"track,omitempty"`
	MCPTracks  []*trackUsage `json:"mcp_tracks,omitempty"` // one per get_vessel_track call, null for a call that answered an error

	T         string  `json:"t"`            // when the response finished or the subscription started, UTC
	ID        string  `json:"id,omitempty"` // Caddy's request id, also in its access log
	Method    string  `json:"method"`
	Route     string  `json:"route"`           // the mux pattern; "other" when none matched
	Path      string  `json:"path"`            // canonical: the route with numeric path values, a deep tile as its z12 ancestor
	Z         int     `json:"z,omitempty"`     // the zoom of a tile request
	Query     string  `json:"query,omitempty"` // without key, coordinates rounded to 0.1°
	Status    int     `json:"status"`
	Ms        float64 `json:"ms"`
	Bytes     int64   `json:"bytes"`               // body bytes written; a WebSocket's frames bypass the writer
	Net       string  `json:"net,omitempty"`       // the client's /24 or /48
	Client    string  `json:"client,omitempty"`    // keyed hash of the client's address
	Sub       string  `json:"sub,omitempty"`       // the verified token's subject
	Role      string  `json:"role,omitempty"`      // and its role
	UA        string  `json:"ua,omitempty"`        // User-Agent
	Origin    string  `json:"origin,omitempty"`    // Origin, for browser clients
	Referer   string  `json:"referer,omitempty"`   // Referer without its query, which can carry a token
	Truncated bool    `json:"truncated,omitempty"` // a subscription named more boxes than query holds, or more vessels than were placed
	Distinct  int     `json:"distinct,omitempty"`  // the address's distinct tiles, or area boxes, in the last 8 to 10 minutes (distinct.go)

	Vessels  int            `json:"vessels,omitempty"`  // how many MMSI and IMO numbers a subscription named, never which
	Cells    map[string]int `json:"cells,omitempty"`    // how many of them were last heard in each 1° cell, by its south-west corner
	Unplaced int            `json:"unplaced,omitempty"` // how many have no known position
}

// accessNote collects what the handler learns about a request's caller, for its access line.
type accessNote struct {
	trackOwner string
	track      *trackUsage
	sub, role  string
	distinct   int

	mu        sync.Mutex // an MCP batch runs its calls at once
	mcpTracks []*trackUsage
}

type accessNoteKey struct{}

// noteClaims never notes anonymous claims: their subject holds the address.
func noteClaims(r *http.Request, c *Claims) {
	if c == nil || c.Role == "anonymous" {
		return
	}
	if n, ok := r.Context().Value(accessNoteKey{}).(*accessNote); ok {
		n.sub, n.role = c.Sub, c.Role
	}
}

// noteDistinct notes the address's count on the distinct budget the request counted against.
func noteDistinct(ctx context.Context, n int) {
	if note, ok := ctx.Value(accessNoteKey{}).(*accessNote); ok {
		note.distinct = n
	}
}

// withAccessNote gives a request somewhere for its handler to note the caller.
func withAccessNote(r *http.Request) (*http.Request, *accessNote) {
	n := &accessNote{}
	return r.WithContext(context.WithValue(r.Context(), accessNoteKey{}, n)), n
}

// accessLineFor builds a request's line, with query in place of the URL's own.
func accessLineFor(r *http.Request, n *accessNote, route string, query url.Values, status int, bytes int64, start, end time.Time) accessLine {
	// Only the parameters the server reads are kept: any other may be a token under another name.
	vals := url.Values{}
	for k, vs := range query {
		if accessParams[k] {
			vals[k] = vs
		}
	}
	for _, k := range []string{"around", "bbox"} {
		for i, v := range vals[k] {
			vals[k][i] = coarseCoords(v)
		}
	}
	l := accessLine{
		T: end.UTC().Format(time.RFC3339Nano), Method: r.Method, Route: route, Path: r.URL.Path, Query: vals.Encode(),
		Status: status, Ms: float64(end.Sub(start).Microseconds()) / 1000, Bytes: bytes, Sub: n.sub, Role: n.role,
		UA: r.Header.Get("User-Agent"), Origin: r.Header.Get("Origin"), Referer: stripQuery(r.Header.Get("Referer")),
		Distinct: n.distinct, Track: n.track, TrackOwner: n.trackOwner,
	}
	n.mu.Lock()
	l.MCPTracks = slices.Clone(n.mcpTracks)
	n.mu.Unlock()
	if route == "/mcp" && len(l.MCPTracks) == 0 {
		l.TrackOwner = ""
	}
	l.Path, l.Z = canonicalPath(r, route)
	for _, s := range []*string{&l.Path, &l.Query, &l.UA, &l.Origin, &l.Referer} {
		*s = tokenPattern.ReplaceAllString(*s, tokenPrefix+"REDACTED")
	}
	if viaProxy(r) {
		l.ID = r.Header.Get("X-Request-Id")
	}
	l.Net, l.Client = clientNet(clientIP(r))
	return l
}

// clientNet keys its hash under its own label, so it cannot be matched against UDP station ids.
func clientNet(ip string) (network, hash string) {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return "", ""
	}
	a = a.Unmap()
	bits := 48
	if a.Is4() {
		bits = 24
	}
	pfx, _ := a.Prefix(bits)
	m := hmac.New(sha256.New, stationSalt)
	m.Write([]byte("access\x00" + a.String()))
	return pfx.String(), hex.EncodeToString(m.Sum(nil)[:8])
}

// accessParams are the query parameters the access log keeps: those the server reads, less key.
var accessParams = map[string]bool{"around": true, "bbox": true, "class": true, "format": true, "from": true,
	"interval": true, "kind": true, "limit": true, "max_age": true, "max_age_moving": true, "min_sog": true,
	"eni": true, "imo": true, "mmsi": true, "q": true, "snapshot": true, "to": true, "type": true}

// tokenPattern is an access token wherever it turns up: a path segment, a pasted URL, a user agent.
var tokenPattern = regexp.MustCompile(`(?i)` + regexp.QuoteMeta(tokenPrefix) + `[^\s/?&#"]*`)

// knownSegments are the first path segments an unmatched path keeps; any other is logged as x.
var knownSegments = map[string]bool{"": true, "v0": true, "v1": true, "mcp": true, "health": true, "metrics": true,
	"openapi.json": true, "robots.txt": true, "favicon.ico": true}

// stationIDShape keeps anything else under /v1/stations/, such as a tile path, out of the log.
var stationIDShape = regexp.MustCompile(`^(?:station|udp|mmsi):[A-Za-z0-9:_./-]{1,120}$`)

// accessTileZoom is the deepest tile the access log names: a z12 tile is about 10 km across.
const accessTileZoom = 12

// canonicalPath keeps only numeric path values, so coordinates or a token where a number belongs never reach the log.
func canonicalPath(r *http.Request, route string) (string, int) {
	switch {
	case route == "other":
		first, _, _ := strings.Cut(strings.TrimLeft(r.URL.Path, "/"), "/")
		if !knownSegments[first] {
			first = "x"
		}
		return "/" + first, 0
	case route == "/{$}":
		return "/", 0
	}
	if route == "/v1/vessels/tiles/{z}/{x}/{y}" {
		return coarseTilePath(r.PathValue("z"), r.PathValue("x"), r.PathValue("y"))
	}
	if strings.HasSuffix(route, "/") { // a subtree route: the rest of the path is its argument, a public station id
		if rest := strings.TrimPrefix(r.URL.Path, route); !stationIDShape.MatchString(rest) {
			return route + "x", 0
		}
		return r.URL.Path, 0
	}
	parts := strings.Split(route, "/")
	for i, p := range parts {
		if name, ok := strings.CutPrefix(p, "{"); ok {
			v := r.PathValue(strings.TrimSuffix(name, "}"))
			if n, ok := strings.CutPrefix(strings.ToUpper(v), "IMO"); ok && n != "" && strings.Trim(n, "0123456789") == "" {
				v = "IMO" + n // a vessel asked for by IMO number
			} else if v == "" || strings.Trim(v, "0123456789") != "" {
				v = "x"
			}
			parts[i] = v
		}
	}
	return strings.Join(parts, "/"), 0
}

// coarseTilePath reads leading digits, so a tile URL with an extension (.pbf, .mvt) is still logged coarse.
func coarseTilePath(zs, xs, ys string) (string, int) {
	const prefix = "/v1/vessels/tiles/"
	var nums [3]int
	for i, p := range []string{zs, xs, ys} {
		n, err := strconv.Atoi(p[:len(p)-len(strings.TrimLeft(p, "0123456789"))])
		if err != nil {
			return prefix + "invalid", 0
		}
		nums[i] = n
	}
	z, x, y := nums[0], nums[1], nums[2]
	if z > 30 {
		return prefix + "invalid", 0
	}
	if z > accessTileZoom {
		x, y = x>>(z-accessTileZoom), y>>(z-accessTileZoom)
	}
	return fmt.Sprintf("%s%d/%d/%d", prefix, min(z, accessTileZoom), x, y), z
}

// coarseCoords drops a non-number, so nothing precise survives a malformed value.
func coarseCoords(s string) string {
	parts := strings.Split(s, ",")
	out := parts[:0]
	for _, p := range parts {
		if f, err := strconv.ParseFloat(strings.TrimSpace(p), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			out = append(out, strconv.FormatFloat(math.Round(f*10)/10+0, 'f', 1, 64)) // +0 turns -0 into 0
		}
	}
	return strings.Join(out, ",")
}

func stripQuery(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	u.RawQuery, u.Fragment, u.User = "", "", nil
	return u.String()
}

// viaProxy: only Caddy and a local browser connect from loopback, so only then are client headers believed.
func viaProxy(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	return err == nil && net.ParseIP(host).IsLoopback()
}

// accessDir is ACCESS_DIR, local staging that mirrors the bucket's layout, or "" when the server keeps no access
// log: "off", or unset with no ACCESS_BUCKET to upload it to.
func accessDir() string {
	switch d := os.Getenv("ACCESS_DIR"); {
	case d == "off":
		return ""
	case d != "":
		return d
	case os.Getenv("ACCESS_BUCKET") != "":
		return "access"
	}
	return ""
}

// accessStoreFromEnv refuses the archive buckets: the raw archive is meant to become public, and R2 opens a whole bucket.
func accessStoreFromEnv() *s3Client {
	b := os.Getenv("ACCESS_BUCKET")
	if b != "" && b == os.Getenv("R2_BUCKET") {
		log.Printf("ACCESS_BUCKET is the archive's bucket; the access log stays on disk")
		return nil
	}
	return s3BucketFromEnv(b)
}

// accessPrefix: its keys look like raw hours, so replay and the replay sync skip it by name.
const accessPrefix = "access"

// accessRetention: the bucket enforces it with a lifecycle rule, the sweep enforces it on disk even during a bucket outage.
const accessRetention = 90 * 24 * time.Hour

// newAccessArchive is the archive writer configured for the access log: one file per hour, a line per request.
func newAccessArchive(dir string, s3 *s3Client) *archive {
	if dir != "" {
		// Restrict the dedicated subtree, including hours staged before this upgrade.
		root := filepath.Join(dir, accessPrefix)
		ioFatal(os.MkdirAll(root, 0700))
		info, err := os.Lstat(root)
		ioFatal(err)
		if !info.IsDir() {
			log.Fatal("access log subtree must be a directory, not a symlink")
		}
		ioFatal(os.Chmod(root, 0700))
	}
	a := newArchive(dir, s3)
	a.bare, a.keepFor, a.keepUnder = true, accessRetention, accessPrefix
	a.keyFn = func(_ string, hour time.Time) string { return accessKey(hour) }
	return a
}

func accessKey(hour time.Time) string {
	return filepath.Join(accessPrefix, "v1", hour.Format("2006/01/02/15")+".gz")
}

// logAccess logs a finished request.
func (p *Pipeline) logAccess(r *http.Request, n *accessNote, route string, status int, bytes int64, start, end time.Time) {
	if p.access.dir == "" {
		return
	}
	query := r.URL.Query()
	dropVessels(route, query)
	p.offerAccess(accessLineFor(r, n, route, query, status, bytes, start, end), end)
}

// dropVessels keeps the vessels a stream's URL names out of its line. An unmatched route may be a mistyped stream.
func dropVessels(route string, q url.Values) {
	switch strings.TrimSuffix(route, subscribeSuffix) {
	case "/v0/stream", "/v1/stream", "/v1/nmea", "other":
		for _, k := range []string{"mmsi", "imo", "eni"} {
			q.Del(k)
		}
	}
}

// offerAccess drops a line, and says so, rather than make the request wait on the disk.
func (p *Pipeline) offerAccess(l accessLine, at time.Time) bool {
	b, _ := json.Marshal(l)
	ok := p.access.offer(Reception{RecvTime: at, Body: string(b)})
	if !ok {
		p.accessDropped.Add(1)
	}
	return ok
}

// subscribeSuffix marks the route of a subscription's line, so counts by route keep requests apart from it.
const subscribeSuffix = "#subscribe"

// These bound a subscription's line: a frame or a header can be far larger than any real client sends, and a
// socket can repeat both on every subscription.
const (
	maxLoggedBoxes   = 200
	maxLoggedVessels = 5000 // of each kind of number
	maxLoggedHeader  = 256  // bytes
)

// subscriptionLogLimit is per address. A socket may resubscribe without limit, and each line costs disk.
var subscriptionLogLimit = newLimiter("subscription_log", httpPerMinute)

// subscriptionLog logs the subscriptions one stream accepts. Calls to accepted must not overlap.
type subscriptionLog struct {
	p    *Pipeline
	r    *http.Request
	last [sha256.Size]byte // of the caller and the whole subscription last logged
}

// accepted logs a subscription as it starts, since a stream still open when the server stops has no other line.
func (s *subscriptionLog) accepted(c *Claims, status int, boxes []bbox, mmsis, imos []uint32) {
	if s.p.access.dir == "" {
		return
	}
	// First, and counting repeats: finding the token parses the whole URL, and comparing a repeat costs as much as logging it.
	if !subscriptionLogLimit.allow(limitKey(s.r)) {
		s.p.accessCapped.Add(1)
		return
	}
	if s.p.isProbe(requestToken(s.r)) {
		return
	}
	n := &accessNote{}
	if c.Role != "anonymous" { // its subject holds the address
		n.sub, n.role = c.Sub, c.Role
	}
	query := subscriptionQuery(boxes)
	mmsis, imos = distinctIDs(mmsis), distinctIDs(imos)
	key := sha256.Sum256(fmt.Appendf(nil, "%s?%s %d %d", n.sub, query.Encode(), mmsis, imos))
	if key == s.last {
		return
	}
	truncated := truncateBoxes(query)
	now := time.Now()
	l := accessLineFor(s.r, n, s.r.Pattern, query, status, 0, now, now)
	l.Route += subscribeSuffix
	l.Truncated = truncated
	l.follow(s.p.findVessels, mmsis, imos)
	for _, h := range []*string{&l.UA, &l.Origin, &l.Referer} {
		*h = (*h)[:min(len(*h), maxLoggedHeader)]
	}
	if s.p.offerAccess(l, now) {
		s.last = key
	}
}

func distinctIDs(ids []uint32) []uint32 { return slices.Compact(slices.Sorted(slices.Values(ids))) }

// follow counts the vessels a subscription named and where they are, without keeping which they were.
func (l *accessLine) follow(find func(recordQuery) ([]record, error), mmsis, imos []uint32) {
	mmsis, imos = distinctIDs(mmsis), distinctIDs(imos)
	l.Vessels = len(mmsis) + len(imos)
	l.Truncated = l.Truncated || len(mmsis) > maxLoggedVessels || len(imos) > maxLoggedVessels
	cells, unplaced, err := placeVessels(find, mmsis[:min(len(mmsis), maxLoggedVessels)], imos[:min(len(imos), maxLoggedVessels)])
	if err != nil {
		log.Printf("access: placing a subscription's vessels: %v", err)
		return
	}
	l.Cells, l.Unplaced = cells, unplaced
}

// placeVessels counts vessels by the 1° cell of their last known position. A finer cell beside a line's time could
// be matched to one vessel in public AIS data.
func placeVessels(find func(recordQuery) ([]record, error), mmsis, imos []uint32) (cells map[string]int, unplaced int, err error) {
	cells = map[string]int{}
	place := func(q recordQuery, named int, number func(record) uint32) error {
		if named == 0 { // a query without terms matches every vessel
			return nil
		}
		recs, err := find(q)
		if err != nil {
			return err
		}
		placed := map[uint32]bool{}
		for _, r := range recs { // most recently heard first, so an IMO several vessels report counts at the latest
			if n := number(r); r.v.HasPos && !placed[n] {
				placed[n] = true
				row, col := cellRowCol(r.v.Lat, r.v.Lon)
				cells[fmt.Sprintf("%d,%d", row-90, col-180)]++
			}
		}
		unplaced += named - len(placed)
		return nil
	}
	if err := place(recordQuery{mmsis: mmsis}, len(mmsis), func(r record) uint32 { return r.mmsi }); err != nil {
		return nil, 0, err
	}
	if err := place(recordQuery{imos: imos}, len(imos), func(r record) uint32 { return r.v.IMO }); err != nil {
		return nil, 0, err
	}
	return cells, unplaced, nil
}

// findVessels answers from the record, or from the cache on a server that keeps none.
func (p *Pipeline) findVessels(q recordQuery) ([]record, error) {
	if p.store != nil {
		return p.store.find(q)
	}
	mq, err := newMirrorQuery(q)
	if err != nil {
		return nil, err
	}
	var recs []record
	p.vmu.RLock()
	for mmsi, v := range p.vessels {
		if mq.match(mmsi, v) {
			recs = append(recs, record{mmsi: mmsi, v: v.state()})
		}
	}
	p.vmu.RUnlock()
	slices.SortFunc(recs, func(a, b record) int { return b.v.Seen.Compare(a.v.Seen) })
	return recs, nil
}

// subscriptionQuery is a subscription's area as the query string that asks /v1/stream for the same. Boxes are clamped
// to the globe, since a socket's are not checked against it, and sorted, so the same view always reads the same.
func subscriptionQuery(boxes []bbox) url.Values {
	q := url.Values{}
	var bs []string
	for _, b := range boxes {
		lat, lon := func(v float64) float64 { return max(-90, min(90, v)) }, func(v float64) float64 { return max(-180, min(180, v)) }
		bs = append(bs, coarseCoords(fmt.Sprintf("%g,%g,%g,%g", lat(b[0]), lon(b[1]), lat(b[2]), lon(b[3]))))
	}
	slices.Sort(bs)
	if bs = slices.Compact(bs); len(bs) > 0 {
		q["bbox"] = bs
	}
	return q
}

// truncateBoxes cuts a subscription's boxes to what a line holds, and reports whether it cut any.
func truncateBoxes(q url.Values) (cut bool) {
	if bs := q["bbox"]; len(bs) > maxLoggedBoxes {
		q["bbox"], cut = bs[:maxLoggedBoxes], true
	}
	return cut
}
