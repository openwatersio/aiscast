# Log where followed vessels are, not which ones

Design for [#518](https://github.com/openwatersio/aiscast/issues/518). Approved by @clarkbw on 2026-12-27.

## Why

We log stream subscriptions to learn where people want coverage. The vessel numbers in those lines say more about a person than that needs. Dropping them alone would lose areas too: a `/v1/stream` client can name only vessels, and a `/v0/stream` client that follows vessels can send a box covering the world.

## Goals

- A subscription that names vessels logs how many it named and how many are in each 1° cell, by last known position.
- No stream line in the access log holds an MMSI or IMO number, for any tier, paid plans included.
- Lines logged since #507 deployed (2026-12-27 12:07 UTC) get the same treatment.
- `docs/policy.md` and the privacy page say what is logged.

## Not included

- Ordinary requests that name vessels, such as `/v1/vessels?mmsi=` and `/v1/vessels/{mmsi}`. They need an issue of their own, and the policy must not imply they are covered.
- Caddy's log on the box. It keeps the URL of an SSE request, vessel numbers included, for up to 12 days.
- Following a vessel as it moves. A cell is where it was when the subscription started.

## Constraints

- Requested boxes stay at 0.1°.
- Vessel cells are 1°, about 110 km north to south. A 0.1° cell and a timestamp could often identify a vessel from public AIS. 1° makes that harder, though not impossible in quiet waters.
- Lines are kept 90 days. Rewriting an object restarts its age in R2, so converted hours need an expiry date of their own.
- The archive sweep uploads a local hour that is larger than its object, so an hour still on disk must not be converted.

## Approaches

1. **Counts per 1° cell, for every tier (chosen).** Keeps the areas, and is one rule. We can no longer list the vessels a customer follows, which #379 asked for.
2. **The same, but plans keep their lists.** Keeps the fleet detail. Needs an entitlement check on every line, and a mistake there logs the wrong person's list.
3. **A vessel count only, as #518 proposed.** Simplest, but a stream that names only vessels leaves no area.

## What a line holds

```json
{"route":"/v1/stream#subscribe","query":"","vessels":12,"cells":{"48,-124":7,"49,-123":3},"unplaced":2}
```

- `vessels`: how many MMSI and IMO numbers it named, repeats removed.
- `cells`: how many of them were last heard in each cell, named by its south-west corner as `lat,lon`. An IMO number counts once, at the most recently heard vessel that reported it and has a position.
- `unplaced`: how many have no known position. They may point to coverage gaps.
- An empty `query` now means every vessel only when `vessels` is absent.

## Decided while writing

- The first 5,000 of each kind of number are placed, and a longer list sets `truncated`. `vessels` still counts them all.
- If the vessel record can't be read, the line has `vessels` without `cells` or `unplaced`.
- A stream still logs again when its list changes. That comparison uses a hash held in memory and never written.
- Converted lines place vessels where they are when the conversion runs, not where they were when the line was written.

## Affects

Draft PR #380 sends subscription telemetry, MMSI and IMO numbers included, to Loki. It needs the same rule before it merges.
