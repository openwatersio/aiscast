# aiscast for Signal K

Signal K plugin that reports the AIS traffic your boat hears, and its own position, to [Open Waters AIS](https://openwaters.io/ais/), MarineTraffic, AISHub, and other AIS networks. It also puts traffic from Open Waters AIS on your chart when the boat has no AIS receiver.

- **Share**: the plugin sends what your AIS receiver hears, from NMEA 0183 or NMEA 2000, and your own position. A boat with no transponder can report its GPS position instead. Each part has its own switch. Open Waters AIS gets all of it with no account or setup. For MarineTraffic, AISHub, or any other network that takes a feed over UDP, add the host and port it gives you: see [Other AIS networks](#other-ais-networks).
- **Receive**: when the boat hears no AIS of its own, the plugin shows the traffic around you from Open Waters AIS in Freeboard-SK and other Signal K apps. It can also add traffic beyond VHF range, and follow your buddy boats worldwide: see [Buddy boats](#buddy-boats).

[openwaters.io/ais/signalk](https://openwaters.io/ais/signalk/) has the fuller picture: sending traffic to a chartplotter, what the plugin works with, including a fixed-mount VHF and Venus OS Large, its settings, and answers to common questions.

[Open Waters AIS](https://openwaters.io/ais/) is the open AIS network that runs on [aiscast](https://github.com/openwatersio/aiscast).

## Install

Signal K App Store → `signalk-aiscast`, or `npm install signalk-aiscast` in `~/.signalk`. Enable it in Plugin Config.

## Settings

| Setting | Default | Meaning |
|---|---|---|
| Share → AIS targets I receive | on | publish AIS heard by the receiver (NMEA 0183 `!AIVDM`, NMEA 2000 AIS) |
| Share → My own ship's AIS transponder data | on | forward what the transponder broadcasts (`!AIVDO`). Your position becomes public open data on aiscast, and the transponder already broadcasts it on VHF. While this is on, your station on aiscast also takes the vessel name set in Signal K |
| Share → Fallback to self-reported AIS position | on | when an AIS transponder is not available, build class B reports from Signal K: position every 60 s while moving, static data every 6 min, tagged `s:self`. Synthesis pauses for 5 min after any real `!AIVDO`. The setting stays disabled until an MMSI is set in Vessel settings |
| Share → Also send to other AIS networks | none | hosts and UDP ports that also get what the three switches above share. See [Other AIS networks](#other-ais-networks) |
| Receive → Show traffic from aiscast | auto | `Off`, `Auto` (only while nothing is heard locally for 90 s), `Always` (also beyond local VHF range, and local reception wins per target) |
| Receive → Radius | 50 nm | subscription box around the vessel (5–200) |
| Receive → Send aiscast traffic to NMEA 0183 output | on | re-emit injected targets as `!AIVDM` on the `nmea0183out` event, so chartplotters and tablet apps see them too |
| Advanced → Server | `https://ais.openwaters.io` | aiscast base URL |
| Advanced → Access token | empty | optional operator-issued token. Empty = self-minted personal token, which works from any network address |

## Other AIS networks

MarineTraffic, AISHub, and similar networks take a receiving station's feed as NMEA 0183 over UDP. Register a station with the network, and it gives you a host and a port:

- [MarineTraffic: My Stations](https://www.marinetraffic.com/en/users/my_account/stations/index)
- [AISHub: Join Us](https://www.aishub.net/join-us)

Add each one under Share → Also send to other AIS networks. Anything that listens for AIS on a UDP port works, such as OpenCPN on another computer.

- Each destination gets what the Share switches allow: the targets your receiver hears, your transponder's own reports, and the self-reported position. Turn a switch off and that part stops going to every destination and to Open Waters AIS.
- AISHub is the exception. It accepts only what an AIS receiver heard, so the self-reported position is never sent to `data.aishub.net`, and neither are an NMEA 2000 transponder's own reports while it is in silent mode. Every other destination sees those as ordinary class B reports, since plain NMEA 0183 has no way to mark them.
- Sentences go out as these networks expect them: one per datagram, without the TAG block, split to NMEA's 82 characters, and own ship as a received report (`!AIVDM`). A sentence with a bad checksum is left out.
- Traffic from aiscast is held back. The plugin remembers what aiscast sent it and what it sent out itself, and for 30 seconds does not take an identical sentence arriving on an input for a reception, as happens when a multiplexer echoes its input or a destination feeds back into the server. What your receiver hears otherwise goes out, whether or not aiscast has the same report. A plugin that re-encodes aiscast targets into new sentences and feeds them into an input is not recognized.
- A destination is a host name or an IPv4 address.
- These destinations do not depend on aiscast. They keep getting sentences while the plugin has no token or no connection to aiscast.
- UDP has no acknowledgement, so nothing is queued for these destinations. What the boat hears while offline reaches Open Waters AIS on reconnect and nobody else.
- The status line shows `UDP ×2` for two destinations. A host name that does not resolve is named in the plugin's debug log. UDP gives no sign that a destination is not listening, so check the network's own page for your station.

With destinations set here, the plugin does the work of `@signalk/aisreporter` and `ais-forwarder`. Disable those, or point them elsewhere, so each network gets every report once.

## Buddy boats

Install [signalk-buddylist-plugin](https://github.com/sbender9/signalk-buddylist-plugin) alongside and the vessels on its buddy list stay on your chart wherever they are, far beyond VHF range. The buddylist plugin owns the list and the alerts; this plugin only supplies the positions, from aiscast, by subscribing to the buddies' MMSIs alongside the radius.

- Add a buddy in Freeboard-SK (tap a vessel → "Is Buddy"), through the buddylist plugin's config, or `POST /signalk/v2/api/resources/buddies` with `{"urn": "urn:mrn:imo:mmsi:<mmsi>", "name": "Selkie"}`. The plugin picks up changes within a minute.
- Buddies are followed in every receive mode, including `Off`: the whole point is traffic beyond local reception. Local reception still wins per target in `Always` mode.
- The buddylist plugin raises `vessels.<urn>.buddy` and its `notifications.buddy.<urn>` proximity alert the moment positions arrive, so Freeboard's buddy icon, the buddies-only filter, and phone alerts via signalk-push-notifications all work at any distance.
- The status line shows `buddies 2/3`: how many of the listed buddies aiscast has heard from in the last 10 minutes.
- aiscast caps how many MMSIs one connection may follow (50 for the plugin's own personal token). A longer list is trimmed to the lowest MMSIs that fit, so the rest are not followed until the list shrinks.
- A buddy only appears when some station or satellite feed hears them. Coastal coverage is good; mid-ocean gaps are real.

Without the buddylist plugin installed, there are no buddies and nothing changes.

## Behaviour worth knowing

- Open Waters AIS needs no account. On first start the plugin generates an Ed25519 keypair in its data directory and requests its own access token from aiscast, signing the request with that key so nobody else can get a token for it. The token is sent as an `Authorization: Bearer` header and works from any network address, and aiscast credits receptions to that key. Advanced → Access token shows the address of the boat's station page on openwaters.io, as text to copy into a browser. Paste an operator-issued token into the config to publish as a named station with higher limits.
- The plugin does not share recordings, to aiscast or to other networks. While the server plays its sample data (`--sample-nmea0183-data`, `--sample-n2k-data`) or a log (`--data`, or a file connection in the Multiplexed Log format), it shares nothing new, live inputs included. After playing a log, restart the server to share again: Signal K goes on delivering what it had read after the connection is turned off. Otherwise it holds back what an input delivers more than five minutes old: an NMEA 2000 message by its timestamp, an NMEA 0183 sentence by its TAG time, and an untagged one by the date in the GPS sentences (`RMC`) beside it. It also holds back the self-reported position and static data when the GPS position is that old. A date 1024 weeks behind, as from a GPS past its week rollover, counts as current, except on NMEA 2000. The status line says when something is held back and the date it carried. A computer clock that runs ahead looks the same, so check it if a live boat shows that message. What was queued while offline is still sent. Some playback cannot be told from live traffic: a file connection you set up yourself in another format that plays a log with no dates in it or rewrites its timestamps, and untagged NMEA 0183 played beside a live GPS.
- The plugin sends sentences as received, each stamped with a NMEA TAG block that carries the receive time. Anything unacknowledged, or heard while offline, waits in `<data dir>/queue/` (cap 100 MB) and replays oldest-first on reconnect. aiscast archives replayed sentences older than a minute and keeps them off the live map.
- A replay is paced to stay under the server's publish limit of 6000 sentences a minute, since anything past it is dropped. A long backlog therefore takes a while to clear: roughly a minute for every 5400 sentences owed, with live sending held back until it is done. The status line counts the sentences still queued.
- The plugin reconnects with jittered backoff (5 s → 5 min, and 30 min after a refusal) and a 60 s silence watchdog. The status line in Plugin Config shows the key prefix, send rate, queue depth, targets, and link state.
- Injected targets come through the server's own AIS parser, so they are shaped exactly like VHF-received ones. The server's *Maximum age of inactive vessels* setting expires them. The plugin never injects your own vessel, and aiscast leaves out what the plugin published, which needs a server that supports the `own` subscribe field. The plugin also holds back a sentence from aiscast that comes back in on an input within 30 seconds.
- Traffic from aiscast also goes out as NMEA 0183. Injected targets are re-emitted on `nmea0183out` with the TAG block stripped and remote own-ship `!AIVDO` normalized to `!AIVDM`, which the server's TCP 10110 interface and any connection with `nmea0183out` in its output events relays to chartplotters and tablets — the apps that do not speak Signal K. Two limits:
  - Only aiscast-sourced targets. What the local receiver hears already reaches those outputs through its own connection, and in `Always` mode a target the receiver covers is suppressed here as well as in the data model. Turn the setting off if `signalk-vessels-to-ais` is installed, since it converts network-injected targets back to 0183 itself.
  - Only positions received in the last 2 minutes. Older snapshot, aggregate, and satellite positions are discarded before injection. Names and dimensions are always injected into Signal K. On NMEA 0183 they follow a vessel's first live position and repeat with a position every 6 minutes, so a plotter learns names that aiscast sent only in the snapshot, and the snapshot never bursts onto a 4800-baud serial line.
- NMEA 2000 AIS needs nothing extra. The plugin re-encodes PGNs 129038/129039/129041/129794/129809/129810 to `!AIVDM` (own ship to `!AIVDO`) and tags them `s:n2k`, since N2K carries decoded fields rather than the VHF bits. The plugin works without `signalk-n2kais-to-nmea0183` and ignores its output.
- The self-reported position fallback builds the same reports `@signalk/aisreporter` does. Position comes from `navigation.position`, with SOG, COG, and heading (true, or magnetic plus variation) when present, and the AIS "not available" values when absent. Name, callsign, ship type, and dimensions come from `name`, `communication.callsignVhf`, `design.aisShipType`, `design.length`/`design.beam`, and `sensors.gps.fromBow`/`fromCenter`. aiscast marks these events `synthesized: true`, keeps them out of its AISHub feed, and shows them apart from VHF receptions. Every UDP destination but AISHub gets them as ordinary class B reports: see [Other AIS networks](#other-ais-networks). The plugin sends nothing without a fix, while the GPS sits at Null Island, or while the position stays unchanged.

## Data and licensing

aiscast publishes what you share under its open data terms: the [contributor agreement](https://openwaters.io/ais/contributor-agreement/), summarized in the [aiscast README](https://github.com/openwatersio/aiscast#readme). The plugin shares only AIS sentences and, if you enable it, your own position. That position comes from the transponder, or the plugin builds it from Signal K when an AIS transponder is not available. Removal requests and the privacy policy are on the aiscast site.

Received traffic identifies its feed in `$source`: `signalk-aiscast.net.feed-<base64url of the feed's UTF-8 bytes>`. For example, Kystverket is `signalk-aiscast.net.feed-a3lzdHZlcmtldA`. Volunteer stations share a source per prefix (`station`, `udp`, `mmsi`, `http`, or `v1`), since stations under each prefix carry the same license and credit. The full reception source stays in `sensors.aiscast`. Events without a source use `signalk-aiscast.net`.

If you use source-priority rules with the exact name `signalk-aiscast.net`, inspect the new names in Signal K's Data Browser and add the feeds you want to those rules. Feed names are exact identifiers; a rule for the old name does not cover them.

Each injected event also sets `sensors.aiscast` on the parsed target to its `{source, license, attribution}`, with the same `$source` and timestamp as the parsed updates. This is a plugin-specific data path, available through Signal K deltas and REST. For a vessel, read `GET /signalk/v1/api/vessels/<vessel URN>/sensors/aiscast`. Use the event's parsed context for other targets: aids and base stations are under `atons`, and SAR aircraft under `aircraft`. Display the `attribution` text when displaying or redistributing the data. Missing fields mean the event did not supply them.

`sensors.aiscast` is an extension, not a standard hardware sensor descriptor. Consumers that enforce the stock Signal K schema must allow this extension.

Signal K keeps [values from multiple sources](https://signalk.org/specification/1.8.4/doc/multiple_values.html). For fields with `$source`, use `sensors.aiscast.values[update.$source].value` to find the credit; without `values`, use its `value` only when its `$source` matches. Retrieve this object through REST, or subscribe to all sources for `sensors.aiscast`: a preferred-source stream can omit the credit for another feed.

Plain identity fields such as name, callsign, and IMO do not retain `$source` in Signal K's full model. When displaying those fields or the vessel as a whole, display every distinct attribution supplied in `sensors.aiscast.value` and its per-source `values`. Do not infer their credit from the position's source or from the last received message.

NMEA 0183 output carries no license or attribution text. A chartplotter receiving only `!AIVDM` cannot recover those credits. Display them separately using the Signal K data above, or turn off **Send aiscast traffic to NMEA 0183 output** when the receiving setup cannot provide the required attribution. The same limitation applies when another plugin converts these Signal K targets to NMEA 0183 or NMEA 2000.

## Development

```sh
npm install
npm test          # vitest against a fake aiscast server
npm run build     # dist/
```

The repo's `release.yml` releases to npm when someone creates a GitHub release tagged `signalk-plugin-v*`.
