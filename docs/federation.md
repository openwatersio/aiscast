# Federation protocol

AIS servers that speak this protocol form one network. Each node connects to the nodes it peers with, proves who it is with an ed25519 key, and, once the other node's operator approves that key, exchanges what its own volunteer receivers hear as it arrives. This document is for anyone writing a server that joins the network. It describes every message a node sends and receives. aiscast is the reference implementation: [server/peers.go](../server/peers.go) and the `/v1/stream` handler in [server/stream.go](../server/stream.go).

The words MUST, SHOULD and MAY are used as in RFC 2119.

## Overview

A connection has two ends. The **dialer** opens a WebSocket to the other node's `/v1/stream` endpoint. The **receiver** accepts it. Either node can be either end, and a node usually dials every node it peers with. One connection carries data in both directions:

1. The dialer sends a signed proof of its node key in an HTTP header on the WebSocket upgrade.
2. The receiver checks the proof. If the key is approved, it answers with a `welcome` frame in the `peer` role, carrying its own key and a signature over the dialer's proof.
3. The dialer checks that signature. It then sends a `subscribe` frame for the receiver's shared receptions, which arrive as `event` frames, and sends its own as `publish` frames.

Data travels one hop. A node never passes on what it got from a peer, so receptions cannot loop.

## Transport

The connection is a WebSocket (RFC 6455) over TLS, on the same `/v1/stream` endpoint ordinary clients use. The dialer MUST NOT offer a subprotocol. aiscast serves MQTT to a socket that offers `mqtt`, and a peer connection is plain JSON.

Every message is one WebSocket text frame holding one JSON object with a `type` field. A receiver MUST ignore fields it does not know, so new fields can be added without a new version.

Limits on aiscast, which other receivers SHOULD match or exceed:

- A frame the dialer sends may be at most 256 KiB. The dialer accepts frames of up to 1 MiB.
- An address may open 20 connections a minute. A dialer past that gets HTTP 429 `rate limited` instead of an upgrade.
- An address may hold 32 connections at once, across every key and client behind it.

Every response carries `Link: <https://github.com/openwatersio/aiscast/blob/main/docs/contributor-agreement.md>; rel="terms-of-service"`, the agreement the data is shared under.

## Node identity

A node's identity is an ed25519 key pair. The node creates the 32-byte seed once and keeps it. Losing it gives the node a new identity, which needs approval again.

A node key is written as `ed25519:` followed by the 32-byte public key in unpadded base64url (RFC 4648 §5, no `=`). For example:

```
ed25519:A6EHv_POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg
```

This string is the node's id everywhere: in approval lists, in the `welcome` frame, and in the source labels of its data on other nodes.

## Connecting

The dialer opens the WebSocket to the receiver's stream URL, such as `wss://ais.openwaters.io/v1/stream`, with two request headers:

```
User-Agent: <software>/<version>
Aiscast-Node: <pubkey>.<unix ms>.<signature>
```

`User-Agent` names the software, so operators can tell nodes from other clients. aiscast sends `aiscast/<git revision>`.

`Aiscast-Node` is the proof. Its three parts are joined by `.`:

- `pubkey`: the node's public key in unpadded base64url, without the `ed25519:` prefix.
- `unix ms`: the current time in milliseconds since the Unix epoch, in decimal.
- `signature`: the ed25519 signature over the message below, in unpadded base64url.

The signed message is four lines joined by a single LF (`\n`), with no trailing newline:

```
aiscast-node
<pubkey>
<host>
<unix ms>
```

`host` is the authority of the URL being dialed, as it appears in the URL: the host name, plus `:port` when the URL names a port. The receiver checks the signature against the `Host` header of the request, so a proof made for one node does not open a connection to another.

The dialer MUST make a new proof for every connection. It sends no token: the proof is its only credential.

## Verifying the proof

The receiver MUST check, in order:

1. The header has three `.`-separated parts, the key decodes to 32 bytes, the time parses as an integer, and the signature verifies over the message built with the request's `Host` header.
2. The time is within 5 minutes of the receiver's clock, in either direction.
3. The key is not the receiver's own. The dialer MUST stop dialing that entry when it gets the `this node` error. This is how a node skips itself when its own address is on its peer list.

If a check fails, the receiver sends the matching [`error`](#error) frame in place of a `welcome` and closes the connection.

Then the receiver looks the key up in its approval list:

- **Approved**: the receiver MUST reject a proof whose time is not later than the last proof it accepted for that key, with the error `node proof already used`. This stops a captured header from opening a second connection. It then serves the connection in the `peer` role.
- **Not approved**: the receiver SHOULD log the key, the `User-Agent` and the remote address, so the operator sees a new node as soon as it starts. It serves the connection as the anonymous client it otherwise is, and MUST NOT exchange data with it.

A receiver that has no node key of its own cannot sign the reply, so it MUST serve every node as an anonymous client.

## Messages

| Frame | Sent by | When |
| --- | --- | --- |
| [`welcome`](#welcome) | receiver | First, once the proof is checked |
| [`subscribe`](#subscribe) | dialer | Once, after a verified `welcome` |
| [`unsubscribe`](#unsubscribe) | dialer | To stop events without closing |
| [`event`](#event) | receiver | One per shared reception |
| [`publish`](#publish) | dialer | Batches of the dialer's own receptions |
| [`ack`](#ack) | receiver | One per `publish`, in order |
| [`error`](#error) | receiver | When a check or a frame fails |

A receiver answers a frame it cannot parse with the error `bad frame`, and one with an unknown `type` with `unknown type`, and keeps the connection open. The stream API at [openwaters.io/api/ais](https://openwaters.io/api/ais/) has more frames, such as `register` and `key`, that a peer does not use.

### welcome

The first frame on every connection. In the `peer` role:

```json
{
  "type": "welcome",
  "sub": "ed25519:A6EHv_POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg",
  "role": "peer",
  "node": "ed25519:uvxxvq06xeS2PpyCFu5xo0quxlci7tvKcotOmzzM45Y",
  "node_sig": "bLO1YRL1xIjNAGFZScgyvpsC4yjNbz5emQDy2x9WqmgoLzzloHeWt6wO1cgMHgH-ef-IsUrZINn7XTlwtrJ_Dg",
  "terms": "https://github.com/openwatersio/aiscast/blob/main/docs/contributor-agreement.md",
  "limits": { "publish": true, "publish_frame": 1000, "connects_per_min": 20 }
}
```

| Field | Type | Meaning |
| --- | --- | --- |
| `type` | string | `welcome` |
| `sub` | string | The dialer's node key. |
| `role` | string | `peer` for an approved node. Anything else means the dialer is not approved. |
| `node` | string | The receiver's node key. Present only in the `peer` role. |
| `node_sig` | string | The receiver's ed25519 signature, in unpadded base64url, over `aiscast-node-reply`, an LF, and the dialer's whole `Aiscast-Node` header value. Present only in the `peer` role. |
| `terms` | string | The contributor agreement the data is shared under. Publishing is acceptance. |
| `limits` | object | The limits in effect, below. |

`limits` holds:

| Field | Type | Meaning |
| --- | --- | --- |
| `publish` | boolean | Whether this connection may send `publish` frames. |
| `publish_frame` | integer | The most sentences one `publish` frame may carry. |
| `publish_per_min` | integer | Sentences a minute this connection may publish. Absent for a peer, which has no such limit. |
| `connects_per_min` | integer | Connections a minute this address may open. |
| `conns`, `rate`, `area`, `mmsis`, `bbox` | | Subscription limits for ordinary clients. Absent for a peer, meaning unlimited. |

An unapproved node gets the welcome an anonymous client gets, without `node` or `node_sig`:

```json
{
  "type": "welcome",
  "sub": "anon:203.0.113.7",
  "role": "anonymous",
  "terms": "https://github.com/openwatersio/aiscast/blob/main/docs/contributor-agreement.md",
  "limits": { "conns": 2, "rate": 20, "area": 100, "mmsis": 10, "publish": false, "connects_per_min": 20 }
}
```

The dialer MUST check that `role` is `peer` and that `node_sig` verifies under the key in `node` over its own proof. If either check fails, the dialer MUST NOT subscribe or publish. It SHOULD keep the connection open and wait, since that is what an unapproved node or a server without federation looks like, and SHOULD log that it is waiting for approval.

The `node` key is the label the dialer gives everything it receives on this connection.

### subscribe

```json
{ "type": "subscribe", "origin": "local" }
```

`origin: "local"` asks for exactly the set the receiver shares with peers (see [What a node shares](#what-a-node-shares)). The receiver ignores any other fields in the frame. On a peer connection it MUST refuse a `subscribe` without `origin: "local"`, and on any other connection it MUST refuse `origin`. A refusal is an `error` frame, and the connection stays open.

No events arrive until the first `subscribe`. Sending another replaces the subscription.

### unsubscribe

```json
{ "type": "unsubscribe" }
```

Stops events until the next `subscribe`. The connection stays open, and publishing continues.

### event

One per shared reception. Multi-part messages arrive as all their parts in one frame.

```json
{
  "type": "event",
  "id": "15f3d25469c1de49dbcb36baea34eed6",
  "time": "2025-12-06T05:46:40Z",
  "source": "station:ed25519:x",
  "license": "CC0-1.0",
  "attribution": "Open Waters AIS (https://openwaters.io/ais/)",
  "station": "station:ed25519:x",
  "channel": "A",
  "nmea": ["!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23"],
  "mmsi": 244670316,
  "msg_type": "PositionReport",
  "lat": 52.37,
  "lon": 4.89,
  "message": { "MessageID": 1, "UserID": 244670316, "Valid": true, "...": "..." },
  "synthesized": false
}
```

A dialer needs only `time`, `station` and `nmea`:

| Field | Type | Meaning |
| --- | --- | --- |
| `time` | string | When the message was transmitted, RFC 3339 in UTC: the source's own timestamp when it is within 30 seconds of the receiver's clock, else the time it arrived. |
| `station` | string | The receiver's id for the station that heard it: `station:<sub>` or `station:<sub>/<receiver>` for an authenticated contributor, `udp:<hash>` for a UDP sender, or `mmsi:<n>` for a UDP sender that reported its own position. |
| `nmea` | array of strings | The sentences as received, possibly with a TAG block. Always present on a peer connection. |

The rest follow the stream API:

| Field | Type | Meaning |
| --- | --- | --- |
| `id` | string | Identifies the message content, not the reception. An unchanged static message rebroadcast every few minutes keeps its `id`. |
| `source` | string | The source kind and sender, the same as `station` without any `/<receiver>` part. |
| `license` | string | The source's license, `CC0-1.0` for everything shared with a peer. |
| `attribution` | string | The credit line a display must show. |
| `channel` | string | `A` or `B`, or empty when not known. |
| `mmsi` | integer | The transmitting vessel or station. |
| `msg_type` | string | The aisstream.io message type name, such as `PositionReport` or `ShipStaticData`. |
| `lat`, `lon` | number | The vessel's last known position, also on static messages. Absent until a position has been heard. |
| `message` | object | The decoded message, with the field names of [go-ais](https://github.com/BertoldVdb/go-ais) (`UserID` is the MMSI). |
| `synthesized` | boolean | Always `false` on a peer connection, since a node shares only receptions heard over VHF. |

### publish

The dialer's own shared receptions:

```json
{
  "type": "publish",
  "replay": true,
  "nmea": [
    "\\s:station:ed25519:x,c:1765000000000*30\\!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23"
  ]
}
```

| Field | Type | Meaning |
| --- | --- | --- |
| `nmea` | array of strings | Sentences, each with an NMEA 4.10 TAG block. All parts of a multi-part message go in the same frame, in order. |
| `replay` | boolean | Each sentence's TAG time is when it was heard, even if that is old. aiscast always sets it on a peer connection. |

Each sentence carries a TAG block in place of any it had:

- `s:` names the station that heard it, with `,`, `*` and `\` each replaced by `_`.
- `c:` is the reception time in Unix milliseconds.
- The two-hex-digit checksum after `*` is the XOR of every byte between the leading `\` and the `*`.

A frame may carry up to `publish_frame` sentences. The receiver drops any past that and counts only the ones it took in the `ack`. The dialer SHOULD batch sentences and SHOULD flush at least once a second. aiscast flushes at 500 sentences or every second.

`replay: true` covers a volunteer flushing a backlog or a link that stalled. The receiver SHOULD take the TAG time for any past time, and treat reports more than 60 seconds old as history: archived, and not streamed live. It SHOULD hold future TAG times to its usual skew window.

### ack

One per `publish` frame, in order, with the number of sentences accepted:

```json
{ "type": "ack", "n": 2 }
```

The dialer MAY ignore it.

### error

```json
{ "type": "error", "error": "node proof does not verify" }
```

`error` is one of these messages:

| Message | When | Then |
| --- | --- | --- |
| `malformed node proof` | The `Aiscast-Node` header does not have three parts. | The receiver closes the connection. |
| `node proof does not verify` | A part does not decode, or the signature does not verify for this host. | The receiver closes the connection. |
| `node proof must be within 5 minutes of the server clock` | The proof's time is too far from the receiver's clock. | The receiver closes the connection. |
| `this node` | The dialer reached its own key. | The receiver closes the connection, and the dialer stops dialing this entry. |
| `node proof already used` | An approved key sent a proof no later than its last one. | The receiver closes the connection. |
| `concurrent streams per address exceeded` | The address already holds its limit of connections. | The receiver closes the connection. |
| `a peer node subscribes with origin=local` | A peer sent `subscribe` without `origin: "local"`. | The connection stays open, unsubscribed. |
| `origin=local is for approved peers` | A connection that is not a peer sent `origin`. | The connection stays open. |
| `publish requires a token` | A connection that is not a peer, such as an unapproved node, sent `publish`. | The connection stays open, and nothing is ingested. |
| `bad frame` | A frame does not parse as a JSON object with the expected field types. | The connection stays open. |
| `unknown type` | A frame has a `type` the receiver does not know. | The connection stays open. |

A dialer that reads events too slowly fills the receiver's buffer for it. The receiver then closes the connection with WebSocket status 1008 and the reason `client too slow`, without an `error` frame.

## What a node shares

A node shares only its own volunteer receptions: sentences heard by receivers whose operators contribute them under the contributor agreement. It MUST NOT share:

- Government feeds and partner aggregates, such as Kystverket, Digitraffic, AISHub or aisstream.io. Every node can pull those itself, and some may not be re-served.
- Messages it re-encoded or made up, such as reports built from a boat's GPS.
- Own-ship reports (`!AIVDO`).
- Anything it got from a peer.
- Receptions it does not yet trust. aiscast holds back an anonymous UDP sender's receptions until another source has heard the same vessel.

When several copies of one transmission arrive, a node shares only the copy it kept. If a feed's or a peer's copy arrived first, the node's own volunteer copy is a duplicate and is not shared.

## Labelling and trust

Each side rewrites what it receives into a TAG block, the same way as a `publish` frame: an `event`'s `station` and `time` become `s:` and `c:`. It then labels it with the other node's key:

- source: `peer:<node key>`
- station: `peer:<node key>/<station>`, where `<station>` is the TAG `s:` value

Peer data is licensed CC0 under the same [contributor agreement](contributor-agreement.md) as volunteer data. A node that re-serves it SHOULD keep the `peer:` source label and credit "Open Waters AIS (https://openwaters.io/ais/)".

Peer data is self-reported: nothing on the receiving node confirms it. aiscast treats it like an anonymous UDP sender's data. It never makes a vessel trusted by itself, it reaches the raw feed only after another source has heard the vessel, and a late report from it is never accepted into a vessel's history. Other implementations SHOULD apply the same caution.

## Keeping the connection

Both ends SHOULD send WebSocket ping control frames. aiscast pings every 30 seconds and closes a connection whose ping goes unanswered for 10 seconds. A dialer SHOULD start pinging before it reads the `welcome`, so a receiver that accepts the upgrade and then stalls is dropped and redialed.

The dialer MUST reconnect when the connection ends, with backoff. aiscast starts at 1 second, doubles up to 5 minutes, and resets after a connection that lasted more than a minute. It stops only on the `this node` error.

Approval needs no change on the dialer's side. An unapproved dialer that stays connected, or keeps redialing, is welcomed as a peer on its next connection after the receiver's operator approves it.

## Test vector

These values let you check an implementation's signing and TAG blocks. They are made with fixed seeds and must never be used as real keys.

| | |
| --- | --- |
| Dialer seed | `AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8` (bytes 0 to 31) |
| Dialer key | `ed25519:A6EHv_POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg` |
| Receiver seed | `__79_Pv6-fj39vX08_Lx8O_u7ezr6uno5-bl5OPi4eA` (bytes 255 down to 224) |
| Receiver key | `ed25519:uvxxvq06xeS2PpyCFu5xo0quxlci7tvKcotOmzzM45Y` |
| Host | `ais.example.org` |
| Time | `1765000000000` |

Signed message, with `\n` for LF:

```
aiscast-node\nA6EHv_POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg\nais.example.org\n1765000000000
```

`Aiscast-Node` header:

```
A6EHv_POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg.1765000000000.GZ078fjqZ4ULduVTZIB4gXa4xQtTpjod5K3pAERN0OW3w9ZTgMAjQV3rjWYOewAFoGQM1nWPzKe6BisPIfKtBw
```

`node_sig` from the receiver:

```
bLO1YRL1xIjNAGFZScgyvpsC4yjNbz5emQDy2x9WqmgoLzzloHeWt6wO1cgMHgH-ef-IsUrZINn7XTlwtrJ_Dg
```

TAG block for station `station:ed25519:x` at that time:

```
\s:station:ed25519:x,c:1765000000000*30\!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23
```

## Joining the network

aiscast compiles its peer list into [server/peers.go](../server/peers.go). Today it holds Open Waters, at `wss://ais.openwaters.io/v1/stream`. To join, run a node that dials it, and send its node key to hello@openwaters.io. Add the Open Waters key to your own approval list so you accept its connections too.

## Limitations

- The network is a star around Open Waters. Data travels one hop, so nodes other than Open Waters don't see each other's receivers.
- The proof binds the host name, which the receiver reads from the request's `Host` header. A node that receives another node's proof could replay it within five minutes to a server that accepts any `Host`.
- Nothing checks the CC0 terms on peer data. They rest on each node serving the same contributor agreement, which approval is expected to confirm.
- Moderation is local. Revoking a station or purging data on one node does not reach data it already sent to a peer.
- Receptions made while a connection is down are not sent when it comes back.
