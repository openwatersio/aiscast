# Federation protocol

AIS servers that speak this protocol form one network. Each node connects to the nodes it peers with, proves who it is with an ML-DSA-44 key, and, once the other node's operator approves it, exchanges what its volunteer receivers hear as it arrives. This document is for anyone writing a server that joins the network. aiscast is the reference implementation: [server/peers.go](../server/peers.go) and the `/v1/stream` handler in [server/stream.go](../server/stream.go).

The words MUST, SHOULD and MAY are used as in RFC 2119.

## Overview

A connection has two ends. The **dialer** opens a WebSocket to the other node's `/v1/stream` endpoint. The **receiver** accepts it. Either node can be either end, and a node usually dials every node it peers with. One connection carries data in both directions:

1. The dialer sends a signed proof in an HTTP header on the WebSocket upgrade. The proof names both the dialer's node id and the receiver's.
2. The receiver checks the proof. If the dialer is approved, it answers with a welcome frame in the `peer` role, carrying its own public key, a signature over the dialer's proof, and where the dialer should resume sending.
3. The dialer checks that signature. It then subscribes to the receiver's shared receptions, resuming after the last one it got, and starts publishing its own.

The node whose receiver heard a transmission is its **origin**. A node MAY forward what it got from one peer to another, labeled with the origin (see [Forwarding](#forwarding)).

## Node identity

A node's identity is an ML-DSA-44 key pair (FIPS 204). The node creates the 32-byte seed once and keeps it. Losing it gives the node a new identity, which needs approval again.

A public key is 1,312 bytes, too long to use as a name, so a node is named by its **node id**: `aisn1` followed by the first 16 bytes of SHA-256 over the public key, in lowercase unpadded base32 (RFC 4648 §6). For example:

```
aisn1t4ihmrgbbbcsnlz3zaeynafqkq
```

The node id names the node everywhere: in peer lists, in approval lists, in the welcome frame, and in the source labels of its data on other nodes.

Signatures are ML-DSA-44 signatures of 2,420 bytes, over the messages given below, with an empty context string. A node MAY sign with the hedged or the deterministic variant. Both verify the same way.

## Connecting

A node's peer list gives each peer's stream URL and node id. A node skips any entry whose node id is its own.

The dialer opens a WebSocket (RFC 6455) to the receiver's stream URL, such as `wss://ais.openwaters.io/v1/stream`, with two request headers:

```
User-Agent: <software>/<version>
Aiscast-Node: <pubkey>.<unix ms>.<signature>
```

`User-Agent` names the software, so operators can tell nodes from other clients. aiscast sends `aiscast/<git revision>`.

`Aiscast-Node` is the proof. Its three parts are joined by `.`:

- `pubkey`: the dialer's public key in unpadded base64url (RFC 4648 §5, no `=`).
- `unix ms`: the current time in milliseconds since the Unix epoch, in decimal.
- `signature`: the dialer's signature over the message below, in unpadded base64url.

The header is about 5,000 bytes. A reverse proxy in front of a node MUST accept request headers that large.

The signed message is four lines joined by a single LF (`\n`), with no trailing newline:

```
aiscast-node
<dialer node id>
<receiver node id>
<unix ms>
```

The receiver's node id comes from the dialer's peer list. Because the proof names the node it was made for, a proof sent to one node does not open a connection to another, whatever host name either one answers to.

The dialer MUST make a new proof for every connection.

## Verifying the proof

The receiver MUST check, in order:

1. The header has three `.`-separated parts, the key decodes to an ML-DSA-44 public key, and the time parses as an integer. If not, it sends an error frame and closes.
2. The signature verifies over the message built with the dialer's node id, computed from the key in the header, and the receiver's own node id. If not, it sends an error frame and closes. A proof made for another node fails here, as does one from a dialer whose peer list holds the wrong node id for this address.
3. The time is within 5 minutes of the receiver's clock, in either direction. If not, it sends an error frame and closes.

Then the receiver looks the dialer's node id up in its approval list:

- **Approved**: the receiver MUST reject a proof whose time is not later than the last proof it accepted for that node, with the error `node proof already used`. This stops a captured header from opening a second connection to the same receiver. It then serves the connection in the `peer` role.
- **Not approved**: the receiver SHOULD log the node id, the `User-Agent` and the remote address, so the operator sees a new node as soon as it starts. It serves the connection as the anonymous client it otherwise is. It MUST NOT exchange data with it.

A receiver that has no node key of its own cannot sign the reply, so it MUST serve every node as an anonymous client.

## Welcome

The first frame on every connection is a welcome. In the `peer` role it carries extra fields:

```json
{
  "type": "welcome",
  "sub": "aisn1t4ihmrgbbbcsnlz3zaeynafqkq",
  "role": "peer",
  "node": "aisn1vnrse7abjjksah3i3pnxutwmhy",
  "node_key": "<receiver public key, unpadded base64url>",
  "node_sig": "<signature, unpadded base64url>",
  "resume": { "epoch": "k3v9x2", "seq": 48120 },
  "terms": "https://github.com/openwatersio/aiscast/blob/main/docs/contributor-agreement.md",
  "limits": { "publish": true, "publish_frame": 1000, "connects_per_min": 20 }
}
```

- `sub` is the dialer's node id.
- `node` is the receiver's node id, and `node_key` its public key.
- `node_sig` is the receiver's signature over `aiscast-node-reply` followed by LF and the dialer's whole `Aiscast-Node` header value.
- `resume` is the last publish frame the receiver got from this dialer, if any (see [Resuming](#resuming)).
- `terms` links the contributor agreement that the data is shared under.
- `limits` follows the stream API. A peer has no per-minute publish limit, so `publish_per_min` is absent. `publish_frame` is the most sentences one publish frame may carry.

The dialer MUST check that `role` is `peer`, that `node` is the node id in its peer list for this URL, that `node_key` hashes to `node`, and that `node_sig` verifies under `node_key` over its own proof. If any check fails, the dialer MUST NOT subscribe or publish. It SHOULD keep the connection open and wait, since that is what an unapproved node or a server without federation looks like. It SHOULD log that it is waiting for approval.

## Exchanging receptions

After a verified welcome, the dialer sends one subscribe frame:

```json
{ "type": "subscribe", "origin": "local", "after": { "epoch": "p8d0q1", "seq": 9311 } }
```

`origin` chooses what the dialer gets:

- `local`: only receptions whose origin is the receiver.
- `all`: those, plus what the receiver forwards from other peers.

On a peer connection the receiver MUST refuse any other subscription with an error frame. On any other connection it MUST refuse `origin` with an error frame.

`after` is the last event frame the dialer got from this receiver, if any (see [Resuming](#resuming)).

### Receiver to dialer

The receiver streams one event frame per shared reception. The fields the dialer needs are:

```json
{
  "type": "event",
  "epoch": "p8d0q1",
  "seq": 9312,
  "time": "2025-12-06T05:46:40Z",
  "origin": "aisn1vnrse7abjjksah3i3pnxutwmhy",
  "station": "station:ed25519:x",
  "nmea": ["!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23"]
}
```

- `epoch` and `seq` number the frame (see [Resuming](#resuming)).
- `time` is the reception time, RFC 3339.
- `origin` is the node id of the reception's origin.
- `station` is the origin's id for the station that heard it.
- `nmea` is the raw sentences as received, possibly with a TAG block. A multi-part message arrives as all its parts in one frame.

Event frames also carry the decoded message and other fields from the stream API, which the dialer MAY ignore.

### Dialer to receiver

The dialer sends its shared receptions as publish frames:

```json
{
  "type": "publish",
  "replay": true,
  "epoch": "k3v9x2",
  "seq": 48121,
  "nmea": [
    "\\s:station:ed25519:x,c:1765000000000*30\\!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23"
  ]
}
```

Each sentence carries an NMEA 4.10 TAG block in place of any it had:

- `s:` names the station that heard it, with `,`, `*` and `\` each replaced by `_`.
- `c:` is the reception time in Unix milliseconds.
- The two-hex-digit checksum after `*` is the XOR of every byte between the leading `\` and the `*`.

A publish frame holds receptions from one origin. A frame of forwarded receptions carries `"origin": "<node id>"`. A frame without `origin` holds the dialer's own.

The dialer SHOULD batch sentences, up to `publish_frame` per frame, and SHOULD flush at least once a second. aiscast flushes at 500 sentences or every second.

`replay: true` tells the receiver that each sentence's TAG time is when it was heard, even when that is older than the receiver's usual clock-skew window. That happens when a volunteer flushes a backlog, the link stalls, or a peer resumes. The receiver SHOULD take the TAG time for any past time and treat reports older than 60 seconds as history, archived and not streamed live. It SHOULD hold future TAG times to its usual skew window.

The receiver answers each publish frame with `{"type": "ack", "n": <sentences accepted>}`. The dialer MAY ignore it.

The dialer SHOULD apply the same TAG rewriting to what it receives before ingesting it, so the station and time from the event frame stay with each sentence.

### Resuming

Each node numbers the data frames it sends to a peer, so a peer that reconnects picks up where it left off instead of losing what was sent while the link was down.

- `epoch` is a random string the sender chooses when its process starts.
- `seq` counts up by one for each event or publish frame the sender sends within the epoch.

A sender SHOULD keep at least the last 10 minutes of frames for each peer. When a peer asks to resume after a frame it still holds, in the same epoch, the sender replays every later frame first, then goes on live. When it no longer holds that frame, or the epoch has changed, it starts from the oldest frame it holds. A replayed event frame is older than live data, so the dialer treats it by `time` with the same 60-second rule as a publish frame with `replay: true`.

The dialer resumes with `after` in its subscribe frame. The receiver tells the dialer where to resume with `resume` in its welcome.

## What a node shares

A node shares its own volunteer receptions: sentences heard by receivers whose operators contribute them under the contributor agreement. It MUST NOT share:

- Government feeds and partner aggregates, such as Kystverket, Digitraffic, AISHub or aisstream.io. Every node can pull those itself, and some may not be re-served.
- Messages it re-encoded or made up, such as reports built from a boat's GPS.
- Own-ship reports (`!AIVDO`).
- Receptions it does not yet trust. aiscast holds back an anonymous UDP sender's receptions until another source has heard the same vessel.

When several copies of one transmission arrive, a node shares only the copy it kept. If a feed's or a peer's copy arrived first, the node's own volunteer copy is a duplicate and is not shared.

### Forwarding

A node MAY also forward receptions it got from one peer to another peer that subscribed with `origin: all`. When it does:

- It MUST keep the origin's node id and station unchanged.
- It MUST NOT send a reception back to its origin.
- It forwards only the copy it kept, under the same dedupe rule as its own receptions. A copy that comes back around a loop is a duplicate of one it already has, so it stops there.

Whether a node forwards is its operator's choice, not part of the protocol. aiscast does not forward, and peers only with Open Waters, which makes a network of aiscast nodes a star around Open Waters.

## Labelling and trust

A node labels what it receives on a peer connection with the reception's origin:

- source: `peer:<origin node id>`
- station: `peer:<origin node id>/<station>`, where `<station>` is the TAG `s:` value

Peer data is licensed CC0 under the same [contributor agreement](contributor-agreement.md) as volunteer data. A node that re-serves it SHOULD keep the `peer:` source label and credit "Open Waters AIS (https://openwaters.io/ais/)".

Peer data is self-reported: nothing on the receiving node confirms it. A forwarded reception's origin is as reported by the peer that forwarded it. aiscast treats peer data like an anonymous UDP sender's data. It never makes a vessel trusted by itself, it reaches the raw feed only after another source has heard the vessel, and a late report from it is never accepted into a vessel's history. Other implementations SHOULD apply the same caution.

## Retraction

An origin can take back receptions it already shared, such as a station found to be faulty or spoofed, or one whose owner withdraws it:

```json
{
  "type": "retract",
  "origin": "aisn1vnrse7abjjksah3i3pnxutwmhy",
  "station": "station:ed25519:x",
  "since": "2025-12-06T00:00:00Z",
  "until": "2025-12-06T06:00:00Z",
  "reason": "faulty"
}
```

- `origin` is the node whose receptions are retracted.
- `station`, if present, limits the retraction to one station. Without it, the retraction covers every reception from `origin` in the time range.
- `since` and `until` bound the reception times, RFC 3339. `until` MAY be absent, meaning up to now.
- `reason` is `faulty`, `spoofed` or `withdrawn`, for the operator's log.

Either end of a peer connection MAY send a retract frame. A node MUST accept one only from the origin itself, or from a peer that sent it receptions from that origin. It MUST then drop the retracted receptions from live views, SHOULD delete them from its history, and SHOULD pass the retraction on to every peer it forwarded that origin's receptions to.

## Keeping the connection

Both ends SHOULD send WebSocket pings. aiscast pings every 30 seconds and closes a connection whose ping goes unanswered for 10 seconds. A dialer SHOULD start pinging before it reads the welcome, so a receiver that accepts the upgrade and then stalls is dropped and redialed.

The dialer MUST reconnect when the connection ends, with backoff. aiscast starts at 1 second, doubles up to 5 minutes, and resets after a connection that lasted more than a minute.

Approval needs no change on the dialer's side. An unapproved dialer that stays connected, or keeps redialing, is welcomed as a peer on its next connection after the receiver's operator approves it.

## Errors

Errors arrive as `{"type": "error", "error": "<message>"}`. During the handshake the receiver sends:

| Message | Meaning |
| --- | --- |
| `malformed node proof` | The header does not have three parts, or a part does not decode. |
| `node proof does not verify` | The signature does not verify for this receiver. |
| `node proof must be within 5 minutes of the server clock` | The proof's time is too far from the receiver's clock. |
| `node proof already used` | An approved node sent a proof no later than its last one. |

After the welcome, a peer that subscribes with an `origin` other than `local` or `all` gets `a peer node subscribes with origin=local or origin=all`, and a client that is not a peer and sends `origin` gets `origin is for approved peers`.

## Test vector

These values let you check an implementation's node ids and signing. They are made with fixed seeds and must never be used as real keys. The signatures use the deterministic variant of ML-DSA-44, so they reproduce exactly. Public keys and signatures are too long to print, so the table gives their SHA-256 in hex.

| | |
| --- | --- |
| Dialer seed | `AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8` (bytes 0 to 31) |
| Dialer public key, SHA-256 | `9f107644c1084526af3bc8098680b05499a2325a644e388fb4f970e058d19d46` |
| Dialer node id | `aisn1t4ihmrgbbbcsnlz3zaeynafqkq` |
| Receiver seed | `__79_Pv6-fj39vX08_Lx8O_u7ezr6uno5-bl5OPi4eA` (bytes 255 down to 224) |
| Receiver public key, SHA-256 | `ab63227c014a55201f68dbdb7a4ecc3e669f736515549713fb003560278c9515` |
| Receiver node id | `aisn1vnrse7abjjksah3i3pnxutwmhy` |
| Time | `1765000000000` |

Signed message, with `\n` for LF:

```
aiscast-node\naisn1t4ihmrgbbbcsnlz3zaeynafqkq\naisn1vnrse7abjjksah3i3pnxutwmhy\n1765000000000
```

| | SHA-256 |
| --- | --- |
| Dialer signature | `d70119c0f7f5b0abd009ffce17e86dba51e99867f9b50c1b6415191d5b54cb81` |
| `Aiscast-Node` header value (4,992 bytes) | `974c4606052f1829e9166e9a59672202176804676cc252d459e0fc1782e4385a` |
| `node_sig` from the receiver | `b6aaed2ae25c1a46d0339358d8a6a9fe16966e548287b2bee4b2a4c80584bb35` |

TAG block for station `station:ed25519:x` at that time:

```
\s:station:ed25519:x,c:1765000000000*30\!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23
```

## Joining the network

aiscast compiles its peer list into [server/peers.go](../server/peers.go). Today it holds Open Waters, at `wss://ais.openwaters.io/v1/stream`, with its node id. To join, run a node that dials it, and send its node id to hello@openwaters.io. Add the Open Waters node id to your own approval list so you accept its connections too.

## Limitations

- Nothing checks the CC0 terms on peer data. They rest on each node serving the same contributor agreement, which approval is expected to confirm.
- A forwarded reception's origin is unsigned. A node trusts the peer that forwarded it to report the origin honestly.
- A retraction reaches only nodes that follow it, and cannot recall data a node already served to its own clients.
- Resuming covers only as far back as the sender's buffer, 10 minutes by default. A longer outage loses the rest.
- A node cannot change its key without a new node id and new approvals.
