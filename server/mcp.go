package main

// MCP (Model Context Protocol) at /mcp: the vessel cache and station statistics as tools an AI assistant
// calls. Streamable HTTP, stateless, JSON responses, no sign-in; the same claims, tiers, and rate limit
// as /v1/vessels. The path sits outside /v1 because MCP carries its own protocol version in every
// request and every client and registry expects /mcp.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpVersion is the tool-set version clients see; server.json at the repo root carries the same number
// and the two are checked against each other in mcp_test.go. Bump on any change to a tool or its schema.
const mcpVersion = "0.23.0"

const (
	mcpDefaultLimit    = 50  // rows per call unless asked; ~120 B of JSON each keeps a page under 10k tokens
	mcpMaxLimit        = 200 // the most a call may ask for
	mcpDefaultRadiusNM = 10.0
	mcpMaxRadiusNM     = 50.0
	mcpTokenURL        = "https://openwaters.io/ais/token"
	mcpDocsURL         = "https://openwaters.io/api/ais/"
)

const mcpInstructions = `Open Waters AIS (https://openwaters.io/ais/) is the open AIS network: live vessel positions from government feeds, partner aggregates, and volunteer receivers, deduplicated into one picture.

- Live terrestrial coverage is strongest in the Nordics and wherever volunteer receivers are; elsewhere positions come from partner aggregates, mostly AISHub, which runs about a minute behind. get_coverage reports each source's current delay, also published at https://ais.openwaters.io/v1/stats. A region without reports may have gaps in coverage.
- A position is the last one heard. find_vessels_in_area and find_vessels_near return vessels whose position was heard in the last 30 minutes. get_vessels and search_vessels_by_name also find vessels heard earlier, with the last position the network heard from them. Each row's position_at and position_age_s give the time and age of its position. seen and age_s give those of the last message of any kind, which can be static data heard long after the position.
- Destination, ETA, draught, dimensions, call sign, and IMO come from a vessel's static data, which it sends every six minutes, so a vessel heard for the first time may lack them. Flag comes from the MMSI's maritime identification digits and is present when those are known. The ETA gives the month and day of the next expected arrival, without a year.
- Anonymous calls may cover 100 square degrees and look up 10 vessels by MMSI per call. A free personal token from ` + mcpTokenURL + `, sent as an Authorization: Bearer header, raises that to 400 square degrees and 50 vessels. A tool says so when a call exceeds its limit, with how long until the limit allows it. A caller that keeps calling past a limit is refused every request for a penalty that grows with each repeat, from one minute to a day; the refusal gives the time left.
- Looking vessels up by IMO number needs a feeder or partner token; every tier sees the IMO in the vessels it gets back. A feeder token is a personal token whose station feeds the network. One IMO can be reported by several vessels: a ship that changed flag keeps its IMO under a new MMSI, and some vessels send placeholder numbers such as 1234567.
- Looking vessels up by ENI, the eight-digit European number of an inland vessel, is open to every caller, with or without a token. An ENI comes from the Inland AIS static message, so only sources that carry binary messages supply it (such as volunteer stations and Kystverket), and a vessel is found by ENI only once that message has been heard. One ENI can be reported by several vessels.
- The credit lines in each result's attribution field are required wherever the data is displayed.
- A supplement to onboard AIS, never a substitute, and not for safety of navigation.
- get_vessel_track answers where a vessel has been, up to a year per call. A range that starts more than 7 days ago needs a token from a free Open Waters account, made at ` + accountURL + `, or a feeder, partner or paid one. Below the feeder tier, ranges that start more than 48 hours ago open at most 100 different vessels in any 30 days, and a vessel once opened stays open for 30 days.
- These tools answer one question at a time. Continuous updates are available over the WebSocket stream at wss://ais.openwaters.io/v1/stream, documented at ` + mcpDocsURL + `.
- get_vessels adds particulars for vessels an enrichment source knows, merged into one vocabulary, with a provenance map naming each field's source and a sources map carrying each source's credit, license, and its own page for the vessel. The sources: Wikidata, by IMO number; the US Coast Guard's PSIX, for a US-flag vessel matched by call sign and name or by its FCC license's official number; the FCC's ship station licenses, by MMSI; Norway's fishing vessel register, matched as PSIX is; Transport Canada's vessel register (Open Government Licence - Canada), by IMO and name for a CA-flag vessel; AMSA's list of registered Australian ships (CC BY 4.0), the same way for an AU-flag vessel; and ISED's Canadian MMSI registry, asked on demand for heard nine-digit Canadian ship MMSIs. Each field is present only when a source has it; the registers refresh weekly, and the Canadian MMSI registry answers stand about ninety days. Registered dimensions can differ from the ones AIS reports, and the draught AIS reports is the current voyage's. Wikidata is CC0 and the US sources public domain; the Norwegian, Canadian, and Australian registers' licenses ask for the credit their sources entries carry.
- The network holds no port call, weather, or inspection data. Owners and operators come only from Wikidata, for the ships whose items list them.`

// mcpService is the MCP server and its HTTP handler, built once per Pipeline.
type mcpService struct {
	srv  *mcp.Server
	http http.Handler
}

// mcpClaimsKey carries the caller's claims from serveMCP into tool handlers. The SDK derives the tool
// handler's context from the HTTP request, so a context value is the one channel that survives it.
type mcpClaimsKey struct{}

// mcpClaims: the request's claims, or the anonymous tier for callers that did not come through HTTP.
func mcpClaims(ctx context.Context) *Claims {
	if c, ok := ctx.Value(mcpClaimsKey{}).(*Claims); ok && c != nil {
		return c
	}
	return anonymousClaims("")
}

// mcpAddrKey carries the caller's addrKey from serveMCP into tool handlers, as mcpClaimsKey carries the claims.
type mcpAddrKey struct{}

// mcpCaller chooses the first of the caller's allowances that admits a tool call, by admits, and charges the call
// to it (mcpCharge). When none admits the call it is the first allowance, whose own checks in the tool then
// refuse the call with the first refusal, after the charge, as for any call that fails its checks.
func (p *Pipeline) mcpCaller(ctx context.Context, pick func(*Claims) *limiter, admits func(*Claims) error) (*Claims, error) {
	cl, _ := choose(mcpClaims(ctx), func(o *Claims) string {
		if err := admits(o); err != nil {
			return err.Error()
		}
		return ""
	})
	if err := p.mcpCharge(ctx, cl, pick); err != nil {
		return nil, err
	}
	return cl, nil
}

// mcpCharge counts a tool call that answers an area, a list of vessels, or a track against the budget the
// same answer has over HTTP, on top of the request limit the call already met, so /mcp is not a way around
// either. pick is areaLimitFor, trackLimitFor or historyLimitFor. A caller that did not come through HTTP, or
// whose token carries its own request limit, is not counted.
func (p *Pipeline) mcpCharge(ctx context.Context, cl *Claims, pick func(*Claims) *limiter) error {
	addr, _ := ctx.Value(mcpAddrKey{}).(string)
	l := pick(cl)
	if addr == "" || l == nil || cl.RPM != nil {
		return nil
	}
	refuse := func(l *limiter, byAddr bool, wait time.Duration) error {
		p.refuse(l.name, tierOf(cl))
		p.bans.refused(callerFrom(ctx), l, l.max, byAddr)
		return errors.New(refusalText(l, l.max, tierOf(cl), wait))
	}
	second, key := secondLimitFor(l, cl, addr) // the second budget first, as apiBudget counts it
	if second != nil {
		if ok, wait := second.check(key, second.max); !ok {
			return refuse(second, second == anonTrackLimit, wait)
		}
	}
	if ok, wait := l.check(addr, l.max); !ok {
		if second != nil {
			second.refund(key)
		}
		return refuse(l, true, wait)
	}
	return nil
}

func mcpPtr[T any](v T) *T { return &v }

type mcpTrackKey struct{}

// The SDK can reject arguments before the typed handler runs. Give each call
// its own measurement, even when several calls share one HTTP request.
func (p *Pipeline) measureMCPTrack(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		call, ok := req.(*mcp.CallToolRequest)
		if !p.trackUsage || !ok || call.Params == nil || call.Params.Name != "get_vessel_track" {
			return next(ctx, method, req)
		}
		var usage *trackUsage
		result, err := next(context.WithValue(ctx, mcpTrackKey{}, &usage), method, req)
		if reply, ok := result.(*mcp.CallToolResult); err != nil || !ok || reply == nil || reply.IsError {
			usage = nil
		}
		p.noteMCPTrack(ctx, usage)
		return result, err
	}
}

func newMCPService(p *Pipeline) *mcpService {
	// These tools only read network data; explicit hints let clients run them without per-call confirmation.
	ro := func(title string) *mcp.ToolAnnotations {
		return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, DestructiveHint: mcpPtr(false), IdempotentHint: true, OpenWorldHint: mcpPtr(false)}
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "aiscast", Title: "Open Waters AIS", Version: mcpVersion, WebsiteURL: "https://openwaters.io/ais/"},
		&mcp.ServerOptions{
			Instructions: mcpInstructions,
			Capabilities: &mcp.ServerCapabilities{}, // drops the default logging capability, deprecated in the protocol and unused here; tools is inferred from AddTool
			// The tool list changes only on deploy, so clients and shared caches may hold it for an hour.
			SetCacheable: func(_ context.Context, _ mcp.Request, c *mcp.Cacheable) { c.TTLMs, c.CacheScope = 3600_000, "public" },
		})
	mcp.AddTool(s, &mcp.Tool{Name: "get_vessels", Title: "Vessels by MMSI", Annotations: ro("Vessels by MMSI"),
		Description: "Last known position and particulars of specific vessels by MMSI (Maritime Mobile Service Identity), or by IMO number with a feeder or partner token, or by ENI (the eight-digit European number of an inland vessel) with or without a token: the last report heard for each, however long ago, with destination, ETA, draught, and dimensions once its static data has been heard, and which identifiers match no vessel the network has heard. A vessel whose IMO number has a Wikidata item also carries its type, builder, year built, tonnage, registered dimensions, registry, home port, owner, operator, former names, and Wikipedia and Commons links from there, and a documented US vessel its service type, status, official number, registered dimensions, and tonnage from the US Coast Guard."},
		p.mcpGetVessels)
	mcp.AddTool(s, &mcp.Tool{Name: "find_vessels_in_area", Title: "Vessels in an area", Annotations: ro("Vessels in an area"),
		Description: "Vessels currently inside a latitude/longitude bounding box, by a position heard in the last 30 minutes, most recently heard first, with optional kind and ship-type filters. Anonymous calls may cover 100 square degrees per call."},
		p.mcpFindInArea)
	mcp.AddTool(s, &mcp.Tool{Name: "find_vessels_near", Title: "Vessels near a point or vessel", Annotations: ro("Vessels near a point or vessel"),
		Description: "Vessels within a radius (default 10 NM, maximum 50) of a point or of another vessel's last known position, nearest first, each with distance and bearing from the centre."},
		p.mcpFindNear)
	mcp.AddTool(s, &mcp.Tool{Name: "search_vessels_by_name", Title: "Search vessels by name", Annotations: ro("Search vessels by name"),
		Description: "Vessels whose name contains the text, case-insensitive, among every vessel the network has heard, each with its MMSI and last known position when available. An optional bounding box narrows the search. With a feeder or partner token, text of the form IMO 9241061 finds the vessels reporting that IMO number, and a bare seven-digit number finds them ahead of the name matches. With or without a token, text of the form ENI 02103547 finds the vessels reporting that ENI, and a bare eight-digit number finds them ahead of the name matches."},
		p.mcpSearchByName)
	mcp.AddTool(s, &mcp.Tool{Name: "get_vessel_track", Title: "Where a vessel has been", Annotations: ro("Where a vessel has been"),
		Description: "The positions heard from one vessel over a time range, oldest first, with speed, course, and navigational status. Positions implying an impossible speed for the vessel are left out. A vessel can be identified by MMSI, or by IMO with a feeder or partner token. A call covers up to a year; one that starts more than 7 days ago needs a token from a free Open Waters account, or a feeder, partner or paid one. Below the feeder tier, calls that start more than 48 hours ago open at most 100 different vessels in any 30 days. By default the track is simplified by shape: the positions that hold its path, with breaks where the vessel went unheard; interval_minutes asks for even spacing instead."},
		p.mcpGetVesselTrack)
	mcp.AddTool(s, &mcp.Tool{Name: "get_coverage", Title: "Coverage and sources", Annotations: ro("Coverage and sources"),
		Description: "Where Open Waters AIS is hearing AIS right now: sources with their current delay, stations, freshness, and vessel counts. A bounding box adds the stations whose coverage overlaps that area and a count of vessels in it. A station ID adds statistics for that station. Vessel counts cover the last 30 minutes; max_age widens them, to 7d for the last week or all for every vessel the network has heard. An area without reports may have gaps in coverage."},
		p.mcpGetCoverage)
	s.AddReceivingMiddleware(p.measureMCPTrack)
	return &mcpService{srv: s, http: mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{
		Stateless:           true, // no session state, and the mode the 2026-07-28 protocol revision requires
		JSONResponse:        true, // nothing here streams, and plain JSON suits curl, proxies, and logs
		MaxRequestBodyBytes: 64 << 10,
		// The SDK's DNS-rebinding guard rejects a request that arrives on a loopback address with a
		// non-loopback Host header, which is every production request: Caddy connects to localhost:8080
		// and forwards Host: ais.openwaters.io. The guard is for servers on a developer's machine.
		DisableLocalhostProtection: true,
	})}
}

// mcpHeaders are the request headers MCP clients send, allowed on the /mcp preflight so browser-based
// agents and the MCP Inspector can call it cross-origin.
const mcpHeaders = corsHeaders + ", Accept, Mcp-Protocol-Version, Mcp-Method, Mcp-Name"

// serveMCP: POST /mcp. CORS is open like the rest of the API. Claims resolve exactly as for /v1/vessels.
func (p *Pipeline) serveMCP(w http.ResponseWriter, r *http.Request) {
	cl, err := p.requestClaims(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	ctx := context.WithValue(r.Context(), mcpClaimsKey{}, cl)
	p.mcp.http.ServeHTTP(w, r.WithContext(context.WithValue(ctx, mcpAddrKey{}, limitKey(r))))
}

// ---- shapes ----

// mcpBox is a bounding box as tool input. Corners may come in any order.
type mcpBox struct {
	MinLat float64 `json:"min_lat" jsonschema:"south edge, degrees, -90 to 90"`
	MinLon float64 `json:"min_lon" jsonschema:"west edge, degrees, -180 to 180"`
	MaxLat float64 `json:"max_lat" jsonschema:"north edge, degrees, -90 to 90"`
	MaxLon float64 `json:"max_lon" jsonschema:"east edge, degrees, -180 to 180"`
}

func (b mcpBox) bbox() bbox {
	return bbox{min(b.MinLat, b.MaxLat), min(b.MinLon, b.MaxLon), max(b.MinLat, b.MaxLat), max(b.MinLon, b.MaxLon)}
}

// mcpVessel is one row of a vessel result. Sentinel "not available" values are omitted rather than sent
// as 360, 102.3, or 511, so a reader never has to know the AIS encodings.
type mcpVessel struct {
	MMSI          uint32               `json:"mmsi"`
	Name          string               `json:"name,omitempty" jsonschema:"name from the vessel's static data, when heard"`
	Kind          string               `json:"kind" jsonschema:"vessel, aton (aid to navigation), base (base station), sar (search and rescue aircraft or active distress beacon: AIS-SART, man-overboard, EPIRB-AIS), or gear (fishing gear, usually a net buoy, which has no flag)"`
	Type          uint8                `json:"type,omitempty" jsonschema:"ITU ship and cargo type code, or the aid type for an aton"`
	TypeName      string               `json:"type_name,omitempty"`
	Lat           *float64             `json:"lat,omitempty" jsonschema:"latitude of the last position, degrees; absent when no position has been heard"`
	Lon           *float64             `json:"lon,omitempty" jsonschema:"longitude of the last position, degrees"`
	Cog           *float64             `json:"cog,omitempty" jsonschema:"course over ground, degrees true"`
	Sog           *float64             `json:"sog,omitempty" jsonschema:"speed over ground, knots"`
	Heading       *uint16              `json:"heading,omitempty" jsonschema:"true heading, degrees, 0 to 359; never for gear"`
	NavStatus     *uint8               `json:"nav_status,omitempty" jsonschema:"AIS navigational status code"`
	NavStatusName string               `json:"nav_status_name,omitempty"`
	Flag          string               `json:"flag,omitempty" jsonschema:"ISO 3166-1 alpha-2 code of the flag state, from the MMSI's maritime identification digits; never set for gear"`
	IMO           uint32               `json:"imo,omitempty" jsonschema:"IMO number, once the vessel's static data has been heard"`
	CallSign      string               `json:"callsign,omitempty"`
	ENI           string               `json:"eni,omitempty" jsonschema:"ENI, the European number of an inland vessel, once its Inland AIS static message has been heard; as broadcast and unverified"`
	Destination   string               `json:"destination,omitempty" jsonschema:"destination as typed by the crew: a port name, a UN/LOCODE, or nothing useful"`
	ETA           string               `json:"eta,omitempty" jsonschema:"estimated arrival as sent, MM-DD HH:MM UTC or MM-DD, for the next expected arrival. AIS omits the year"`
	Draught       *float64             `json:"draught,omitempty" jsonschema:"maximum static draught, metres; never for gear"`
	Length        *uint16              `json:"length,omitempty" jsonschema:"overall length, metres; never for gear, whose size is a placeholder"`
	Beam          *uint16              `json:"beam,omitempty" jsonschema:"beam, metres; never for gear"`
	PositionAt    string               `json:"position_at,omitempty" jsonschema:"time the position was reported, RFC 3339 UTC; absent when no position has been heard"`
	PositionAgeS  *int64               `json:"position_age_s,omitempty" jsonschema:"seconds since position_at"`
	Seen          string               `json:"seen" jsonschema:"time of the last message of any kind, RFC 3339 UTC; it can be static data heard long after the position"`
	AgeS          int64                `json:"age_s" jsonschema:"seconds since seen"`
	Source        string               `json:"source" jsonschema:"feed or station kind the last message came from"`
	Station       string               `json:"station"`
	DistanceNM    *float64             `json:"distance_nm,omitempty" jsonschema:"nautical miles from the search centre (find_vessels_near)"`
	Bearing       *float64             `json:"bearing,omitempty" jsonschema:"degrees true from the search centre to the vessel (find_vessels_near)"`
	Particulars   *particulars         `json:"particulars,omitempty" jsonschema:"particulars as registered, merged from the enrichment sources into one vocabulary (get_vessels)"`
	Provenance    map[string]string    `json:"provenance,omitempty" jsonschema:"the source of each particulars field, by the field's name; values are keys of sources (get_vessels)"`
	Sources       map[string]sourceRef `json:"sources,omitempty" jsonschema:"each contributing source's credit, license, and its own page for this vessel (get_vessels)"`
}

type mcpVessels struct {
	Vessels     []mcpVessel       `json:"vessels"`
	Total       int               `json:"total" jsonschema:"vessels matched before the limit was applied"`
	Truncated   bool              `json:"truncated" jsonschema:"true when rows were left out: total exceeds the rows returned, or an IMO number or ENI is reported by more than the 10 vessels returned for it"`
	Unknown     []uint32          `json:"unknown_mmsi,omitempty" jsonschema:"requested MMSIs matching no vessel the network has heard"`
	UnknownIMO  []uint32          `json:"unknown_imo,omitempty" jsonschema:"requested IMO numbers matching no vessel the network has heard"`
	UnknownENI  []string          `json:"unknown_eni,omitempty" jsonschema:"requested ENIs matching no vessel the network has heard"`
	Attribution map[string]string `json:"attribution" jsonschema:"attribution required when displaying the rows, by source kind"`
}

func mcpRow(mmsi uint32, v *vessel, now time.Time) mcpVessel {
	r := mcpVessel{MMSI: mmsi, Name: v.Name, Kind: v.Kind, Type: v.ShipType, Seen: v.Seen.UTC().Format(time.RFC3339),
		AgeS: max(int64(now.Sub(v.Seen).Seconds()), 0), Source: v.Source, Station: v.Station}
	if v.ShipType != 0 {
		if v.Kind == "aton" {
			r.TypeName = atonTypeName(v.ShipType)
		} else {
			r.TypeName = shipTypeName(v.ShipType)
		}
	}
	if v.HasPos {
		r.Lat, r.Lon = mcpPtr(v.Lat), mcpPtr(v.Lon)
		r.PositionAt, r.PositionAgeS = v.PosAt.UTC().Format(time.RFC3339), mcpPtr(max(int64(now.Sub(v.PosAt).Seconds()), 0))
	}
	if v.Cog < 360 {
		r.Cog = mcpPtr(v.Cog)
	}
	if v.Sog < 102.3 {
		r.Sog = mcpPtr(v.Sog)
	}
	if validHeading(v.Heading) && hasHull(v.Kind) {
		r.Heading = mcpPtr(v.Heading)
	}
	if v.NavStatus != 15 {
		r.NavStatus, r.NavStatusName = mcpPtr(v.NavStatus), navStatusName(v.NavStatus)
	}
	r.Flag, r.IMO, r.CallSign, r.ENI, r.Destination, r.ETA = servedFlag(mmsi, v.Kind), v.IMO, v.CallSign, v.ENI, v.Destination, etaString(v.ETA)
	if hasHull(v.Kind) {
		if v.Draught > 0 {
			r.Draught = mcpPtr(v.Draught)
		}
		if v.Length > 0 {
			r.Length = mcpPtr(v.Length)
		}
		if v.Beam > 0 {
			r.Beam = mcpPtr(v.Beam)
		}
	}
	return r
}

// mcpCollect walks the cache under the read lock and returns a row for every vessel keep accepts.
func (p *Pipeline) mcpCollect(now time.Time, keep func(uint32, *vessel) bool) []mcpVessel {
	var rows []mcpVessel
	p.vmu.RLock()
	defer p.vmu.RUnlock()
	for mmsi, v := range p.vessels {
		if keep(mmsi, v) {
			rows = append(rows, mcpRow(mmsi, v, now))
		}
	}
	return rows
}

// mcpWithRecord completes a get_vessels answer from the record. Every requested MMSI is looked up, because
// a vessel back from the sweep has not yet resent its particulars. A lookup that fails is an error, never a
// vessel reported as unknown.
func (p *Pipeline) mcpWithRecord(now time.Time, rows []mcpVessel, want map[uint32]int) ([]mcpVessel, error) {
	if p.store == nil || len(want) == 0 {
		return rows, nil
	}
	at := make(map[uint32]int, len(rows))
	for i, r := range rows {
		at[r.MMSI] = i
	}
	mmsis := make([]uint32, 0, len(want))
	for m := range want {
		mmsis = append(mmsis, m)
	}
	recs, err := p.store.find(recordQuery{mmsis: mmsis})
	if err != nil {
		return nil, err
	}
	for _, rec := range recs {
		v := rec.v
		p.vmu.RLock()
		if c := p.vessels[rec.mmsi]; c != nil {
			v = c.state()
			v.merge(rec.v)
		}
		p.vmu.RUnlock()
		if i, ok := at[rec.mmsi]; ok {
			rows[i] = mcpRow(rec.mmsi, v, now)
		} else {
			at[rec.mmsi] = len(rows)
			rows = append(rows, mcpRow(rec.mmsi, v, now))
		}
	}
	return rows, nil
}

// mcpCollectIn is mcpCollect over the vessels placed inside boxes in the last 30 minutes, found through the spatial
// index. Static messages alone keep a vessel cached, so the cache also holds older positions.
func (p *Pipeline) mcpCollectIn(now time.Time, boxes []bbox, keep func(uint32, *vessel) bool) []mcpVessel {
	var rows []mcpVessel
	p.vmu.RLock()
	defer p.vmu.RUnlock()
	p.vesselsIn(boxes, func(mmsi uint32, v *vessel) {
		if now.Sub(v.PosAt) <= vesselTTL && keep(mmsi, v) {
			rows = append(rows, mcpRow(mmsi, v, now))
		}
	})
	return rows
}

// mcpPage sorts, cuts to limit, and credits the sources left on the page.
func mcpPage(rows []mcpVessel, less func(a, b *mcpVessel) bool, limit int) mcpVessels {
	sort.SliceStable(rows, func(i, j int) bool { return less(&rows[i], &rows[j]) })
	total := len(rows)
	if len(rows) > limit {
		rows = rows[:limit]
	}
	if rows == nil {
		rows = []mcpVessel{}
	}
	attribution := map[string]string{}
	for _, r := range rows {
		noteAttribution(attribution, r.Source)
	}
	return mcpVessels{Vessels: rows, Total: total, Truncated: total > len(rows), Attribution: attribution}
}

func newestFirst(a, b *mcpVessel) bool {
	return a.Seen > b.Seen || (a.Seen == b.Seen && a.MMSI < b.MMSI)
}

// ---- checks shared by the tools; every message names the limit and the way past it ----

func mcpLimit(n int) (int, error) {
	switch {
	case n < 0:
		return 0, errors.New("limit must be positive")
	case n == 0:
		return mcpDefaultLimit, nil
	case n > mcpMaxLimit:
		return 0, fmt.Errorf("limit %d exceeds the maximum of %d; narrow the query instead", n, mcpMaxLimit)
	}
	return n, nil
}

func mcpKind(kind string) error {
	switch kind {
	case "", "vessel", "aton", "base", "sar", "gear":
		return nil
	}
	return fmt.Errorf("kind %q is not one of vessel, aton, base, sar, gear", kind)
}

// mcpFlag normalises a flag filter: empty, or two letters upper-cased.
func mcpFlag(f string) (string, error) {
	f = strings.ToUpper(strings.TrimSpace(f))
	if f != "" && (len(f) != 2 || f[0] < 'A' || f[0] > 'Z' || f[1] < 'A' || f[1] > 'Z') {
		return "", fmt.Errorf("flag %q is not a two-letter ISO 3166-1 code", f)
	}
	return f, nil
}

// mcpMatch applies the kind, ship-type, and flag filters. A type code ending in 0 stands for its decade,
// so 70 matches every cargo subtype.
func mcpMatch(kind string, types []uint8, flag string, mmsi uint32, v *vessel) bool {
	if kind != "" && v.Kind != kind {
		return false
	}
	if flag != "" && servedFlag(mmsi, v.Kind) != flag {
		return false
	}
	if len(types) == 0 {
		return true
	}
	for _, t := range types {
		if t == v.ShipType || (t%10 == 0 && t/10 == v.ShipType/10) {
			return true
		}
	}
	return false
}

// mcpCheckBox: the same range and tier rules as /v1/vessels, with messages an assistant can act on.
func mcpCheckBox(cl *Claims, b bbox) error { return mcpCheckBoxes(cl, []bbox{b}) }

func mcpCheckBoxes(cl *Claims, boxes []bbox) error {
	area := 0.0
	for _, b := range boxes {
		if b[0] < -90 || b[2] > 90 || b[1] < -180 || b[3] > 180 {
			return errors.New("bbox out of range: latitudes -90 to 90, longitudes -180 to 180")
		}
		if !cl.allowsBox(b) {
			return errors.New("bbox lies outside the area this token is limited to")
		}
		area += (b[2] - b[0]) * (b[3] - b[1])
	}
	if cl.allowsArea(boxes) {
		return nil
	}
	if cl.Area < 0 {
		return errors.New("this token follows vessels by MMSI only; use get_vessels")
	}
	msg := fmt.Sprintf("bbox covers %.0f square degrees; this key allows %.0f per call. Split the area into smaller calls", area, cl.Area)
	if cl.Role == "anonymous" {
		msg += fmt.Sprintf(", or send a free token from %s as an Authorization: Bearer header for %.0f", mcpTokenURL, personalArea)
	}
	return errors.New(msg)
}

func mcpCheckMMSIs(cl *Claims, mmsis, imos, enis int) error {
	n := mmsis + imos + enis
	if n == 0 {
		return errors.New("give at least one mmsi, imo, or eni")
	}
	if cl.allowsMMSIs(n) {
		return nil
	}
	what := "MMSIs"
	switch {
	case imos > 0 && enis > 0:
		what = "MMSIs, IMO numbers, and ENIs"
	case imos > 0:
		what = "MMSIs and IMO numbers"
	case enis > 0:
		what = "MMSIs and ENIs"
	}
	msg := fmt.Sprintf("%d %s requested; this key allows %d per call. Split the list", n, what, cl.MMSIs)
	if cl.Role == "anonymous" {
		msg += fmt.Sprintf(", or send a free token from %s as an Authorization: Bearer header for %d", mcpTokenURL, personalMMSIs)
	}
	return errors.New(msg)
}

// ---- tools ----

type mcpGetIn struct {
	MMSI []uint32 `json:"mmsi,omitempty" jsonschema:"MMSIs to look up; anonymous calls may pass 10 identifiers per call, a personal token 50"`
	IMO  []uint32 `json:"imo,omitempty" jsonschema:"IMO numbers to look up, counted with mmsi against the same cap; needs a feeder or partner token. Each returns up to 10 vessels that reported it, most recently heard first, and a vessel is found by IMO only once its static data has been heard"`
	ENI  []string `json:"eni,omitempty" jsonschema:"ENIs of inland vessels to look up, counted with mmsi and imo against the same cap. Each returns the vessels that reported it, most recently heard first"`
}

func (p *Pipeline) mcpGetVessels(ctx context.Context, _ *mcp.CallToolRequest, in mcpGetIn) (*mcp.CallToolResult, mcpVessels, error) {
	cl, err := p.mcpCaller(ctx, areaLimitFor, func(o *Claims) error {
		if len(in.IMO) > 0 {
			if err := imoGate(o); err != nil {
				return err
			}
		}
		return mcpCheckMMSIs(o, distinctCount(in.MMSI), distinctCount(in.IMO), distinctCount(in.ENI))
	})
	if err != nil {
		return nil, mcpVessels{}, err
	}
	if len(in.IMO) > 0 {
		if err := imoGate(cl); err != nil {
			return nil, mcpVessels{}, err
		}
		if msg := checkIMOs(in.IMO); msg != "" {
			return nil, mcpVessels{}, errors.New(msg)
		}
	}
	if msg := checkENIs(in.ENI); msg != "" {
		return nil, mcpVessels{}, errors.New(msg)
	}
	// Each vessel's place in the answer: request order with IMOs, then ENIs, after MMSIs, and an IMO's or ENI's vessels most
	// recently heard first. A repeated identifier counts once against the cap, as on /v1/vessels.
	want, imoAt := map[uint32]int{}, map[uint32]int{}
	for i, m := range in.MMSI {
		if _, ok := want[m]; !ok {
			want[m] = i * maxMMSIsPerIMO
		}
	}
	var imos []uint32
	for i, n := range in.IMO {
		if _, ok := imoAt[n]; !ok {
			imoAt[n] = len(in.MMSI) + i
			imos = append(imos, n)
		}
	}
	eniAt := map[string]int{}
	var enis []string
	for i, e := range in.ENI {
		if _, ok := eniAt[e]; !ok {
			eniAt[e] = len(in.MMSI) + len(in.IMO) + i
			enis = append(enis, e)
		}
	}
	if err := mcpCheckMMSIs(cl, len(want), len(imos), len(enis)); err != nil {
		return nil, mcpVessels{}, err
	}
	byIMO, cut, err := p.resolveIMOs(imos)
	var byENI map[string][]record
	if err == nil {
		var cutENI bool
		byENI, cutENI, err = p.resolveENIs(enis)
		cut = cut || cutENI
	}
	if errors.Is(err, errTooManyTerms) {
		return nil, mcpVessels{}, errors.New("too many identifiers for one call; split the list")
	}
	if err != nil {
		log.Printf("store: %v", err)
		return nil, mcpVessels{}, errMCPRecord
	}
	for _, n := range imos {
		for j, rec := range byIMO[n] {
			if _, ok := want[rec.mmsi]; !ok {
				want[rec.mmsi] = imoAt[n]*maxMMSIsPerIMO + j
			}
		}
	}
	for _, e := range enis {
		for j, rec := range byENI[e] {
			if _, ok := want[rec.mmsi]; !ok {
				want[rec.mmsi] = eniAt[e]*maxMMSIsPerENI + j
			}
		}
	}
	now := time.Now()
	var rows []mcpVessel
	p.vmu.RLock()
	for m := range want {
		if v := p.vessels[m]; v != nil {
			rows = append(rows, mcpRow(m, v, now))
		}
	}
	p.vmu.RUnlock()
	rows, err = p.mcpWithRecord(now, rows, want)
	if err != nil {
		log.Printf("store: %v", err)
		return nil, mcpVessels{}, errMCPRecord
	}
	known := map[uint32]bool{} // from every match, not the page: a vessel cut by the row cap is still known
	for _, r := range rows {
		known[r.MMSI] = true
	}
	out := mcpPage(rows, func(a, b *mcpVessel) bool { return want[a.MMSI] < want[b.MMSI] }, mcpMaxLimit)
	out.Truncated = out.Truncated || cut
	pageIMOs := make([]uint32, 0, len(out.Vessels))
	for _, r := range out.Vessels {
		pageIMOs = append(pageIMOs, r.IMO)
	}
	wd := p.wikidataOf(pageIMOs...)
	mmsis := make([]uint32, 0, len(out.Vessels))
	for _, r := range out.Vessels {
		mmsis = append(mmsis, r.MMSI)
	}
	fc := p.fccOf(mmsis...)
	keys := make([]uscgKey, 0, len(out.Vessels))
	for _, r := range out.Vessels {
		k := uscgKey{mmsi: r.MMSI, callsign: r.CallSign, name: r.Name}
		if lic := fc[r.MMSI]; lic != nil {
			k.official = lic.Official
		}
		keys = append(keys, k)
	}
	cg := p.uscgOf(keys...)
	fkeys := make([]fdirKey, 0, len(out.Vessels))
	for _, r := range out.Vessels {
		fkeys = append(fkeys, fdirKey{r.MMSI, r.CallSign, r.Name})
	}
	fd := p.fiskeridirOf(fkeys...)
	caIMOs := make([]uint32, 0, len(out.Vessels))
	caMMSIs := make([]uint32, 0, len(out.Vessels))
	auIMOs := make([]uint32, 0, len(out.Vessels))
	for _, r := range out.Vessels {
		switch flagOf(r.MMSI) {
		case "CA":
			caMMSIs = append(caMMSIs, r.MMSI)
			if r.IMO != 0 {
				caIMOs = append(caIMOs, r.IMO)
			}
		case "AU":
			if r.IMO != 0 {
				auIMOs = append(auIMOs, r.IMO)
			}
		}
	}
	tc := p.tcOf(caIMOs...)
	am := p.amsaOf(auIMOs...)
	is := p.isedOf(caMMSIs...)
	for i, r := range out.Vessels {
		if r.Kind == "gear" {
			continue // no register speaks for gear (serveVessel)
		}
		e := enrichment{wd: wd[r.IMO], cg: cg[r.MMSI], fd: fd[r.MMSI], fc: fc[r.MMSI], callsign: r.CallSign}
		if flagOf(r.MMSI) == "CA" {
			if tcv := tc[r.IMO]; tcv != nil && namesAgree(r.Name, tcv.Name) {
				e.tc = tcv
			}
			e.is = is[r.MMSI]
		}
		if flagOf(r.MMSI) == "AU" {
			if a := am[r.IMO]; a != nil && namesAgree(r.Name, a.Name) {
				e.am = a
			}
		}
		out.Vessels[i].Particulars, out.Vessels[i].Provenance, out.Vessels[i].Sources = mergeParticulars(e)
	}
	for _, m := range in.MMSI {
		if !known[m] {
			out.Unknown = append(out.Unknown, m)
			known[m] = true // listed once
		}
	}
	for _, n := range imos {
		if len(byIMO[n]) == 0 {
			out.UnknownIMO = append(out.UnknownIMO, n)
		}
	}
	for _, e := range enis {
		if len(byENI[e]) == 0 {
			out.UnknownENI = append(out.UnknownENI, e)
		}
	}
	return nil, out, nil
}

// mcpSoleVessel is the MMSI of the one vessel an IMO names (soleVessel), or an error an assistant can act on.
func (p *Pipeline) mcpSoleVessel(cl *Claims, imo uint32, now time.Time) (uint32, error) {
	if err := imoGate(cl); err != nil {
		return 0, err
	}
	if msg := checkIMOs([]uint32{imo}); msg != "" {
		return 0, errors.New(msg)
	}
	byIMO, _, err := p.resolveIMOs([]uint32{imo})
	if err != nil {
		log.Printf("store: %v", err)
		return 0, errMCPRecord
	}
	recs := byIMO[imo]
	if len(recs) == 0 {
		return 0, fmt.Errorf("no vessel reporting IMO %d has been heard", imo)
	}
	if rec, ok := soleVessel(recs, now); ok {
		return rec.mmsi, nil
	}
	names := make([]string, len(recs))
	for i, r := range recs {
		names[i] = fmt.Sprintf("MMSI %d", r.mmsi)
		if name := strings.TrimSpace(r.v.Name); name != "" {
			names[i] += " (" + name + ")"
		}
	}
	return 0, fmt.Errorf("IMO %d names no one vessel: %s report it. Call again with one mmsi", imo, strings.Join(names, ", "))
}

// mcpByIMO is search_vessels_by_name's rows for an IMO number, most recently heard first. cut reports that
// maxMMSIsPerIMO left vessels out.
func (p *Pipeline) mcpByIMO(now time.Time, imo uint32, flag string, box *bbox) (_ []mcpVessel, cut bool, _ error) {
	byIMO, cut, err := p.resolveIMOs([]uint32{imo})
	if err != nil {
		return nil, false, err
	}
	return p.mcpRowsOf(now, byIMO[imo], flag, box), cut, nil
}

// mcpByENI is mcpByIMO for an ENI.
func (p *Pipeline) mcpByENI(now time.Time, eni string, flag string, box *bbox) (_ []mcpVessel, cut bool, _ error) {
	byENI, cut, err := p.resolveENIs([]string{eni})
	if err != nil {
		return nil, false, err
	}
	return p.mcpRowsOf(now, byENI[eni], flag, box), cut, nil
}

// mcpRowsOf is the rows for recs, in their order, that pass the search's flag and box.
func (p *Pipeline) mcpRowsOf(now time.Time, recs []record, flag string, box *bbox) []mcpVessel {
	var rows []mcpVessel
	p.vmu.RLock()
	defer p.vmu.RUnlock()
	for _, rec := range recs {
		v, _ := p.newestState(rec)
		if (flag == "" || servedFlag(rec.mmsi, v.Kind) == flag) && (box == nil || v.HasPos && box.contains(v.Lat, v.Lon)) {
			rows = append(rows, mcpRow(rec.mmsi, v, now))
		}
	}
	return rows
}

// mcpFoundFirst puts the vessels an IMO or ENI found ahead of a search's other matches, each listed once.
func mcpFoundFirst(lookup []mcpVessel, out mcpVessels, limit int) mcpVessels {
	if len(lookup) == 0 {
		return out
	}
	found := map[uint32]bool{}
	for _, r := range lookup {
		found[r.MMSI] = true
	}
	rows := lookup
	total := out.Total + len(lookup)
	for _, r := range out.Vessels {
		if found[r.MMSI] {
			total--
			continue
		}
		rows = append(rows, r)
	}
	out = mcpPage(rows, func(a, b *mcpVessel) bool { return found[a.MMSI] && !found[b.MMSI] }, limit)
	out.Total = max(total, out.Total)
	out.Truncated = out.Total > len(out.Vessels)
	return out
}

type mcpAreaIn struct {
	BBox  mcpBox  `json:"bbox"`
	Kind  string  `json:"kind,omitempty" jsonschema:"only this kind: vessel, aton (aid to navigation), base (base station), sar (search and rescue aircraft or distress beacon), or gear (fishing gear); vessel leaves out distress beacons and gear"`
	Flag  string  `json:"flag,omitempty" jsonschema:"only vessels flying this flag: ISO 3166-1 alpha-2, e.g. NO, FI, MH"`
	Types []uint8 `json:"types,omitempty" jsonschema:"only these ITU ship type codes, e.g. 30 fishing, 36 sailing, 37 pleasure craft, 52 tug, 60 passenger, 70 cargo, 80 tanker; a code ending in 0 matches its decade, so 70 matches 70 to 79"`
	Limit int     `json:"limit,omitempty" jsonschema:"rows to return: default 50, maximum 200"`
}

func (p *Pipeline) mcpFindInArea(ctx context.Context, _ *mcp.CallToolRequest, in mcpAreaIn) (*mcp.CallToolResult, mcpVessels, error) {
	cl, err := p.mcpCaller(ctx, areaLimitFor, func(o *Claims) error { return mcpCheckBox(o, in.BBox.bbox()) })
	if err != nil {
		return nil, mcpVessels{}, err
	}
	limit, err := mcpLimit(in.Limit)
	if err != nil {
		return nil, mcpVessels{}, err
	}
	if err := mcpKind(in.Kind); err != nil {
		return nil, mcpVessels{}, err
	}
	flag, err := mcpFlag(in.Flag)
	if err != nil {
		return nil, mcpVessels{}, err
	}
	b := in.BBox.bbox()
	if err := mcpCheckBox(cl, b); err != nil {
		return nil, mcpVessels{}, err
	}
	mcpCountBoxes(ctx, []bbox{b})
	rows := p.mcpCollectIn(time.Now(), []bbox{b}, func(m uint32, v *vessel) bool {
		return mcpMatch(in.Kind, in.Types, flag, m, v)
	})
	return nil, mcpPage(rows, newestFirst, limit), nil
}

type mcpNearIn struct {
	Lat      *float64 `json:"lat,omitempty" jsonschema:"centre latitude in degrees, paired with lon when the centre is a point"`
	Lon      *float64 `json:"lon,omitempty" jsonschema:"centre longitude, degrees"`
	MMSI     uint32   `json:"mmsi,omitempty" jsonschema:"MMSI of the vessel whose last position is the search centre, instead of lat and lon. Results exclude this vessel"`
	RadiusNM float64  `json:"radius_nm,omitempty" jsonschema:"search radius in nautical miles: default 10, maximum 50"`
	Kind     string   `json:"kind,omitempty" jsonschema:"only this kind: vessel, aton, base, sar, or gear; vessel leaves out distress beacons and gear"`
	Flag     string   `json:"flag,omitempty" jsonschema:"only vessels flying this flag: ISO 3166-1 alpha-2, e.g. NO, FI, MH"`
	Types    []uint8  `json:"types,omitempty" jsonschema:"only these ITU ship type codes; a code ending in 0 matches its decade"`
	Limit    int      `json:"limit,omitempty" jsonschema:"rows to return: default 50, maximum 200"`
}

func (p *Pipeline) mcpFindNear(ctx context.Context, _ *mcp.CallToolRequest, in mcpNearIn) (*mcp.CallToolResult, mcpVessels, error) {
	// The centre of a search around a vessel is known only after the lookup, so an allowance is chosen by
	// whether it reads by area at all, and the area of a point's circle when the call gives the point.
	cl, err := p.mcpCaller(ctx, areaLimitFor, func(o *Claims) error {
		radius := in.RadiusNM
		if radius == 0 {
			radius = mcpDefaultRadiusNM
		}
		if in.Lat != nil && in.Lon != nil && radius > 0 && radius <= mcpMaxRadiusNM && math.Abs(*in.Lat) <= 90 && math.Abs(*in.Lon) <= 180 {
			return mcpCheckBoxes(o, radiusBoxes(*in.Lat, *in.Lon, radius))
		}
		if o.Area < 0 {
			return errors.New("this token follows vessels by MMSI only; use get_vessels")
		}
		return nil
	})
	if err != nil {
		return nil, mcpVessels{}, err
	}
	limit, err := mcpLimit(in.Limit)
	if err != nil {
		return nil, mcpVessels{}, err
	}
	if err := mcpKind(in.Kind); err != nil {
		return nil, mcpVessels{}, err
	}
	flag, err := mcpFlag(in.Flag)
	if err != nil {
		return nil, mcpVessels{}, err
	}
	radius := in.RadiusNM
	switch {
	case radius == 0:
		radius = mcpDefaultRadiusNM
	case radius < 0:
		return nil, mcpVessels{}, errors.New("radius_nm must be positive")
	case radius > mcpMaxRadiusNM:
		return nil, mcpVessels{}, fmt.Errorf("radius_nm %g exceeds the maximum of %g; use find_vessels_in_area for a wider view", radius, mcpMaxRadiusNM)
	}
	var lat, lon float64
	switch {
	case in.MMSI != 0 && (in.Lat != nil || in.Lon != nil):
		return nil, mcpVessels{}, errors.New("give lat and lon, or mmsi, not both")
	case in.MMSI != 0:
		p.vmu.RLock()
		v := p.vessels[in.MMSI]
		known, hasPos := v != nil, v != nil && v.HasPos // copied under the lock; updateVessel mutates v after it
		if hasPos {
			lat, lon = v.Lat, v.Lon
		}
		p.vmu.RUnlock()
		if !hasPos && p.store != nil { // centred on the last position the network heard, as get_vessels reports it
			rec, ok, err := p.store.get(in.MMSI)
			if err != nil {
				log.Printf("store: %v", err)
				return nil, mcpVessels{}, errMCPRecord
			}
			if ok {
				known = true
				if rec.v.HasPos {
					hasPos, lat, lon = true, rec.v.Lat, rec.v.Lon
				}
			}
		}
		if !known && p.store != nil {
			return nil, mcpVessels{}, fmt.Errorf("vessel %d has never been heard", in.MMSI)
		}
		if !known {
			return nil, mcpVessels{}, fmt.Errorf("vessel %d has not been heard in the last 30 minutes", in.MMSI)
		}
		if !hasPos {
			return nil, mcpVessels{}, fmt.Errorf("vessel %d has been heard but has sent no position", in.MMSI)
		}
	case in.Lat != nil && in.Lon != nil:
		lat, lon = *in.Lat, *in.Lon
		if math.Abs(lat) > 90 || math.Abs(lon) > 180 {
			return nil, mcpVessels{}, errors.New("lat must be -90 to 90 and lon -180 to 180")
		}
	default:
		return nil, mcpVessels{}, errors.New("give lat and lon, or mmsi")
	}
	boxes := radiusBoxes(lat, lon, radius)
	if err := mcpCheckBoxes(cl, boxes); err != nil {
		// Around a vessel, the allowance was chosen before its centre was known. Another of the token's
		// allowances may admit the circle: it is charged too, as the call would have been charged had it chosen it.
		alt, msg := choose(cl, func(o *Claims) string {
			if err := mcpCheckBoxes(o, boxes); err != nil {
				return err.Error()
			}
			return ""
		})
		if msg != "" {
			return nil, mcpVessels{}, err
		}
		if err := p.mcpCharge(ctx, alt, areaLimitFor); err != nil {
			return nil, mcpVessels{}, err
		}
		cl = alt
	}
	mcpCountBoxes(ctx, boxes)
	rows := p.mcpCollectIn(time.Now(), boxes, func(m uint32, v *vessel) bool {
		return m != in.MMSI && mcpMatch(in.Kind, in.Types, flag, m, v) && nm(lat, lon, v.Lat, v.Lon) <= radius
	})
	for i := range rows {
		r := &rows[i]
		r.DistanceNM = mcpPtr(math.Round(nm(lat, lon, *r.Lat, *r.Lon)*10) / 10)
		r.Bearing = mcpPtr(math.Round(bearing(lat, lon, *r.Lat, *r.Lon)))
	}
	return nil, mcpPage(rows, func(a, b *mcpVessel) bool {
		return *a.DistanceNM < *b.DistanceNM || (*a.DistanceNM == *b.DistanceNM && a.MMSI < b.MMSI)
	}, limit), nil
}

// radiusBoxes bounds the circle so the cache walk and the tier check see boxes. A circle across the
// antimeridian is two boxes, one on each side, whose areas sum to the unwrapped box's. A 50 NM circle is
// under 3 square degrees at the equator and under 10 at 80° latitude, inside every tier.
func radiusBoxes(lat, lon, radiusNM float64) []bbox {
	dLat := radiusNM / 60
	south, north := max(lat-dLat, -90), min(lat+dLat, 90)
	dLon := 180.0
	if c := math.Cos(lat * math.Pi / 180); c > 1e-6 {
		dLon = min(radiusNM/(60*c), 180)
	}
	west, east := lon-dLon, lon+dLon
	switch {
	case dLon >= 180:
		return []bbox{{south, -180, north, 180}}
	case west < -180:
		return []bbox{{south, -180, north, east}, {south, west + 360, north, 180}}
	case east > 180:
		return []bbox{{south, west, north, 180}, {south, -180, north, east - 360}}
	}
	return []bbox{{south, west, north, east}}
}

func inAny(boxes []bbox, lat, lon float64) bool {
	for _, b := range boxes {
		if b.contains(lat, lon) {
			return true
		}
	}
	return false
}

// bearing is the initial great-circle bearing from point 1 to point 2, degrees true.
func bearing(lat1, lon1, lat2, lon2 float64) float64 {
	φ1, φ2 := lat1*math.Pi/180, lat2*math.Pi/180
	dλ := (lon2 - lon1) * math.Pi / 180
	y := math.Sin(dλ) * math.Cos(φ2)
	x := math.Cos(φ1)*math.Sin(φ2) - math.Sin(φ1)*math.Cos(φ2)*math.Cos(dλ)
	return math.Mod(math.Atan2(y, x)*180/math.Pi+360, 360)
}

type mcpNameIn struct {
	Name  string  `json:"name" jsonschema:"text to find in the vessel name, at least 2 characters, case-insensitive; with a feeder or partner token, IMO followed by an IMO number finds that IMO; with or without a token, ENI followed by an eight-digit ENI finds that ENI"`
	BBox  *mcpBox `json:"bbox,omitempty" jsonschema:"only vessels whose last position is inside this box"`
	Flag  string  `json:"flag,omitempty" jsonschema:"only vessels flying this flag: ISO 3166-1 alpha-2, e.g. NO, FI, MH"`
	Limit int     `json:"limit,omitempty" jsonschema:"rows to return: default 50, maximum 200"`
}

func (p *Pipeline) mcpSearchByName(ctx context.Context, _ *mcp.CallToolRequest, in mcpNameIn) (*mcp.CallToolResult, mcpVessels, error) {
	cl, _ := choose(mcpClaims(ctx), func(o *Claims) string { // a search is not charged beyond the request limit
		if _, explicit := imoQuery(strings.ToUpper(strings.TrimSpace(in.Name))); explicit && imoGate(o) != nil {
			return errIMOTier.Error()
		}
		if in.BBox != nil {
			if err := mcpCheckBox(o, in.BBox.bbox()); err != nil {
				return err.Error()
			}
		}
		return ""
	})
	limit, err := mcpLimit(in.Limit)
	if err != nil {
		return nil, mcpVessels{}, err
	}
	q := strings.ToUpper(strings.TrimSpace(in.Name))
	if len([]rune(q)) < 2 {
		return nil, mcpVessels{}, errors.New("name needs at least 2 characters")
	}
	imo, explicit := imoQuery(q)
	if err := imoGate(cl); err != nil {
		if explicit {
			return nil, mcpVessels{}, err
		}
		imo = 0
	}
	eni, eniExplicit := eniQuery(q) // no tier gate
	explicit = explicit || eniExplicit
	flag, err := mcpFlag(in.Flag)
	if err != nil {
		return nil, mcpVessels{}, err
	}
	var box *bbox
	if in.BBox != nil {
		b := in.BBox.bbox()
		if err := mcpCheckBox(cl, b); err != nil {
			return nil, mcpVessels{}, err
		}
		box = &b
	}
	now := time.Now()
	var byID []mcpVessel
	var cut bool
	if imo != 0 {
		if byID, cut, err = p.mcpByIMO(now, imo, flag, box); err != nil {
			log.Printf("store: %v", err)
			return nil, mcpVessels{}, errMCPRecord
		}
	}
	if eni != "" {
		if byID, cut, err = p.mcpByENI(now, eni, flag, box); err != nil {
			log.Printf("store: %v", err)
			return nil, mcpVessels{}, errMCPRecord
		}
	}
	if explicit {
		out := mcpPage(byID, func(a, b *mcpVessel) bool { return false }, limit)
		out.Truncated = out.Truncated || cut
		return nil, out, nil
	}
	// Sorted as the record's search column is, so a page read from the record keeps its order.
	byName := func(a, b *mcpVessel) bool {
		an, bn := strings.ToUpper(strings.TrimSpace(a.Name)), strings.ToUpper(strings.TrimSpace(b.Name))
		return an < bn || (an == bn && a.MMSI < b.MMSI)
	}
	if p.store == nil {
		// The same normalization the record's search column gets, so a replay answers as the record
		// would; a punctuation-only query matches nothing there too.
		key := searchKey(q)
		rows := p.mcpCollect(now, func(m uint32, v *vessel) bool {
			if key == "" || !strings.Contains(searchKey(v.Name), key) || (flag != "" && servedFlag(m, v.Kind) != flag) {
				return false
			}
			return box == nil || (v.HasPos && box.contains(v.Lat, v.Lon))
		})
		out := mcpFoundFirst(byID, mcpPage(rows, byName, limit), limit)
		out.Truncated = out.Truncated || cut
		return nil, out, nil
	}
	// With the record, it answers alone: it holds every vessel the cache does, give or take the last
	// second's first reports, and each row is merged with the cache so the newer state wins.
	rq := recordQuery{contains: q, flag: flag, byName: true, limit: limit}
	if box != nil {
		rq.boxes, rq.hasPos = []bbox{*box}, true
	}
	recs, err := p.store.find(rq)
	var total int
	if err == nil {
		total, err = p.store.count(rq)
	}
	if err != nil {
		log.Printf("store: %v", err)
		return nil, mcpVessels{}, errMCPRecord
	}
	var rows []mcpVessel
	p.vmu.RLock()
	for _, rec := range recs {
		v, _ := p.newestState(rec)
		if box != nil && !box.contains(v.Lat, v.Lon) {
			total-- // the vessel has moved out of the box since the record was written
			continue
		}
		rows = append(rows, mcpRow(rec.mmsi, v, now))
	}
	p.vmu.RUnlock()
	out := mcpPage(rows, byName, limit)
	out.Total = max(total, out.Total)
	out.Truncated = out.Total > len(out.Vessels)
	out = mcpFoundFirst(byID, out, limit)
	out.Truncated = out.Truncated || cut
	return nil, out, nil
}

var errMCPRecord = errors.New("the vessel record is unavailable; try again shortly")

type mcpCoverageIn struct {
	BBox    *mcpBox `json:"bbox,omitempty" jsonschema:"area for station coverage and vessel counts"`
	Station string  `json:"station,omitempty" jsonschema:"station ID for station-specific statistics"`
	MaxAge  string  `json:"max_age,omitempty" jsonschema:"count vessels heard within this long, network-wide and in bbox, instead of the last 30 minutes: a duration such as 6h, 24h, or 7d, or all for every vessel the network has heard"`
}

type mcpSource struct {
	Kind             string    `json:"kind"`
	Description      string    `json:"description,omitempty"`
	Vessels          int       `json:"vessels" jsonschema:"distinct vessels whose positions this source's stations heard in the last 30 minutes, up to about 7 minutes behind"`
	VesselsExclusive int       `json:"vessels_exclusive" jsonschema:"of those, heard by no other source"`
	Events24h        int64     `json:"events_24h"`
	LastAgeS         int64     `json:"last_age_s" jsonschema:"seconds since the source last delivered a message"`
	Delay            *mcpDelay `json:"delay,omitempty" jsonschema:"seconds from broadcast to arrival over the last position reports from this source"`
	License          string    `json:"license"`
	Attribution      string    `json:"attribution"`
}

type mcpDelay struct {
	P50 float64 `json:"p50" jsonschema:"median delay in seconds"`
	P99 float64 `json:"p99" jsonschema:"99th percentile delay in seconds"`
}

type mcpStation struct {
	Station   string  `json:"station"`
	Source    string  `json:"source"`
	Vessels   int     `json:"vessels" jsonschema:"distinct vessels whose positions the station heard in the last 30 minutes, its own left out, up to about 7 minutes behind"`
	Events24h int64   `json:"events_24h"`
	LastAgeS  int64   `json:"last_age_s"`
	BBox      *mcpBox `json:"bbox,omitempty" jsonschema:"extent of the positions this station has heard since the server last started; absent until it hears one"`
}

type mcpStationCounts struct {
	Total  int `json:"total"`
	Active int `json:"active" jsonschema:"heard within the last 5 minutes"`
}

type mcpVesselCounts struct {
	Total        int  `json:"total" jsonschema:"every vessel the network has heard"`
	Active       int  `json:"active" jsonschema:"vessels heard in the last 30 minutes"`
	WithPosition int  `json:"with_position" jsonschema:"of the active vessels, those with a position"`
	Heard        *int `json:"heard,omitempty" jsonschema:"vessels heard within max_age; present when max_age is given"`
	New          *int `json:"new,omitempty" jsonschema:"vessels first heard within max_age; present when max_age is a duration"`
}

type mcpArea struct {
	BBox     mcpBox       `json:"bbox"`
	Vessels  int          `json:"vessels" jsonschema:"vessels whose last known position is inside the box, heard in the last 30 minutes or within max_age"`
	Stations []mcpStation `json:"stations" jsonschema:"stations whose heard extent overlaps the box"`
}

type mcpCoverage struct {
	Time            string           `json:"time"`
	Summary         string           `json:"summary"`
	Sources         []mcpSource      `json:"sources"`
	Stations        mcpStationCounts `json:"stations"`
	Vessels         mcpVesselCounts  `json:"vessels"`
	EventsPerSecond float64          `json:"events_per_second"`
	Area            *mcpArea         `json:"area,omitempty"`
	Station         *mcpStation      `json:"station,omitempty"`
	Note            string           `json:"note,omitempty"`
}

// sourceDescriptions tells an assistant what each source kind is. Kinds without an entry still appear.
var sourceDescriptions = map[string]string{
	"kystverket":   "Norwegian Coastal Administration open feed: the Norwegian coast, raw NMEA",
	"barentswatch": "BarentsWatch: the Norwegian coast, offshore, and Svalbard, including satellite receivers",
	"digitraffic":  "Fintraffic Digitraffic: the Finnish coast and lakes",
	"aisstream":    "aisstream.io: worldwide aggregate, best effort",
	"aishub":       "AISHub: worldwide aggregate snapshot and the network's largest source; about a minute behind, see delay",
	"udp":          "volunteer receivers sending raw NMEA over UDP, unauthenticated",
	"mmsi":         "volunteer receivers identified by their own vessel's MMSI, unauthenticated",
	"station":      "volunteer receivers and peers feeding with a token, over MQTT, HTTP, /v1/stream, or a UDP port of their own",
	"peer":         "volunteer receivers served by this node's hub, Open Waters",
}

func mcpStationRow(r stationRow) mcpStation {
	s := mcpStation{Station: r.Station, Source: r.Source, Vessels: r.Vessels, Events24h: r.Events["last_24h"], LastAgeS: r.LastAgeS}
	if r.BBox != nil {
		s.BBox = &mcpBox{r.BBox[0], r.BBox[1], r.BBox[2], r.BBox[3]}
	}
	return s
}

func (p *Pipeline) mcpGetCoverage(_ context.Context, _ *mcp.CallToolRequest, in mcpCoverageIn) (*mcp.CallToolResult, mcpCoverage, error) {
	now := time.Now()
	var maxAge time.Duration
	if in.MaxAge != "" {
		var err error
		if maxAge, err = mcpMaxAge(in.MaxAge); err != nil {
			return nil, mcpCoverage{}, err
		}
		if p.store == nil {
			return nil, mcpCoverage{}, errors.New("max_age needs the vessel record, which this server is running without")
		}
	}
	counts, vbs := p.rollups(now)
	rows := p.stations.rows(now, counts)
	out := mcpCoverage{Time: now.UTC().Format(time.RFC3339), Stations: mcpStationCounts{Total: len(rows)}}

	age := map[string]int64{}
	for _, r := range rows {
		if r.LastAgeS < int64(stationActive.Seconds()) {
			out.Stations.Active++
		}
		k := sourceKind(r.Source)
		if a, ok := age[k]; !ok || r.LastAgeS < a {
			age[k] = r.LastAgeS
		}
	}
	vbs = maps.Clone(vbs)
	if vbs == nil {
		vbs = map[string][2]int{}
	}
	for _, k := range p.usage.sourceNames(now) {
		if _, ok := vbs[k]; !ok {
			vbs[k] = [2]int{}
		}
	}
	for k, vs := range vbs {
		a, ok := age[k]
		if !ok {
			a = int64(now.Sub(bootTime).Seconds())
		}
		src := mcpSource{Kind: k, Description: sourceDescriptions[k], Vessels: vs[0], VesselsExclusive: vs[1],
			Events24h: p.usage.source(k).sum(now, 24), LastAgeS: a, License: licenseOf(k), Attribution: attributionOf(k)}
		if d := p.delays.snapshot(k); d != nil {
			src.Delay = &mcpDelay{P50: d["p50"].(float64), P99: d["p99"].(float64)}
		}
		out.Sources = append(out.Sources, src)
	}
	sort.Slice(out.Sources, func(i, j int) bool {
		return out.Sources[i].Vessels > out.Sources[j].Vessels || (out.Sources[i].Vessels == out.Sources[j].Vessels && out.Sources[i].Kind < out.Sources[j].Kind)
	})
	if out.Sources == nil {
		out.Sources = []mcpSource{}
	}

	var box *bbox
	if in.BBox != nil {
		b := in.BBox.bbox()
		if b[0] < -90 || b[2] > 90 || b[1] < -180 || b[3] > 180 {
			return nil, mcpCoverage{}, errors.New("bbox out of range: latitudes -90 to 90, longitudes -180 to 180")
		}
		box = &b
		out.Area = &mcpArea{BBox: mcpBox{b[0], b[1], b[2], b[3]}, Stations: []mcpStation{}}
		for _, r := range rows {
			if r.BBox != nil && r.BBox[0] <= b[2] && r.BBox[2] >= b[0] && r.BBox[1] <= b[3] && r.BBox[3] >= b[1] {
				out.Area.Stations = append(out.Area.Stations, mcpStationRow(r))
			}
		}
	}
	p.vmu.RLock()
	out.Vessels.Active = len(p.vessels)
	for _, v := range p.vessels {
		if v.HasPos {
			out.Vessels.WithPosition++
			if box != nil && box.contains(v.Lat, v.Lon) {
				out.Area.Vessels++
			}
		}
	}
	p.vmu.RUnlock()
	out.Vessels.Total = p.vesselTotal(out.Vessels.Active)
	if in.MaxAge != "" {
		if err := p.mcpCountWithin(&out, box, now, maxAge); err != nil {
			log.Printf("store: %v", err)
			return nil, mcpCoverage{}, errMCPRecord
		}
	}

	if in.Station != "" {
		for _, r := range rows {
			if r.Station == in.Station {
				out.Station = mcpPtr(mcpStationRow(r))
			}
		}
		if out.Station == nil && p.seriesPending(counts) {
			out.Note = fmt.Sprintf("station %q has not been heard since the server started, and the stations heard before it are not loaded yet; try again shortly", in.Station)
		} else if out.Station == nil {
			out.Note = fmt.Sprintf("station %q has not been heard recently", in.Station)
		}
	}

	p.rate.mu.Lock()
	out.EventsPerSecond = math.Round(p.rate.perSec*10) / 10
	p.rate.mu.Unlock()
	out.Summary = fmt.Sprintf("%d vessels with a position, heard by %d active stations across %d sources, %.0f messages/s; %d vessels heard in all",
		out.Vessels.WithPosition, out.Stations.Active, len(out.Sources), out.EventsPerSecond, out.Vessels.Total)
	within := ""
	if out.Vessels.Heard != nil {
		within = " heard within " + in.MaxAge
		out.Summary += fmt.Sprintf("; %d vessels%s", *out.Vessels.Heard, within)
		if out.Vessels.New != nil {
			out.Summary += fmt.Sprintf(", %d of them heard for the first time", *out.Vessels.New)
		}
	}
	if out.Area != nil {
		out.Summary += fmt.Sprintf("; %d vessels%s and %d stations in the requested box", out.Area.Vessels, within, len(out.Area.Stations))
	}
	if _, srcs := p.rollups(now); srcs == nil {
		out.Summary += "; per-source vessel counts are unavailable right now, so a source's 0 says nothing about its traffic"
	}
	return nil, out, nil
}

// mcpCountWithin counts from the record the vessels heard within age, network-wide and in box, and those
// first heard within it. For all, heard is every vessel, and new is left out.
func (p *Pipeline) mcpCountWithin(out *mcpCoverage, box *bbox, now time.Time, age time.Duration) error {
	// The writer flushes once a second. Flushing first writes the vessels the cache heard since, so a wider
	// max_age never counts fewer vessels than the default.
	if err := p.flushStore(); err != nil {
		return err
	}
	cut := ageCutoff(now, age)
	heard := out.Vessels.Total
	if age != ageAll {
		var err error
		if heard, err = p.store.count(recordQuery{since: cut}); err != nil {
			return err
		}
		fresh, err := p.store.countFirstSeen(cut)
		if err != nil {
			return err
		}
		out.Vessels.New = &fresh
	}
	out.Vessels.Heard = &heard
	if box != nil {
		n, err := p.store.count(recordQuery{boxes: []bbox{*box}, since: cut, hasPos: true})
		if err != nil {
			return err
		}
		out.Area.Vessels = n
	}
	return nil
}

// mcpMaxAge reads get_coverage's max_age: what /v1/vessels takes for max_age, and whole days such as 7d.
func mcpMaxAge(s string) (time.Duration, error) {
	if d, ok := strings.CutSuffix(s, "d"); ok {
		if n, err := strconv.ParseUint(d, 10, 16); err == nil && n > 0 {
			return time.Duration(n) * 24 * time.Hour, nil
		}
	}
	if age, _, msg := parseMaxAge(s); msg == "" {
		return age, nil
	}
	return 0, errors.New("max_age: a duration such as 6h, 24h, or 7d, or all")
}

// ---- labels, so a reader never has to decode ITU tables ----

var navStatusNames = [...]string{"Under way using engine", "At anchor", "Not under command", "Restricted manoeuvrability",
	"Constrained by her draught", "Moored", "Aground", "Engaged in fishing", "Under way sailing",
	"Reserved (HSC)", "Reserved (WIG)", "Power-driven vessel towing astern", "Power-driven vessel pushing ahead or towing alongside",
	"Reserved", "AIS-SART, MOB-AIS, or EPIRB-AIS", ""}

func navStatusName(s uint8) string {
	if int(s) < len(navStatusNames) {
		return navStatusNames[s]
	}
	return ""
}

// shipTypeName expands an ITU-R M.1371 ship and cargo type code. The tens digit is the class; for the
// hazard-carrying classes the units digit is the IMO hazard category.
func shipTypeName(t uint8) string {
	hazard := func(base string) string {
		switch t % 10 {
		case 1, 2, 3, 4:
			return fmt.Sprintf("%s, hazardous category %c", base, 'A'+rune(t%10-1))
		case 9:
			return base + ", no additional information"
		}
		return base
	}
	switch t / 10 {
	case 2:
		return hazard("Wing in ground")
	case 3:
		return [...]string{"Fishing", "Towing", "Towing, length over 200 m or breadth over 25 m", "Dredging or underwater operations",
			"Diving operations", "Military operations", "Sailing", "Pleasure craft", "Reserved", "Reserved"}[t%10]
	case 4:
		return hazard("High-speed craft")
	case 5:
		return [...]string{"Pilot vessel", "Search and rescue vessel", "Tug", "Port tender", "Anti-pollution vessel",
			"Law enforcement", "Spare", "Spare", "Medical transport", "Noncombatant ship"}[t%10]
	case 6:
		return hazard("Passenger")
	case 7:
		return hazard("Cargo")
	case 8:
		return hazard("Tanker")
	case 9:
		return hazard("Other")
	}
	return "Reserved"
}

var atonTypeNames = [...]string{"Not specified", "Reference point", "RACON", "Fixed offshore structure", "Spare",
	"Light, without sectors", "Light, with sectors", "Leading light, front", "Leading light, rear",
	"Beacon, cardinal N", "Beacon, cardinal E", "Beacon, cardinal S", "Beacon, cardinal W",
	"Beacon, port hand", "Beacon, starboard hand", "Beacon, preferred channel port hand", "Beacon, preferred channel starboard hand",
	"Beacon, isolated danger", "Beacon, safe water", "Beacon, special mark",
	"Cardinal mark N", "Cardinal mark E", "Cardinal mark S", "Cardinal mark W",
	"Port hand mark", "Starboard hand mark", "Preferred channel port hand", "Preferred channel starboard hand",
	"Isolated danger", "Safe water", "Special mark", "Light vessel, LANBY, or rig"}

func atonTypeName(t uint8) string {
	if int(t) < len(atonTypeNames) {
		return atonTypeNames[t]
	}
	return ""
}
