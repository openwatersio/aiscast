# ENI for inland vessels Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Decode the ENI from the Inland AIS static message, serve it as `eni` on every vessel, and find vessels by it through `/v1/vessels`, the MCP tools, and the web search box.

**Architecture:** A small decoder reads the payload go-ais leaves unread in `BinaryBroadcastMessage`. The ENI rides the same path `imo` and `callsign` do: `foldOf` → the cached vessel → the SQLite record → the record mirror → the API's vessel properties. Lookup is a sibling of the IMO resolver in [server/imo.go](../../../server/imo.go) with no tier gate, wired into `parseSub`, the search handler, and the MCP tools.

**Tech Stack:** Go 1.27 (`server/`), go-ais v0.4.0, SQLite through modernc, React Router and TypeScript with vitest and Playwright (`client/`).

**Spec:** [specs/eni.md](../../../specs/eni.md)

## Global Constraints

- `/v0/stream` does not change.
- `/v1` grows only by addition.
- ENI lookup has no tier check. The caps each tier already has are the only limits.
- An ENI is a string of exactly eight digits and not `00000000`. Anything else is "not sent".
- Each ENI is one entry against the per-call vessel cap (`Claims.allowsMMSIs`) and answers with at most `maxMMSIsPerIMO` vessels.
- Nothing serves or stores the other FI 10 fields. No ENI in ClickHouse, the vector tiles, `/v1/stream`, or the vessel path.
- `mcpVersion` in `server/mcp.go` and `version` in `server.json` move together: `0.18.4` → `0.19.0`.
- Comments say why, docs describe the current state, prose is never hard-wrapped, and no doc or comment counts our own tools or fields ([CONTRIBUTING.md](../../../CONTRIBUTING.md), the `openwaters:code-comments` and `openwaters:pr-writing` skills).
- Run git as `/usr/bin/git` from the worktree. Run `npm ci` at the repo root before any client work.

## Pull requests

The work ships as two pull requests, so it starts as a tracking issue in `openwatersio/aiscast` titled "Serve and look up ENI for inland vessels", with one checkbox each for "Decode ENI and serve it on vessels" (Tasks 1–2) and "Look vessels up by ENI" (Tasks 3–5). The first PR says `Part of #N`, the second `Closes #N`. File an issue in `openwatersio/openwaters.io` for the ENI section of the API page when the second PR opens.

## Review Focus

- **An existing record file.** A `vessels.db` created before the `eni` column opens cleanly, gains the column and its index, and keeps every row. The index cannot be in `storeSchema`, which runs before the column is added. Test in Task 2.
- **A placeholder ENI on many vessels.** `12345678` reported by more than `maxMMSIsPerIMO` MMSIs answers with that many, newest first, and marks the answer cut. Test in Task 3.
- **A changed ENI.** After a vessel sends a new ENI, the old one no longer finds it, in the cache path and in the mirror. Test in Task 3.
- **An ENI with its leading zero dropped.** `eni=2103547` is a 400 naming the eight-digit rule, and a bare seven-digit `q` stays an IMO or MMSI search, untouched. Test in Task 3.
- **Other binary broadcasts.** Message 8 with another DAC or FI, the addressed message 6, and a payload shorter than 48 bits fold nothing and do not panic. Tests in Tasks 1 and 2.

---

### Task 1: Decode the Inland AIS static message

**Files:**
- Create: `server/inland.go`
- Test: `server/inland_test.go`

**Interfaces:**
- Produces:
  - `type inlandStatic struct { ENI string; Length10, Beam10, ERIType, Draught100 uint16; Hazard, Loaded uint8 }`. `ENI` is `""` unless `validENI`.
  - `func inlandStaticOf(m ais.BinaryBroadcastMessage) (inlandStatic, bool)`: false unless `m.Valid` and `m.ApplicationID` is DAC 200, FI 10 and the payload holds at least the 48 ENI bits.
  - `func validENI(s string) bool`: exactly eight ASCII digits, not all zeros.

- [ ] **Step 1: Write the failing tests**

`TestInlandStaticDecodesTheGPSDSentence` decodes this sentence, which is line 433 of `server/testdata/gpsd_sample.aivdm`, through the same NMEA codec the pipeline uses (see `fixtures_test.go` for how the fixtures are decoded) and pins every field by hand:

```go
const inlandSentence = "!AIVDM,1,1,,B,83aDChPj2d<dL<uM=hhhI?a@6HP0,0*40"
// MMSI 244650946
want := inlandStatic{ENI: "02103547", Length10: 390, Beam10: 50, ERIType: 8010, Hazard: 0, Draught100: 204, Loaded: 1}
```

`TestInlandStaticIgnoresOtherMessages`, table-driven over `ais.BinaryBroadcastMessage` values built in the test: DAC 200 FI 55, DAC 1 FI 10, `Valid: false`, an empty payload, and a payload of 40 bits. Each returns `false`.

`TestInlandStaticKeepsAnENIFromAnOddLength`: the fixture's payload cut to 100 bits, and the same padded with 16 zero bits, both return `ENI: "02103547"` and `true`. Fields the cut payload does not reach are zero.

`TestValidENI`: `"02103547"` true; `"00000000"`, `"2103547"`, `"021035470"`, `"0210354A"`, `"@@@@@@@@"`, `""`, `"０２１０３５４７"` false.

- [ ] **Step 2: Run them and see them fail**

Run: `cd server && go test -run 'TestInlandStatic|TestValidENI' .`
Expected: FAIL, `undefined: inlandStaticOf`

- [ ] **Step 3: Implement `server/inland.go`**

The payload follows the 16-bit application identifier: ENI 48 bits as eight six-bit ASCII characters, length 13, beam 10, ERI type 14, hazardous cargo 3, draught 11, loaded 2, then quality bits and spare. Find out how go-ais holds `BinaryData` (packed bytes or one bit per byte) from its codec and read bits accordingly; the first test settles it. An ENI that fails `validENI` is stored as `""` and the function still returns `true` when the message is FI 10. Name the DAC and FI as constants with a link to the standard (CCNR Inland AIS, ES-RIS).

- [ ] **Step 4: Run the tests and the whole package**

Run: `cd server && go test .`
Expected: PASS, including `TestFixtureCorpusFullyCaptured`

- [ ] **Step 5: Commit**

`/usr/bin/git add server/inland.go server/inland_test.go && /usr/bin/git commit -m "Decode the Inland AIS static message"`

---

### Task 2: Keep the ENI on the vessel and serve it

**Files:**
- Modify: `server/vessels.go` (`vessel`, `foldOf`, `updateVessel`'s merge near the `u.IMO` lines, `vesselProps`, `feature`)
- Modify: `server/store.go` (`storeAddedCols`, `openStore`, the upsert, `recordCols`, the scan, the state built near line 1121, `merge` near line 1142)
- Modify: `server/mirror.go` (index by ENI)
- Modify: `server/mcp.go` (`mcpVessel`, the row filled near line 243)
- Modify: `server/openapi.json` (vessel properties)
- Test: `server/vessels_test.go`, `server/store_test.go`, `server/mirror_test.go`

**Interfaces:**
- Consumes: `inlandStaticOf`, `validENI` from Task 1.
- Produces:
  - `vessel.ENI string`, carried by `vessel.state()` and by `record.v`.
  - `vesselProps.ENI string` with tag `json:"eni,omitempty"`, and `mcpVessel.ENI string` with `json:"eni,omitempty" jsonschema:"ENI, the European number of an inland vessel, once its Inland AIS static message has been heard; as broadcast and unverified"`.
  - `recordMirror.enis map[string]map[uint32]bool`: the MMSIs reporting each ENI, kept as `imos` is.
  - Column `vessels.eni TEXT NOT NULL DEFAULT ''` and index `vessels_eni`.

- [ ] **Step 1: Write the failing tests**

- `TestFoldTakesTheENI` (`vessels_test.go`): `foldOf` of the Task 1 sentence's packet returns `u.ENI == "02103547"`, `hasPos == false`, `isStatic == false`. An FI 10 message with an invalid ENI folds `""`. An `ais.AddressedBinaryMessage` (message 6) carrying DAC 200, FI 10 folds nothing.
- `TestENISurvivesAMessageWithoutOne` (`vessels_test.go`): ingest the inland sentence, then a position report for MMSI 244650946; the cached vessel still has the ENI, and `feature(244650946).Properties.ENI == "02103547"`. A vessel with no ENI marshals without an `eni` key.
- `TestStoreKeepsTheENI` (`store_test.go`): flush a vessel with the ENI, flush it again with `ENI: ""`, read it back: `"02103547"`.
- `TestStoreAddsTheENIColumn` (`store_test.go`): create a database file with the `vessels` table as `storeSchema` has it less the `eni` column and one row, open it with `openStore`, and assert the row reads back with `ENI == ""`, the column exists, and `vessels_eni` is in `sqlite_master`.
- `TestMirrorIndexesENI` (`mirror_test.go`): after a refresh the mirror's `enis["02103547"]` holds the MMSI; after the vessel's ENI changes to `"04812030"` the old key is gone.

- [ ] **Step 2: Run them and see them fail**

Run: `cd server && go test -run 'ENI' .`
Expected: FAIL to compile, `u.ENI undefined`

- [ ] **Step 3: Implement**

- `foldOf` gains `case ais.BinaryBroadcastMessage:` setting `u.ENI` from `inlandStaticOf`. It leaves `isStatic` false: `static_at` times the name, type, and voyage data.
- The merge copies a non-empty `u.ENI` and marks the vessel changed when it differs, as it does for `IMO`.
- `storeAddedCols` gains `"eni TEXT NOT NULL DEFAULT ''"`. `CREATE INDEX IF NOT EXISTS vessels_eni ON vessels (eni)` runs in `openStore` after the `storeAddedCols` loop, not in `storeSchema`, with a comment saying why. `storeSchema`'s `CREATE TABLE` lists the column for a new file.
- The upsert keeps the stored value: `eni = iif(excluded.eni != '', excluded.eni, vessels.eni)`.
- `vesselPageTriggers` is unchanged: an ENI does not move `page_at`.
- `openapi.json`: `eni` beside `imo` in the vessel properties, `"type": "string"`, described as the eight-digit ENI from an inland vessel's Inland AIS static message, as broadcast and unverified, present only when sent.

- [ ] **Step 4: Run the package**

Run: `cd server && gofmt -l . && go vet . && go test .`
Expected: no gofmt output, PASS

- [ ] **Step 5: Commit**

`/usr/bin/git commit -am "Serve the ENI of inland vessels"`

This ends the first pull request.

---

### Task 3: Look vessels up by ENI on `/v1/vessels`

**Files:**
- Create: `server/eni.go`, `server/eni_test.go`
- Modify: `server/store.go` (`recordQuery`, `find`), `server/mirror.go` (`mirrorQuery`, `match`, the candidate switch near line 184)
- Modify: `server/stream.go` (`parseSub`, the SSE call near line 833, `tooManyVessels`)
- Modify: `server/vessels.go` (`searchParams`, `serveVesselSearch`), `server/access.go` (`accessParams`)
- Modify: `server/openapi.json`, `server/README.md`, `docs/limits.md`

**Interfaces:**
- Consumes: `vessel.ENI`, `recordMirror.enis`, `validENI`.
- Produces, all in `server/eni.go`:
  - `const maxMMSIsPerENI = maxMMSIsPerIMO`
  - `const eniRule = "eni must be eight digits"`
  - `func parseENIs(q string) ([]string, string)`: comma-separated, each trimmed and checked with `validENI`; the second value is `eniRule` on a bad entry.
  - `func checkENIs(enis []string) string`: the same rule for a list decoded from JSON.
  - `func (p *Pipeline) resolveENIs(enis []string) (_ map[string][]record, cut bool, _ error)`: `resolveIMOs` for ENI, reading the cache's dirty and flushing vessels first and the record mirror after, newest first, capped at `maxMMSIsPerENI`.
  - `func (p *Pipeline) followENIs(s *v1Sub, enis []string) error`: adds each ENI's MMSIs to `s.mmsi`, making it non-nil, and ORs the cap's `cut` into `s.cut`.
  - `func eniQuery(text string) (eni string, explicit bool)`: `ENI 02103547` or `ENI02103547` in any case is explicit; a bare valid eight digits is not; anything else returns `""`.
  - `recordQuery.enis []string` and its `mirrorQuery` counterpart.

- [ ] **Step 1: Write the failing tests in `server/eni_test.go`**

Model them on `imo_test.go`, with a pipeline holding MMSI 244650946 with ENI `02103547` and a second vessel with ENI `04812030`.

- `TestENILookup`: `GET /v1/vessels?eni=02103547` with no token returns that one vessel with `"eni":"02103547"` in its properties. `eni=02103547,04812030` returns both. `eni=99999999` returns an empty collection, status 200. `eni=02103547&mmsi=<third>` returns both vessels.
- `TestENILookupRefusesABadNumber`: `eni=2103547`, `eni=0210354A`, `eni=`, and `eni=00000000` are each 400 with body `eni must be eight digits`.
- `TestENICountsAgainstTheVesselCap`: an anonymous request with `anonMMSIs + 1` distinct ENIs is 400; a repeated ENI counts once.
- `TestENIPlaceholderIsCapped`: `maxMMSIsPerENI + 2` vessels report `12345678`; the answer holds `maxMMSIsPerENI` features, the most recently heard, and `"truncated":true`.
- `TestENIFollowsAChange`: the vessel sends ENI `04812031`; `eni=02103547` no longer returns it and `eni=04812031` does, both before a flush and after one.
- `TestENISearch`: `q=ENI 02103547`, `q=eni02103547` return only that vessel. `q=02103547` returns it first, then any vessel whose MMSI starts with `02103547`. `q=2103547` behaves exactly as it does without this change (assert no ENI match is added). `q=ENI 123` is a name search. Each works with no token.
- `TestENIIsNotAStreamFilter`: the SSE request `/v1/stream?eni=02103547` resolves to the same subscription as `/v1/stream` alone for that key.

- [ ] **Step 2: Run them and see them fail**

Run: `cd server && go test -run 'TestENI' .`
Expected: FAIL to compile, `undefined: parseENIs`

- [ ] **Step 3: Implement**

- `parseSub` reads every `eni` value as it reads `imo`, refusing an empty one, sorts and compacts the list, counts it in `s.everything` and in `allowsMMSIs`, and calls `followENIs` after `followIMOs`. There is no gate.
- `tooManyVessels` names `eni` when ENIs were given: `"too many mmsi, imo, and eni for this key"`. `errTooManyTerms` names `eni` as well.
- The SSE handler passes `parseSub` its query without `eni`, with a comment that a stream follows a vessel that first reports an identifier after subscribing, which ENI does not do. The tiles already pass only `mmsi` and `imo`.
- `serveVesselSearch`: `eni` joins `searchParams`. An ENI from `eniQuery` resolves through `resolveENIs`, is narrowed by the search's own filters through `newMirrorQuery`, and goes ahead of the prefix matches; an explicit one skips the prefix search. Generalize the existing `byIMO` ordering to cover both rather than duplicating the loop.
- `accessParams` gains `"eni": true`.
- `openapi.json`: an `eni` parameter on `/v1/vessels` (comma-separated ENIs, any token, each names every vessel reporting it up to the cap, ORed with `bbox`, `mmsi`, and `imo`, counts once against the same cap, eight digits), and the `q` paragraph gains the `ENI 02103547` and bare-eight-digit forms. Say which sources carry the message, as the spec's Supply constraint does.
- `server/README.md`: the record's lookup paragraph near line 145 and the mirror paragraph near line 155 name ENI and `eni.go`.
- `docs/limits.md`: a "Lookup by ENI" row, Yes in every column, and the paragraph on the vessel list says an ENI is one entry on it.

- [ ] **Step 4: Run the package**

Run: `cd server && gofmt -l . && go vet . && go test .`
Expected: no gofmt output, PASS

- [ ] **Step 5: Commit**

`/usr/bin/git add -A server docs && /usr/bin/git commit -m "Look vessels up by ENI"`

---

### Task 4: ENI in the MCP tools

**Files:**
- Modify: `server/mcp.go`, `server.json`
- Test: `server/mcp_test.go`, `server/eni_test.go`

**Interfaces:**
- Consumes: `resolveENIs`, `checkENIs`, `eniQuery`, `mcpVessel.ENI`.
- Produces:
  - `get_vessels` input `ENI []string` with `json:"eni,omitempty" jsonschema:"ENIs of inland vessels to look up, counted with mmsi and imo against the same cap. Each returns the vessels that reported it, most recently heard first"`.
  - Output `UnknownENI []string` with `json:"unknown_eni,omitempty" jsonschema:"requested ENIs matching no vessel the network has heard"`.

- [ ] **Step 1: Write the failing tests**

- `TestMCPGetVesselsByENI`: an anonymous call with `eni: ["02103547", "99999999"]` returns the vessel with `eni` set and `unknown_eni: ["99999999"]`. With `mmsi` and `eni` together, rows come in request order, ENIs after MMSIs and IMOs. A bad ENI is an error whose text is `eniRule`. More entries than the anonymous cap is the existing cap error, and it names ENIs.
- `TestMCPSearchByENI`: `search_vessels_by_name` with `name: "ENI 02103547"` returns only that vessel, and `name: "02103547"` lists it first, both anonymous.
- The existing test that `mcpVersion` equals `server.json`'s version passes at `0.19.0`.

- [ ] **Step 2: Run them and see them fail**

Run: `cd server && go test -run 'TestMCP' .`
Expected: FAIL

- [ ] **Step 3: Implement**

- `mcpCheckMMSIs` counts ENIs; its messages name them when present. "give at least one mmsi or imo" becomes "give at least one mmsi, imo, or eni".
- `get_vessels` resolves ENIs after IMOs and places their vessels the same way.
- `search_vessels_by_name` reads `eniQuery` beside `imoQuery`, with no gate, and puts an ENI's vessels first through the same helper the IMO path uses (`mcpIMOFirst`, renamed for what it now does).
- `get_vessel_track` is unchanged.
- Tool descriptions and the `name` field's schema text mention ENI. The server instructions gain one bullet: what an ENI is, that it comes from the Inland AIS static message so only sources that carry binary messages supply it (volunteer stations, Kystverket, aisstream.io), that lookup is open to every tier, and that one ENI can be reported by several vessels.
- `mcpVersion` and `server.json` to `0.19.0`.

- [ ] **Step 4: Run the package**

Run: `cd server && gofmt -l . && go vet . && go test .`
Expected: PASS

- [ ] **Step 5: Commit**

`/usr/bin/git commit -am "Find vessels by ENI from the MCP tools"`

---

### Task 5: ENI in the web client

**Files:**
- Modify: `client/app/lib/api.ts` (vessel properties, line 55), `client/app/components/VesselDetail.tsx` (the `ids` list, line 179), `client/app/components/Search.tsx` (row type near line 50, the row's identifier line, the placeholder and `onSubmit` near line 126)
- Test: `client/app/components/VesselDetail.test.ts`, a new `client/app/components/Search.test.ts` if none covers the submit rule, and the search spec under `client/e2e/`

**Interfaces:**
- Consumes: `eni?: string` on the API's vessel properties.
- Produces: `export function submitTarget(q: string): string | undefined` in `Search.tsx` (or beside the other pure helpers in `client/app/lib/ais.ts`): the path Enter navigates to, or `undefined` to stay on the results.

- [ ] **Step 1: Write the failing tests**

```ts
expect(submitTarget("9241061")).toBe("/vessels/9241061");     // IMO
expect(submitTarget("244650946")).toBe("/vessels/244650946"); // MMSI
expect(submitTarget("02103547")).toBeUndefined();             // ENI: stay on results
expect(submitTarget("ENI 02103547")).toBeUndefined();
expect(submitTarget("rhein")).toBeUndefined();
```

In `VesselDetail.test.ts`, following how it already tests the identifier line: a vessel with `eni: "02103547"` shows `ENI 02103547` between the IMO and the call sign, and one without shows none.

In the e2e search spec, against the fixed fixtures the browser tests serve: typing `02103547` lists the vessel with `ENI 02103547` on its row, and Enter leaves the results showing. Add the ENI to one fixture vessel.

- [ ] **Step 2: Run them and see them fail**

Run: `npm ci && npm test -w client`
Expected: FAIL, `submitTarget is not exported`

- [ ] **Step 3: Implement**

- `eni?: string` in the API type and the search row.
- `ids` in `VesselDetail.tsx`: `MMSI`, `IMO`, `ENI`, `Call sign`, in that order.
- A search row shows `ENI <number>` on its identifier line when the row's `eni` equals the query's digits (the query with an optional `ENI` prefix and spaces removed).
- `onSubmit` navigates to `submitTarget(q)` when it is defined: seven or nine digits only.
- Placeholder: `Search vessels by name, MMSI or ENI`.

- [ ] **Step 4: Run the client checks**

Run: `npm test -w client && npm run typecheck -w client && npm run check:styles -w client && npm run test:e2e -w client`
Expected: PASS

- [ ] **Step 5: Commit**

`/usr/bin/git add -A client && /usr/bin/git commit -m "Show and search ENI in the web client"`

This ends the second pull request. Before opening it, run `gh pr checks` after the push and file the openwaters.io issue named under Pull requests.

## After merge

- On `ais-server-1`, confirm the record file gained the column: `/v1/vessels?eni=<an ENI seen in the logs or on a Rhine station's page>` answers, and `/metrics` shows no rise in decode failures.
- Reply to the station operator in planning#135: ENI is served and searchable, and call-sign search is aiscast#464.
