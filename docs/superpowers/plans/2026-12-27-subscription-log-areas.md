# Subscription Log Areas Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Log how many followed vessels are in each 1° cell instead of their MMSI and IMO numbers.

**Architecture:** `subscriptionLog.accepted` places the named vessels from the vessel record and writes counts. `logAccess` drops vessel numbers from stream request lines. A one-off `aiscast convert-subscriptions` command rewrites the hours already logged.

**Tech Stack:** Go 1.27, standard library, SQLite vessel record, R2 through `s3Client`.

**Spec:** [2026-12-27-subscription-log-areas-design.md](../specs/2026-12-27-subscription-log-areas-design.md)

## Global Constraints

- The rule applies to every tier. No code checks a role or an entitlement.
- Cells are 1°, keyed `"<lat>,<lon>"` by the south-west corner, such as `"48,-124"`. Requested boxes stay at 0.1°.
- Ordinary requests such as `/v1/vessels?mmsi=` are logged as before.
- Comments explain why, not what. Docs describe the current state, not history.
- Run commands from `server/`. Run `gofmt -l .` and `go vet ./...` before each commit.

## Review Focus

- A vessel at a negative coordinate must land in the cell to its south-west (`-123.5` is in `-124`), not be truncated toward zero. Task 1.
- An SSE stream logs its URL again when it closes, and that line must hold no vessel number. Task 2.
- A list that changes but stays in the same cells is a new subscription and is logged. Task 1.
- Converting an hour still on disk would let the sweep upload the original over it, so that hour is skipped and reported. Task 3.
- Running the conversion twice changes nothing the second time. Task 3.

---

### Task 1: Count followed vessels by cell

**Files:**
- Modify: `server/access.go` (`accessLine`, `subscriptionLog.accepted`, `subscriptionQuery`, `truncateSubscription`)
- Test: `server/access_test.go`

**Interfaces:**
- Produces, on `accessLine`: `Vessels int` (`json:"vessels,omitempty"`), `Cells map[string]int` (`json:"cells,omitempty"`), `Unplaced int` (`json:"unplaced,omitempty"`)
- Produces: `func placeVessels(find func(recordQuery) ([]record, error), mmsis, imos []uint32) (cells map[string]int, unplaced int, err error)`
- Produces: `func (l *accessLine) follow(find func(recordQuery) ([]record, error), mmsis, imos []uint32)`, which removes repeats and sets `Vessels`, `Cells`, `Unplaced`, and `Truncated` when either list is over `maxLoggedVessels`
- `accepted` keeps its signature

- [ ] **Step 1: Write the failing tests**

`TestPlaceVessels`, with a `find` that returns fixed records:

| Asked | Record | Expect |
| --- | --- | --- |
| MMSI 257000001 | 48.4, -123.5 | `cells["48,-124"] == 1` |
| MMSI 257000002 | -0.5, 0.5 | `cells["-1,0"] == 1` |
| MMSI 257000003 | no position | counted in `unplaced` |
| MMSI 257000004 | not in the record | counted in `unplaced` |
| IMO 9241061 | two vessels, the newer without a position, the older at 48.9, -123.1 | `cells["48,-124"]` rises by 1, once |

`TestAccessLogNamesNoVessels`: for a partner, a personal and an anonymous claim, call `accepted` with two MMSIs placed in the pipeline's cache, one unknown MMSI, and one of the two repeated. Assert `Vessels == 3`, the expected `Cells`, `Unplaced == 1`, and that `raw` from `readAccess` contains none of the numbers.

`TestAccessLogSurvivesAnUnreadableRecord`: `follow` with a `find` that returns an error leaves `Vessels` set and `Cells` and `Unplaced` empty.

Update the existing tests that expect `mmsi=` or `imo=` in a `#subscribe` query:
- `TestAccessLogSubscriptions` and `TestAccessLogSubscriptionMatchesTheStream` expect only `bbox` in `query`, and check `Vessels`.
- `TestAccessLogBoundsSubscriptions` expects `Vessels == 4*maxLoggedVessels`, `Truncated`, and `Unplaced == 2*maxLoggedVessels`.
- `TestAccessLogMarksTruncatedSubscriptions` keeps its `truncated` expectations. Only its `bbox` case compares `Query`.
- `TestAccessLogRetriesADroppedSubscription` uses lists of one and then two vessels, and expects `"vessels":2`.

Add to the last test a change from `[]uint32{1}` to `[]uint32{2}`, neither placed, and expect a second line.

- [ ] **Step 2: Run them and see them fail**

Run: `go test -run 'PlaceVessels|AccessLog|SubscriptionQuery' .`
Expected: a build failure naming `placeVessels`

- [ ] **Step 3: Implement**

- `placeVessels` makes one query by `mmsis` and one by `imos`, since a `recordQuery` with both requires both to match. `find` returns the most recently heard first.
- Use `cellRowCol` for the corner: `lat = row - 90`, `lon = col - 180`.
- The pipeline's `find` is `p.store.find`. Without a store, read `p.vessels` under `p.vmu`.
- `subscriptionQuery` takes only boxes, and `truncateSubscription` cuts only boxes.
- The repeat check in `accepted` still hashes the caller, the boxes and the full sorted lists. The hash is never logged.

- [ ] **Step 4: Run the tests**

Run: `go test -run 'PlaceVessels|AccessLog|SubscriptionQuery' . && go test -race -run AccessLog .`
Expected: PASS

- [ ] **Step 5: Commit** with the message `Log where followed vessels are instead of which ones`

### Task 2: Drop vessel numbers from stream request lines

**Files:**
- Modify: `server/access.go` (`logAccess`)
- Test: `server/access_test.go`

**Interfaces:**
- Produces: `func dropVessels(route string, q url.Values)`, which deletes `mmsi`, `imo` and `eni` when the route, less `subscribeSuffix`, is `/v0/stream`, `/v1/stream` or `/v1/nmea`

- [ ] **Step 1: Write the failing test**

`TestAccessLogStreamRequestNamesNoVessels`: request each of these with a cancelled context, as `TestAccessLogSubscriptionMatchesTheStream` does, and assert that `raw` holds neither number:
- `/v1/stream?mmsi=257000001&bbox=59,10,60,11`
- `/v1/stream?imo=9241061`
- `/v1/nmea?bbox=1,1,2,2&mmsi=257000001`

Then request `/v1/vessels?mmsi=257000001` and assert that its line still has `mmsi=257000001`.

- [ ] **Step 2: Run it and see it fail**

Run: `go test -run StreamRequestNamesNoVessels .`
Expected: FAIL, with 257000001 found in a `/v1/stream` line

- [ ] **Step 3: Implement**, calling `dropVessels` in `logAccess` before `accessLineFor`

- [ ] **Step 4: Run** `go test ./...`
Expected: PASS

- [ ] **Step 5: Commit** with the message `Leave vessel numbers out of stream request lines`

### Task 3: Convert the hours already logged

**Files:**
- Create: `server/convert_subscriptions.go`, `server/convert_subscriptions_test.go`
- Modify: `server/main.go` (the subcommand switch)

**Interfaces:**
- Consumes: `(*accessLine).follow`, `dropVessels`
- Produces: `func convertSubscriptionLine(b []byte, find func(recordQuery) ([]record, error)) (out []byte, changed bool, err error)`
- Produces: `func runConvertSubscriptions(args []string)`, with the flags `-from` and `-to` (UTC hours as `2006-01-02T15`, both required and inclusive) and `-dry-run`

- [ ] **Step 1: Write the failing tests**

`TestConvertSubscriptionLine`:
- A `/v1/stream#subscribe` line with `mmsi` and `imo` gets `vessels`, `cells` and `unplaced`, keeps its `bbox`, `t` and `client`, and holds no vessel number.
- A `/v1/stream` request line loses `mmsi` and gains no counts.
- A `/v1/vessels` line with `mmsi` comes back byte for byte with `changed` false.
- Converting an output again gives `changed` false and the same bytes.
- A line already marked `truncated` stays so.

`TestConvertSubscriptionHour`, against an `httptest` stand-in for R2 as the existing `s3Client` tests use:
- An hour whose file is still under `ACCESS_DIR` is not uploaded, and is reported as skipped.
- `-dry-run` uploads nothing.
- An hour with no changed line is not uploaded.

- [ ] **Step 2: Run them and see them fail**

Run: `go test -run ConvertSubscription .`
Expected: a build failure naming `convertSubscriptionLine`

- [ ] **Step 3: Implement**

- Open the record read-only (`file:<STORE>?mode=ro`) as `&store{db: db}`. With no mirror, `find` reads SQLite, and the live server stays the only writer.
- Refuse a `-to` less than 3 hours ago, since the server may still reopen such an hour (`archiveGrace` is 2 hours).
- Work in a temporary directory. For each hour, print the key, lines changed, and whether it was uploaded or skipped. Exit 1 if any hour was skipped or failed.

- [ ] **Step 4: Run** `go test ./...`
Expected: PASS

- [ ] **Step 5: Commit** with the message `Add a command to convert logged subscriptions`

### Task 4: Docs

**Files:**
- Modify: `server/README.md` (Access log, Subscriptions), `docs/policy.md` (Request logs), `server/deploy/README.md` (Access logs)
- Modify, in a separate openwaters.io pull request: `website/src/pages/_privacy.md` (When you use a service)

- [ ] **Step 1: Update `server/README.md`.** Describe `vessels`, `cells` and `unplaced`, the new meaning of an empty `query`, and what `truncated` covers. Keep the bbox query, and add this one for followed vessels:

```sql
SELECT cell, count(DISTINCT coalesce(sub, client)) AS clients, sum(n) AS vessels
FROM (SELECT sub, client, unnest(map_keys(cells)) AS cell, unnest(map_values(cells)) AS n
      FROM read_json('access/v1/2026/12/*/*.gz', format = 'newline_delimited',
                     columns = {route: 'VARCHAR', sub: 'VARCHAR', client: 'VARCHAR', cells: 'MAP(VARCHAR, BIGINT)'})
      WHERE route LIKE '%#subscribe')
GROUP BY cell ORDER BY clients DESC;
```

`vessels` there counts a vessel again each time a client resubscribes, so say to rank by `clients`.

- [ ] **Step 2: Run both queries in DuckDB** on made-up lines: two clients in one cell, one client in two cells, and one line with only a `bbox`.
Expected: the shared cell has 2 clients, and the bbox query still counts the `bbox` line.

- [ ] **Step 3: Update `docs/policy.md`.** Add to Request logs: "When a client subscribes to a stream, we log the areas it asked for, to about 10 km, how many vessels it named, and how many of those were last heard in each 1° square, about 110 km north to south. The access log does not keep which vessels a stream named. Other requests that name a vessel are logged with its number, and the web server's own log keeps the vessels named in a stream's web address until it is deleted."

- [ ] **Step 4: Document the conversion in `server/deploy/README.md`:** the command, and the dated lifecycle rule in After merge.

- [ ] **Step 5: Update the privacy page** in its own openwaters.io branch, in that page's plain style, with the same facts as the policy.

- [ ] **Step 6: Commit** with the message `Document what a stream subscription logs`

## After merge

These change production, so each needs @clarkbw's go-ahead when the time comes.

- [ ] Confirm that new `#subscribe` lines on production hold `cells` and no vessel numbers.
- [ ] Wait 3 hours, then run `aiscast convert-subscriptions -from 2026-12-27T12 -to <the deploy's hour> -dry-run` on the box, and again without `-dry-run`.
- [ ] Run it a third time with `-dry-run`. It should report no lines to change.
- [ ] Rewritten objects would outlive 90 days by the days since they were written. For each converted day, add a rule such as `wrangler r2 bucket lifecycle add ais-access subscriptions-2026-12-27 access/v1/2026/12/27/ --expire-date 2027-03-27`.
- [ ] Open the issue for `/v1/vessels?mmsi=` and other ordinary requests, and note this rule on draft PR #380.

Stream request lines from before #507 can also hold vessel numbers in an SSE URL. The conversion leaves them, and they expire within 90 days.
