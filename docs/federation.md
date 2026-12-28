# Federation

AIS servers form a network by connecting to each other as ordinary clients. A **node** mints a token at a **peer**, publishes what its own volunteer receivers hear, and subscribes to everything the peer serves. The peer needs nothing node-specific: it serves a node like any client that publishes and subscribes on one token.

This document is for anyone writing a server that joins a network as a node. aiscast is the reference implementation: [server/peers.go](../server/peers.go) for the node side, and the `/v1/stream` handler in [server/stream.go](../server/stream.go) for the peer side. The stream API at [openwaters.io/api/ais](https://openwaters.io/api/ais/) documents every frame in full. This document covers how a node uses it.

The words MUST, SHOULD and MAY are used as in RFC 2119.

## Overview

1. The node mints a personal token with a signed `POST /v1/keys`, once, for a key it keeps.
2. It opens a WebSocket to the peer's `/v1/stream` with that token.
3. It sends one `subscribe` frame with `own: false`, and gets every event the peer serves, less what the node published.
4. It sends its own volunteer receptions in `publish` frames, each sentence tagged with the station that heard it. A peer that lists the node files each of those as a station of its own.

Data travels one hop. A node never publishes what it got from a peer, so nothing loops. Every node connected to a peer still sees every other node's receivers, because the peer serves them to all its clients.

## Node key and token

A node keeps one key pair, its identity on the peer. aiscast uses ML-DSA-44 (FIPS 204) and keeps the 32-byte seed in `node.key`. An ed25519 key works the same way. Losing the key gives the node a new identity on the peer, with new station ids.

The node mints a token with `POST /v1/keys`, signing the request with the key as every mint is signed. The request format, the signed message and an ML-DSA-44 test vector are in [server/README.md](../server/README.md#ml-dsa-44-test-vector). A node SHOULD leave `ttl` out, so the token never expires, and SHOULD mint again only when the peer refuses the token. The peer accepts the WebSocket upgrade first, then sends an `error` frame such as `invalid token` or `token expired` in place of the `welcome` and closes. `token revoked` means the peer's operator has removed the node, and a new token for the same key would be refused the same way, so the node SHOULD NOT mint again. `token replaced by a newer one` means the key's owner has a newer token, and minting again works.

The token's subject is the node's account on the peer: `mldsa44:<16 bytes of the key's SHA-256>` or `ed25519:<key>`, both in unpadded base64url. The welcome frame carries it as `sub`. The peer files the node's data under `station:<sub>`.

A node MUST NOT connect to itself. aiscast compiles its peer list into the binary, so a server on that list dials itself on start. It recognizes this when its own issuer keys verify the token it just minted, and stops dialing that entry.

## Connecting

The node opens a WebSocket (RFC 6455) over TLS to the peer's stream URL, with two request headers:

```
User-Agent: <software>/<version>
Authorization: Bearer <token>
```

`User-Agent` names the software, so the peer's operator can tell nodes from other clients. aiscast sends `aiscast/<git revision>`. The node offers no subprotocol: a socket that negotiates `mqtt` is a different service.

TLS authenticates the peer. The node only ever dials out, so it needs no proof of the peer's identity beyond the certificate.

The peer answers with a `welcome` frame carrying the token's `sub`, its `role`, and the limits in effect.

## Subscribing

```json
{ "type": "subscribe", "own": false }
```

A `subscribe` with no `bbox`, `mmsi` or `imo` asks for everything. `own: false` leaves out events whose `source` is the subscriber's own, `station:<sub>` or `peer:<sub>`, which covers all of a node's stations. The node already has those receptions. The exception is a report under the [test MMSI](../server/README.md#testing-a-publisher), which `own: false` does not leave out. Without `own`, or with `own: true`, the peer sends them as it does to any client.

A node SHOULD NOT ask for a `snapshot`. It replays each vessel's last report, however old, and a node with no newer report would take it as the vessel's current position. A peer that has just restored its vessels from storage also sends those reports without NMEA.

A subscription to everything needs a token without an area limit. A personal token has one, so the peer refuses the frame with the error `bbox not allowed for this key` and keeps the connection open. The node can lift that limit in two ways:

- Its stations feed enough to earn the feeder tier. A feeder's stream is unlimited in area but thinned at 200 messages a second.
- The peer's operator lists its `sub` in `NODE_SUBS`. A listed node's token gets the `peer` role: no rate, area or vessel limits, and no publish limit.

Limits are set when a connection opens. A node whose subscription was refused SHOULD keep publishing and reconnect later to ask again. aiscast reconnects after an hour and logs its `sub` with a request to be listed.

## Events

Each `event` frame is one transmission, as the peer kept it after deduplication. A node needs these fields:

| Field | Meaning |
| --- | --- |
| `time` | When the message was transmitted, RFC 3339 in UTC. |
| `source` | Who the peer got it from: a feed such as `kystverket`, or a contributor such as `station:<sub>`, `udp:<hash>` or `mmsi:<n>`. |
| `station` | The receiver that heard it, `source` or `source/<receiver>`. |
| `nmea` | The sentences, possibly with a TAG block. |
| `license` | The license the data is served under. |
| `attribution` | The credit line a display must show. |
| `synthesized` | Whether the peer built the sentence rather than receiving it over VHF, such as a report rebuilt from a feed that delivers JSON. |

aiscast files what it gets from a peer like this:

- A volunteer's reception (`station:`, `udp:`, `mmsi:` or `peer:` sources) as `peer:<peer name>`, with its station kept as `peer:<peer name>/<station>`. It is licensed CC0 under the [contributor agreement](contributor-agreement.md).
- A feed's reception as `<feed>:<peer name>`, such as `kystverket:example`. Its license and credit go by the part before the colon, so they stay with it. Its `/metrics` series stay apart from the node's own connection to that feed, while `/v1/stats` counts both under the feed.
- An event whose source has no license known to the node is dropped, since the node could not serve it on the right terms.
- `synthesized` is kept, so a sentence the peer built is never served as a VHF reception.
- The event's `time` is kept however late it arrives, since some feeds reach the peer a minute or more after transmission. A report older than the vessel's last position doesn't move the vessel. aiscast keeps such a report from a feed in history when it fits the track, and keeps one from `peer:` data out of history, as it does for any volunteer.

A node cannot check the stations behind a peer's volunteer receptions, so it SHOULD judge each one as it judges its own: by whether the position is plausible. aiscast checks `peer:` data as it checks any station's. A peer's feeds are treated as the node's own would be.

## Publishing

```json
{
  "type": "publish",
  "replay": true,
  "nmea": [
    "\\s:station:ed25519:x,c:1765000000000*30\\!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23"
  ]
}
```

| Field | Meaning |
| --- | --- |
| `nmea` | Sentences, each with an NMEA 4.10 TAG block. All parts of a multi-part message go in the same frame, in order. |
| `replay` | Each sentence's TAG time is when it was heard, even if that is old. The peer takes the TAG time for any past time and treats reports more than 60 seconds old as history: archived, and not streamed live. |

Each sentence carries a TAG block in place of any it had:

- `s:` names the node's station that heard it: its own station id, such as `station:ed25519:x`, with `,`, `*` and `\` each replaced by `_`.
- `c:` is the reception time in Unix milliseconds.
- The two-hex-digit checksum after `*` is the XOR of every byte between the leading `\` and the `*`.

For a node with the `peer` role, the peer files each sentence by its `s:`, so the node's receivers are counted and shown apart:

- A token-fed station, `s:station:...`, as `station:<sub>/<s>`. The peer treats it like any token-fed station: authenticated by the token and revoked with the token.
- An anonymous UDP sender, `s:udp:...` or `s:mmsi:...`, as source `peer:<sub>` and station `peer:<sub>/<s>`. Anyone who can reach the node's UDP port can send it sentences, so the node relays them without vouching for them, and the peer keeps them apart from the node's token-fed stations. They are revoked with the token too.

For a node without that role, the peer files an `s:udp:...` or `s:mmsi:...` as the single station `peer:<sub>`, and every other `s:` as a path inside one receiver, `station:<sub>`. A node SHOULD tag a UDP sender by its address rather than by an MMSI its own-ship reports claim, since a sender can claim any MMSI.

A frame may carry up to `publish_frame` sentences, from the welcome's limits. The peer drops any past that and counts only the ones it took in the `ack`, as `n`. aiscast adds `undecoded`, how many of the `n` it could not read as AIS: a bad checksum, text that is not an AIS sentence, or a payload that does not decode. A multipart message that does not decode counts once, on the sentence that completes it, and one still missing a part does not count. A sentence too old to serve live is archived without decoding its payload, so a bad payload there does not count either. The node SHOULD batch sentences and SHOULD flush at least once a second. aiscast flushes at 500 sentences or every second.

### What a node publishes

A node publishes its own volunteer receptions: sentences heard by receivers whose operators contribute them under the contributor agreement, including their own-ship reports (`!AIVDO`) as sent. aiscast passes on one sent to a station's own UDP port as `!AIVDM`, unless it was built from GPS, which it drops, since anyone can send to the port. The peer uses an own-ship report as it would from a station feeding it directly, to name the station by its vessel. It MUST NOT publish:

- Government feeds and partner aggregates, such as Kystverket, Digitraffic or AISHub. A peer pulls the ones it wants itself, and some may not be re-served.
- Messages it re-encoded or made up, such as reports built from a boat's GPS.
- Anything it got from a peer.

When several copies of one transmission arrive, a node publishes only the copy it kept. If a feed's or a peer's copy arrived first, the node's own volunteer copy is a duplicate and is not published.

## Keeping the connection

The node SHOULD send WebSocket ping control frames. aiscast pings every 30 seconds and closes a connection whose ping goes unanswered for 10 seconds.

The node MUST reconnect when the connection ends, with backoff. aiscast starts at 1 second, doubles up to 5 minutes, and resets after a connection that lasted more than a minute.

A node that reads events too slowly fills the peer's buffer for it. The peer then closes the connection with WebSocket status 1008 and the reason `client too slow`.

## Limitations

- A node narrows its subscription as any client does, by `bbox`, `mmsi` or `imo`. It cannot ask for only some sources, such as only volunteer data.
- Events the peer served while the link was down are missing on the node.
- The peer drops what an unlisted node publishes past the personal publish limit. aiscast does not read the `ack` counts, so it logs nothing.
- Revoking works per token, so the peer can only remove a node's data as a whole, not one of its stations.
- Nothing checks the CC0 terms on a node's data. They rest on the node serving the same contributor agreement.

## Future improvements

- **Filtering by source.** A `subscribe` that names the sources it wants, so a node that pulls feeds itself can ask a peer for only volunteer data, and one that pulls none can ask for everything.
- **Catching up after a gap.** A cursor in each event, and a `subscribe` that resumes from one, so a node gets what the peer served while the link was down.
- **Moderation across peers.** A way for a peer to tell its nodes about revoked stations and purged data, so they can drop what they already got.
