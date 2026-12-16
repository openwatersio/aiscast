package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BertoldVdb/go-ais"
	"github.com/coder/websocket"
)

// inlandFor is the inland static message for mmsi reporting eni.
func inlandFor(t *testing.T, mmsi uint32, eni string) ais.BinaryBroadcastMessage {
	t.Helper()
	m := inlandFixture(t)
	m.UserID = mmsi
	m.BinaryData = append([]byte(nil), m.BinaryData...)
	for i := range 8 {
		for b := range 6 {
			m.BinaryData[i*6+b] = (eni[i] >> (5 - b)) & 1
		}
	}
	return m
}

// heardENI folds a position and an inland static message naming eni for mmsi as received age ago, and flushes them.
func heardENI(t *testing.T, p *Pipeline, mmsi uint32, eni string, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age).Truncate(time.Second)
	p.ingestPacket("kystverket", "kystverket", at, at, posReport(mmsi, 51.9, 4.4))
	p.ingestPacket("kystverket", "kystverket", at.Add(time.Second), at.Add(time.Second), inlandFor(t, mmsi, eni))
	if p.store != nil {
		p.flushStore()
	}
}

// eniScene is a record holding MMSI 244650946 with ENI 02103547 and MMSI 244650947 with ENI 04812030.
func eniScene(t *testing.T) *Pipeline {
	t.Helper()
	p, _ := trackPipeline(t)
	httpLimit = newLimiter("http", httpLimit.max) // package-level, so requests otherwise accumulate across tests
	heardENI(t, p, 244650946, "02103547", time.Minute)
	heardENI(t, p, 244650947, "04812030", time.Minute)
	return p
}

func TestENILookup(t *testing.T) {
	p := eniScene(t)
	noAuth = false
	defer func() { noAuth = true }()
	heardIMO(p, 244650948, 0, "THIRD", time.Minute)

	fc := getFC(t, p, "/v1/vessels?eni=02103547")
	if got := ids(fc); !slices.Equal(got, []uint32{244650946}) || fc.Features[0].Properties["eni"] != "02103547" || fc.Truncated {
		t.Errorf("one eni: %v %v", got, fc.Features)
	}
	if got := ids(getFC(t, p, "/v1/vessels?eni=02103547,04812030")); !sameIDs(got, 244650946, 244650947) {
		t.Errorf("two enis: %v", got)
	}
	if got := ids(getFC(t, p, "/v1/vessels?eni=02103547&eni=04812030")); !sameIDs(got, 244650946, 244650947) {
		t.Errorf("repeated eni parameter: %v", got)
	}
	if fc := getFC(t, p, "/v1/vessels?eni=99999999"); len(fc.Features) != 0 {
		t.Errorf("unknown eni: %v", ids(fc))
	}
	if got := ids(getFC(t, p, "/v1/vessels?eni=02103547&mmsi=244650948")); !sameIDs(got, 244650946, 244650948) {
		t.Errorf("eni with mmsi: %v", got)
	}
}

// The identifiers and the box are ORed, as imo and bbox are.
func TestENILookupORsTheOtherFilters(t *testing.T) {
	p := eniScene(t)
	noAuth = false
	defer func() { noAuth = true }()
	heardIMO(p, 244650948, 9241061, "THIRD", time.Minute) // at 59.9, 10.7, away from the ENI's vessels
	if got := ids(getFC(t, p, "/v1/vessels?eni=02103547&bbox=59,10,61,11")); !sameIDs(got, 244650946, 244650948) {
		t.Errorf("eni with a box that holds another vessel: %v", got)
	}
	_, feeder, _ := imoTokens(t, p)
	if got := ids(getFC(t, p, withKey("/v1/vessels?eni=02103547&imo=9241061", feeder))); !sameIDs(got, 244650946, 244650948) {
		t.Errorf("eni with imo: %v", got)
	}
}

func TestENILookupRefusesABadNumber(t *testing.T) {
	p := eniScene(t)
	for _, q := range []string{"eni=2103547", "eni=0210354A", "eni=", "eni=00000000", "eni=02103547,x", "eni=&eni=02103547", "eni=021035471"} {
		w := get(t, p, "/v1/vessels?"+q)
		if w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != eniRule {
			t.Errorf("%s: %d %q", q, w.Code, w.Body)
		}
	}
}

func TestENICountsAgainstTheVesselCap(t *testing.T) {
	p := eniScene(t)
	noAuth = false
	defer func() { noAuth = true }()
	list := func(n int) string {
		enis := make([]string, n)
		for i := range enis {
			enis[i] = fmt.Sprintf("%08d", i+1)
		}
		return strings.Join(enis, ",")
	}
	if w := get(t, p, "/v1/vessels?eni="+list(anonMMSIs)); w.Code != 200 {
		t.Errorf("at the cap: %d %s", w.Code, w.Body)
	}
	if w := get(t, p, "/v1/vessels?eni="+list(anonMMSIs+1)); w.Code != 400 || !strings.Contains(w.Body.String(), "too many mmsi, imo, and eni") {
		t.Errorf("past the cap: %d %s", w.Code, w.Body)
	}
	// a repeated ENI counts once
	if w := get(t, p, "/v1/vessels?eni="+list(anonMMSIs)+",00000001&eni=00000002"); w.Code != 200 {
		t.Errorf("repeated: %d %s", w.Code, w.Body)
	}
	// and it shares the cap with MMSIs and IMOs
	if w := get(t, p, "/v1/vessels?mmsi=1&eni="+list(anonMMSIs)); w.Code != 400 {
		t.Errorf("mmsi and eni past the cap: %d %s", w.Code, w.Body)
	}
}

func TestENIPlaceholderIsCapped(t *testing.T) {
	p, _ := trackPipeline(t)
	for i := range uint32(maxMMSIsPerENI + 2) {
		heardENI(t, p, 244000100+i, "12345678", time.Duration(maxMMSIsPerENI+2-i)*time.Hour)
	}
	fc := getFC(t, p, "/v1/vessels?eni=12345678")
	got := ids(fc)
	if len(got) != maxMMSIsPerENI || !fc.Truncated || !slices.Contains(got, 244000100+maxMMSIsPerENI+1) || slices.Contains(got, 244000100) || slices.Contains(got, 244000101) {
		t.Errorf("placeholder: %v %v", got, fc.Truncated)
	}
}

func TestMCPENIPlaceholderIsCapped(t *testing.T) {
	p, _ := trackPipeline(t)
	for i := range uint32(maxMMSIsPerENI + 2) {
		heardENI(t, p, 244000100+i, "12345678", time.Duration(maxMMSIsPerENI+2-i)*time.Hour)
	}
	var out mcpVessels
	if msg := mcpCall(t, mcpClient(t, p), "get_vessels", map[string]any{"eni": []string{"12345678"}}, &out); msg != "" {
		t.Fatalf("placeholder: %q", msg)
	}
	if len(out.Vessels) != maxMMSIsPerENI || !out.Truncated {
		t.Errorf("placeholder: %d vessels, truncated %v", len(out.Vessels), out.Truncated)
	}
}

func TestENIFollowsAChange(t *testing.T) {
	p := eniScene(t)
	at := time.Now()
	p.ingestPacket("kystverket", "kystverket", at, at, inlandFor(t, 244650946, "04812031"))
	check := func(when string) {
		t.Helper()
		if fc := getFC(t, p, "/v1/vessels?eni=02103547"); len(fc.Features) != 0 {
			t.Errorf("%s: the old eni still finds %v", when, ids(fc))
		}
		if got := ids(getFC(t, p, "/v1/vessels?eni=04812031")); !slices.Equal(got, []uint32{244650946}) {
			t.Errorf("%s: the new eni finds %v", when, got)
		}
	}
	check("before a flush")
	mustFlush(t, p)
	check("after a flush")
}

func TestENISearch(t *testing.T) {
	p := eniScene(t)
	noAuth = false
	defer func() { noAuth = true }()
	heardIMO(p, 21035471, 0, "PREFIX MATCH", 0)  // MMSI 021035471, a coast station, starts with the ENI's digits
	heardIMO(p, 210354700, 0, "SEVEN DIGITS", 0) // the first MMSI a seven-digit 2103547 covers
	for _, q := range []string{"ENI%2002103547", "eni02103547", "Eni%2002103547"} {
		if got := ids(getFC(t, p, "/v1/vessels?q="+q)); !slices.Equal(got, []uint32{244650946}) {
			t.Errorf("%s: %v", q, got)
		}
	}
	// a bare eight digits lists the ENI's vessels, then the MMSI prefix matches
	if got := ids(getFC(t, p, "/v1/vessels?q=02103547")); !slices.Equal(got, []uint32{244650946, 21035471}) {
		t.Errorf("bare eight digits: %v", got)
	}
	// seven digits are no ENI, so nothing is added
	if got := ids(getFC(t, p, "/v1/vessels?q=2103547")); !slices.Equal(got, []uint32{210354700}) {
		t.Errorf("seven digits: %v", got)
	}
	// text that is no ENI stays a name search
	if got := ids(getFC(t, p, "/v1/vessels?q=ENI%20123")); len(got) != 0 {
		t.Errorf("ENI 123: %v", got)
	}
	// narrowed by the search's own filters, and the eni parameter narrows too
	if got := ids(getFC(t, p, "/v1/vessels?q=ENI02103547&max_age=1s")); len(got) != 0 {
		t.Errorf("max_age: %v", got)
	}
	if got := ids(getFC(t, p, "/v1/vessels?q=ENI02103547&eni=04812030")); len(got) != 0 {
		t.Errorf("eni parameter: %v", got)
	}
	if got := ids(getFC(t, p, "/v1/vessels?q=ENI02103547&eni=02103547")); !slices.Equal(got, []uint32{244650946}) {
		t.Errorf("same eni parameter: %v", got)
	}
}

func TestENIQuery(t *testing.T) {
	for text, want := range map[string][2]any{
		"ENI 02103547":  {"02103547", true},
		"eni02103547":   {"02103547", true},
		"ENI  02103547": {"02103547", true},
		"02103547":      {"02103547", false},
		"2103547":       {"", false},
		"021035471":     {"", false},
		"00000000":      {"", false},
		"ENI 123":       {"", false},
		"ENI 00000000":  {"", false},
		"ENI 0210354A":  {"", false},
		"ENI":           {"", false},
	} {
		eni, explicit := eniQuery(text)
		if eni != want[0] || explicit != want[1] {
			t.Errorf("%q: %q %v, want %v", text, eni, explicit, want)
		}
	}
}

// ENI lookup is a list query on /v1/vessels; the stream and the tiles do not follow by ENI. The stream refuses the
// parameter, since a key with no area limit would otherwise get the whole feed.
func TestENIIsNotAStreamFilter(t *testing.T) {
	p := eniScene(t)
	cl := &Claims{Sub: "fleet", Role: "partner"}
	for _, u := range []string{"/v1/stream?eni=02103547", "/v1/stream?eni=x", "/v1/stream?mmsi=244650946&eni=02103547"} {
		r := httptest.NewRequest("GET", u, nil)
		got, status, msg := p.parseSSESub(r, cl)
		if got != nil || status != 400 || msg != errENINotStreamFilter {
			t.Errorf("sse %s: %+v %d %q", u, got, status, msg)
		}
	}
	// a WebSocket refuses it too, and leaves the subscription as it was
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	read := func() map[string]any {
		t.Helper()
		_, msg, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		json.Unmarshal(msg, &m)
		return m
	}
	read() // welcome
	for _, f := range []map[string]any{
		{"type": "subscribe", "eni": []string{"02103547"}},
		{"type": "subscribe", "eni": []string{}},
		{"type": "subscribe", "eni": nil},
		{"type": "subscribe", "mmsi": []uint32{244650946}, "eni": []string{"02103547"}},
	} {
		wsWriteJSON(ctx, c, f)
		if m := read(); m["type"] != "error" || m["error"] != errENINotStreamFilter {
			t.Errorf("ws %v: %v", f, m)
		}
	}
	// the refused frames subscribed to nothing: a later mmsi-only subscribe is the first in place
	wsWriteJSON(ctx, c, map[string]any{"type": "subscribe", "mmsi": []uint32{244650946}, "snapshot": true})
	if m := read(); m["mmsi"] != float64(244650946) {
		t.Errorf("subscribe after refusals: %v", m)
	}
	// the tiles follow mmsi and imo alone, and refuse any other parameter
	if w := get(t, p, "/v1/vessels/tiles/0/0/0?eni=02103547"); w.Code != 400 || !strings.Contains(w.Body.String(), "unknown parameter eni") {
		t.Errorf("tile with eni: %d %s", w.Code, w.Body)
	}
}

// Every way the resolver reads gives one answer: the mirror, SQLite when the mirror is not loaded, and the cache
// without a store.
func TestENIResolverPaths(t *testing.T) {
	check := func(what string, p *Pipeline) {
		t.Helper()
		byENI, cut, err := p.resolveENIs([]string{"02103547", "04812030", "99999999"})
		if err != nil || cut || len(byENI["02103547"]) != 1 || byENI["02103547"][0].mmsi != 244650946 ||
			len(byENI["04812030"]) != 1 || byENI["99999999"] != nil {
			t.Errorf("%s: %v %v %v", what, byENI, cut, err)
		}
	}
	p := eniScene(t)
	check("mirror", p)
	p.store.mirror = nil
	check("sqlite", p)

	p = testPipeline(t)
	heardENI(t, p, 244650946, "02103547", time.Minute)
	heardENI(t, p, 244650947, "04812030", time.Minute)
	check("cache", p)
}

func TestMCPGetVesselsByENI(t *testing.T) {
	p := eniScene(t)
	cs := mcpClient(t, p) // anonymous: ENI lookup has no tier gate
	var out mcpVessels

	if msg := mcpCall(t, cs, "get_vessels", map[string]any{"eni": []string{"02103547", "99999999"}}, &out); msg != "" {
		t.Fatalf("eni lookup: %q", msg)
	}
	if len(out.Vessels) != 1 || out.Vessels[0].MMSI != 244650946 || out.Vessels[0].ENI != "02103547" || !slices.Equal(out.UnknownENI, []string{"99999999"}) || out.Truncated {
		t.Errorf("eni lookup: %+v", out)
	}

	// request order: MMSIs, then IMOs, then ENIs
	heardIMO(p, 244650948, 0, "THIRD", time.Minute)
	if msg := mcpCall(t, cs, "get_vessels", map[string]any{"mmsi": []uint32{244650948}, "eni": []string{"04812030", "02103547"}}, &out); msg != "" {
		t.Fatalf("mmsi with eni: %q", msg)
	}
	var got []uint32
	for _, v := range out.Vessels {
		got = append(got, v.MMSI)
	}
	if !slices.Equal(got, []uint32{244650948, 244650947, 244650946}) {
		t.Errorf("order: %v", got)
	}

	// with a feeder's claims, MMSIs, then IMOs, then ENIs
	heardIMO(p, 244650949, 9241061, "FOURTH", time.Minute)
	fcs := mcpClientCtx(t, p, context.WithValue(context.Background(), mcpClaimsKey{}, &Claims{Sub: "f", Role: "feeder"}))
	if msg := mcpCall(t, fcs, "get_vessels", map[string]any{"eni": []string{"02103547"}, "imo": []uint32{9241061}, "mmsi": []uint32{244650948}}, &out); msg != "" {
		t.Fatalf("mmsi, imo, and eni: %q", msg)
	}
	got = nil
	for _, v := range out.Vessels {
		got = append(got, v.MMSI)
	}
	if !slices.Equal(got, []uint32{244650948, 244650949, 244650946}) {
		t.Errorf("order with imo: %v", got)
	}

	if msg := mcpCall(t, cs, "get_vessels", map[string]any{"eni": []string{"2103547"}}, &out); msg != eniRule {
		t.Errorf("bad eni: %q", msg)
	}

	// ENIs count against the cap, and the refusal names them
	var many []string
	for i := range anonMMSIs + 1 {
		many = append(many, fmt.Sprintf("%08d", i+1))
	}
	msg := mcpCall(t, cs, "get_vessels", map[string]any{"eni": many}, &out)
	if !strings.Contains(msg, "ENIs") || !strings.Contains(msg, fmt.Sprintf("allows %d", anonMMSIs)) {
		t.Errorf("cap: %q", msg)
	}

	// no identifier at all
	if msg := mcpCall(t, cs, "get_vessels", map[string]any{}, &out); msg != "give at least one mmsi, imo, or eni" {
		t.Errorf("empty: %q", msg)
	}
}

func TestMCPSearchByENI(t *testing.T) {
	p := eniScene(t)
	cs := mcpClient(t, p)
	var out mcpVessels

	if msg := mcpCall(t, cs, "search_vessels_by_name", map[string]any{"name": "ENI 02103547"}, &out); msg != "" {
		t.Fatalf("explicit: %q", msg)
	}
	if len(out.Vessels) != 1 || out.Vessels[0].MMSI != 244650946 {
		t.Errorf("explicit: %+v", out)
	}
	if msg := mcpCall(t, cs, "search_vessels_by_name", map[string]any{"name": "02103547"}, &out); msg != "" {
		t.Fatalf("bare: %q", msg)
	}
	if len(out.Vessels) == 0 || out.Vessels[0].MMSI != 244650946 {
		t.Errorf("bare: %+v", out)
	}
}
