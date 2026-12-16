# ENI for inland vessels

An inland vessel on the Rhine, the Danube, or a Dutch canal is identified by its ENI, the eight-digit European number painted on its hull, and most have no IMO number. The vessel broadcasts it in the Inland AIS static message: a binary broadcast (message 8) with DAC 200 and FI 10. aiscast serves that number as `eni` on every vessel it returns and finds vessels by it.

A receiving-station operator on the Rhine asked whether the API supports ENI before agreeing to feed. Volunteer stations on inland waterways are the only supply of this message, and their operators and the people who use their data work in ENIs the way seagoing users work in IMO numbers.

## Goals

- Decode the ENI from the Inland AIS static message and keep it on the vessel, in the cache and the record.
- Return `eni` wherever a vessel's `imo` and `callsign` are returned.
- Find vessels by ENI through `/v1/vessels` and the MCP tools, and from the search box on openwaters.io/ais.
- Open to every tier. The area, vessel-count, and rate limits each tier already has are the only limits.

## Non-goals

- The other fields of FI 10: length and beam to 0.1 m, the ERI ship type, the blue-cone hazard count, draught to 0.01 m, and loaded or unloaded. The decoder reads them, since they sit in the same message, and nothing serves or stores them. Each needs its own decision about how it sits beside the message 5 values.
- `eni=` on the vector tiles and on `/v1/stream`, where `imo=` follows vessels. Both refuse the parameter rather than ignore it, since a dropped filter would widen the request.
- ENI in the path, as `/v1/vessels/{imo}` takes an IMO.
- ENI in ClickHouse: the `statics` history, `vessel_statics`, and the daily import from history into the record. The record learns an ENI from live traffic only.
- Filling ENIs from days already in the raw archive.
- Checking an ENI against a register of inland vessels.
- Search by call sign, which is [#464](https://github.com/openwatersio/aiscast/issues/464).

## What would make this a failure

- A tier gate. IMO lookup is limited to the tiers that get the raw feed; ENI lookup is not.
- An ENI lookup that answers for one vessel when several report the number.
- Any change to `/v0/stream`, which passes message 8 through in aisstream's format.

## Constraints

- **Supply.** Only a source that delivers the binary payload carries the message: volunteer stations, and Kystverket where a vessel sends it. AISHub, Digitraffic, and BarentsWatch arrive as fields with no binary payload, so a vessel heard only through them has no ENI. aisstream.io passes message 8 through, but whether its payload decodes to an ENI is not confirmed: no captured message or test shows it. The fold takes the message from whichever source delivers it, and the docs name only the sources known to.
- **The library stops at the header.** go-ais decodes message 8 to `BinaryBroadcastMessage`: the DAC and FI in `ApplicationID`, and the payload unread in `BinaryData`. The payload's layout is the Inland AIS standard's (CCNR, and the EU's ES-RIS), so the decoder belongs here.
- **One number, several vessels.** An ENI is typed into the transponder by hand. A copied configuration or a placeholder is reported by several MMSIs at once, as IMO numbers are.
- **`/v1` grows only by addition** ([CONTRIBUTING.md](../CONTRIBUTING.md#changes)). A change to an MCP tool or its schema moves `mcpVersion` and `server.json` together.

## Approaches

The decoding and storage have one sensible shape. The choice was in the lookup.

| | What it is | Trade-off |
| --- | --- | --- |
| A. Follow the IMO pattern | `eni=` on `/v1/vessels`, `q=ENI 02325717` and a bare eight-digit `q` in search, an `eni` list on the MCP `get_vessels` tool | The widest surface. A bare eight-digit number is also an MMSI prefix, so those results mix two kinds of match |
| B. Parameter only | `eni=` on `/v1/vessels` and the MCP tool; `q` unchanged | Smallest. An ENI typed into the search box finds nothing |
| C. Its own path | `/v1/vessels/eni/{eni}` | A path names one vessel, and an ENI may not. It also sits outside the filters and caps `/v1/vessels` has |

**A was chosen.** ENI then behaves the way anyone who knows the IMO lookup expects, and it works from the search box, which is where an operator checking their own station's traffic starts.

## Design

### Decoding

A decoder for FI 10 in the server reads the payload of a `BinaryBroadcastMessage` whose `ApplicationID` is DAC 200, FI 10. The fields, in order after the application identifier:

| Field | Bits | Unit |
| --- | --- | --- |
| ENI | 48 | eight six-bit ASCII characters |
| Length | 13 | 0.1 m |
| Beam | 10 | 0.1 m |
| Ship or combination type | 14 | ERI code |
| Hazardous cargo | 3 | blue cones |
| Draught | 11 | 0.01 m |
| Loaded or unloaded | 2 | |
| Speed, course, and heading quality | 1 each | |
| Spare | 8 | |

That is 112 bits, which with the 56 before it makes the message's one slot. A payload of any other length decodes to nothing: it is some other content under the same identifier. GPSD, the reference the tests are pinned against, declines such a message, and its sample corpus in `server/testdata/gpsd_sample.aivdm` holds one from the same vessel as the valid sentence.

An ENI is kept only when it is eight digits and not all zeros, which is the "not available" value. Anything else, such as `@` padding, letters, or a seven-digit IMO typed into the field, folds nothing.

### The vessel

`foldOf` gains a case for the message and sets the vessel's ENI. The vessel carries it as a string, since leading zeros are part of the number (`02325717`), and the cache, `state()`, the record's `vessels` table, and the record mirror all carry it beside `imo` and `callsign`:

- A new `eni TEXT NOT NULL DEFAULT ''` column on `vessels`, added to an existing file through `storeAddedCols`, with an index.
- The upsert keeps the stored ENI when a message brings none, as it does for `imo` and `callsign`.
- A vessel that changes its ENI answers for the new one, as with IMO.

The message is not a static report for `static_at`, which times the vessel's name, type, and voyage data. An ENI is part of the vessel's identity, so a first or changed ENI moves `page_at`, the vessel page's sitemap date, as an IMO number does (`vesselPageTriggers`).

### What the API returns

`eni` appears, omitted when empty, wherever `imo` does in a vessel: the features of `/v1/vessels` and `/v1/vessels/{mmsi}`, search results, the 300 answer's candidates, and the MCP vessel rows. `openapi.json` describes it as a string of eight digits, as broadcast and unverified.

### Lookup

`/v1/vessels?eni=02325717,04812030` answers with the vessels reporting each number, resolved the way `imo=` is ([imo.go](../server/imo.go)): the cache for vessels folded since the last flush, the record mirror for the rest, most recently heard first.

- Each ENI is one entry against the same per-call cap as an MMSI or an IMO, and answers with at most the vessels-per-IMO cap, with the answer marked as cut when the cap left some out.
- An entry that is not eight digits, or is all zeros, is a 400 naming the rule.
- `eni`, `imo`, `mmsi`, and `bbox` combine as `imo`, `mmsi`, and `bbox` do.
- No tier check.

Search, `/v1/vessels?q=`:

- `q=ENI 02325717` or `ENI02325717`, in any case, finds only the vessels reporting that ENI.
- A bare eight-digit `q` lists the vessels reporting it as an ENI first, then the MMSI prefix matches, as a bare seven-digit `q` does for IMO.
- `eni` joins `searchParams`, and narrows a search as `imo` does.

MCP: `get_vessels` takes an `eni` list beside `mmsi` and `imo`, counted against the same cap, and reports the ENIs no vessel answers for in `unknown_eni`. `search_vessels_by_name` reads its text as `q` is read above: `ENI 02325717` finds that ENI's vessels alone, and a bare eight digits lists them ahead of the name matches, as it does for an IMO number. `get_vessel_track` names one vessel and takes no ENI. The server's instructions say what an ENI is, which sources carry it, and that one ENI can be reported by several vessels. `mcpVersion` and `server.json` move together.

### Web client

- The vessel detail shows the ENI with the vessel's other identifiers.
- Search needs no new control. The box sends `q` as typed, so `ENI 02325717` and a bare eight digits work, and a row found by ENI shows the ENI it matched.
- Enter on seven or nine digits opens `/vessels/{digits}`. Enter on eight digits stays on the results: an eight-digit number is no MMSI, and ENI in the path is out of scope.
- The search field's placeholder names ENI with name and MMSI.

### Docs

- [server/README.md](../server/README.md): the record's lookup section and the endpoint summary.
- [docs/limits.md](../docs/limits.md): ENI lookup in the tier table, open to every tier, and an ENI as one entry on the vessel list.
- `openapi.json`, which the API reference on openwaters.io is built from.
- The API page on openwaters.io lives in the openwaters.io repo and gets its own issue there.

## Tests

- `server/testdata/gpsd_sample.aivdm` holds single-sentence messages with DAC 200, FI 10. A test pins the ENI and the other fields of one by hand, checked against GPSD's published decode of the same sentence.
- Short, long, padded, all-zero, and non-digit ENIs.
- The fold, the upsert keeping an ENI through a message without one, and a file from before the column gaining it.
- `eni=` alone and with `mmsi`, `imo`, and `bbox`; the cap; several vessels on one ENI; an unknown ENI; anonymous access.
- `q` with the prefix, bare eight digits ahead of MMSI prefixes, and eight digits that are no ENI falling back to the MMSI prefix alone.
- The MCP `get_vessels` `eni` list and `unknown_eni`, `search_vessels_by_name` with an ENI, and the version test.
- The search box: Enter on eight digits keeps the results.

## Left to the builder

- How `BinaryData` holds the payload in go-ais, and so how the decoder reads bits from it.
- Whether the IMO resolver is generalized to both identifiers or ENI gets a sibling. The behavior above is what matters.
- The names of the constants for the ENI rule and the shared caps.
- How many pull requests. The decoder with the vessel field and the lookup with its docs split cleanly if two read better than one.
