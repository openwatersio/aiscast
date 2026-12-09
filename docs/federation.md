# Federation protocol

AIS servers that speak this protocol form one network. Each node connects to the nodes it peers with, proves who it is with an ed25519 key, and, once the other node's operator approves that key, exchanges what its own volunteer receivers hear as it arrives. This document is for anyone writing a server that joins the network. aiscast is the reference implementation: [server/peers.go](../server/peers.go) and the `/v1/stream` handler in [server/stream.go](../server/stream.go).

The words MUST, SHOULD and MAY are used as in RFC 2119.

## Overview

A connection has two ends. The **dialer** opens a WebSocket to the other node's `/v1/stream` endpoint. The **receiver** accepts it. Either node can be either end, and a node usually dials every node it peers with. One connection carries data in both directions:

1. The dialer sends a signed proof of its node key in an HTTP header on the WebSocket upgrade.
2. The receiver checks the proof. If the key is approved, it answers with a welcome frame in the `peer` role, carrying its own key and a signature over the dialer's proof.
3. The dialer checks that signature. It then subscribes to the receiver's shared receptions and starts publishing its own.

Data travels one hop. A node never passes on what it got from a peer, so receptions cannot loop.

## Node identity

A node's identity is an ed25519 key pair. The node creates the 32-byte seed once and keeps it. Losing it gives the node a new identity, which needs approval again.

A node key is written as `ed25519:` followed by the 32-byte public key in unpadded base64url (RFC 4648 §5, no `=`). For example:

```
ed25519:A6EHv_POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg
```

This string is the node's id everywhere: in approval lists, in the welcome frame, and in the source labels of its data on other nodes.

## Connecting

The dialer opens a WebSocket (RFC 6455) to the receiver's stream URL, such as `wss://ais.openwaters.io/v1/stream`, with two request headers:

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

The dialer MUST make a new proof for every connection.

## Verifying the proof

The receiver MUST check, in order:

1. The header has three `.`-separated parts, the key decodes to 32 bytes, the time parses as an integer, and the signature verifies over the message built with the request's `Host` header. If not, it sends an error frame and closes.
2. The time is within 5 minutes of the receiver's clock, in either direction. If not, it sends an error frame and closes.
3. The key is not the receiver's own. If it is, it sends the error `this node` and closes. The dialer MUST stop dialing that entry when it gets this error. This is how a node skips itself when its own address is on its peer list.

Then the receiver looks the key up in its approval list:

- **Approved**: the receiver MUST reject a proof whose time is not later than the last proof it accepted for that key, with the error `node proof already used`. This stops a captured header from opening a second connection. It then serves the connection in the `peer` role.
- **Not approved**: the receiver SHOULD log the key, the `User-Agent` and the remote address, so the operator sees a new node as soon as it starts. It serves the connection as the anonymous client it otherwise is. It MUST NOT exchange data with it.

A receiver that has no node key of its own cannot sign the reply, so it MUST serve every node as an anonymous client.

## Welcome

The first frame on every connection is a welcome. In the `peer` role it carries two extra fields:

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

- `sub` is the dialer's node key.
- `node` is the receiver's node key.
- `node_sig` is the receiver's ed25519 signature, in unpadded base64url, over `aiscast-node-reply` followed by LF and the dialer's whole `Aiscast-Node` header value.
- `terms` links the contributor agreement that the data is shared under.
- `limits` follows the stream API. A peer has no per-minute publish limit, so `publish_per_min` is absent. `publish_frame` is the most sentences one publish frame may carry.

The dialer MUST check that `role` is `peer` and that `node_sig` verifies under the key in `node` over its own proof. If either check fails, the dialer MUST NOT subscribe or publish. It SHOULD keep the connection open and wait, since that is what an unapproved node or a server without federation looks like. It SHOULD log that it is waiting for approval.

The `node` key is the label the dialer gives everything it receives on this connection.

## Exchanging receptions

After a verified welcome, the dialer sends one subscribe frame:

```json
{ "type": "subscribe", "origin": "local" }
```

`origin: "local"` asks for exactly the set the receiver shares with peers (see [What a node shares](#what-a-node-shares)). On a peer connection the receiver MUST refuse any other subscription with an error frame. On any other connection it MUST refuse `origin` with an error frame.

### Receiver to dialer

The receiver streams one event frame per shared reception. The fields the dialer needs are:

```json
{
  "type": "event",
  "time": "2025-12-06T05:46:40Z",
  "source": "station:ed25519:x",
  "station": "station:ed25519:x",
  "nmea": ["!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23"]
}
```

- `time` is the reception time, RFC 3339.
- `station` is the receiver's id for the station that heard it.
- `nmea` is the raw sentences as received, possibly with a TAG block. A multi-part message arrives as all its parts in one frame.

Event frames also carry the decoded message and other fields from the stream API, which the dialer MAY ignore.

### Dialer to receiver

The dialer sends its own shared receptions as publish frames:

```json
{
  "type": "publish",
  "replay": true,
  "nmea": [
    "\\s:station:ed25519:x,c:1765000000000*30\\!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23"
  ]
}
```

Each sentence carries an NMEA 4.10 TAG block in place of any it had:

- `s:` names the station that heard it, with `,`, `*` and `\` each replaced by `_`.
- `c:` is the reception time in Unix milliseconds.
- The two-hex-digit checksum after `*` is the XOR of every byte between the leading `\` and the `*`.

The dialer SHOULD batch sentences, up to `publish_frame` per frame, and SHOULD flush at least once a second. aiscast flushes at 500 sentences or every second.

`replay: true` tells the receiver that each sentence's TAG time is when it was heard, even when that is older than the receiver's usual clock-skew window. That happens when a volunteer flushes a backlog or the link stalls. The receiver SHOULD take the TAG time for any past time and treat reports older than 60 seconds as history, archived and not streamed live. It SHOULD hold future TAG times to its usual skew window.

The receiver answers each publish frame with `{"type": "ack", "n": <sentences accepted>}`. The dialer MAY ignore it.

The dialer SHOULD apply the same TAG rewriting to what it receives before ingesting it, so the station and time from the event frame stay with each sentence.

## What a node shares

A node shares only its own volunteer receptions: sentences heard by receivers whose operators contribute them under the contributor agreement. It MUST NOT share:

- Government feeds and partner aggregates, such as Kystverket, Digitraffic, AISHub or aisstream.io. Every node can pull those itself, and some may not be re-served.
- Messages it re-encoded or made up, such as reports built from a boat's GPS.
- Own-ship reports (`!AIVDO`).
- Anything it got from a peer.
- Receptions it does not yet trust. aiscast holds back an anonymous UDP sender's receptions until another source has heard the same vessel.

When several copies of one transmission arrive, a node shares only the copy it kept. If a feed's or a peer's copy arrived first, the node's own volunteer copy is a duplicate and is not shared.

## Labelling and trust

A node labels what it receives on a peer connection with the other node's key:

- source: `peer:<node key>`
- station: `peer:<node key>/<station>`, where `<station>` is the TAG `s:` value

Peer data is licensed CC0 under the same [contributor agreement](contributor-agreement.md) as volunteer data. A node that re-serves it SHOULD keep the `peer:` source label and credit "Open Waters AIS (https://openwaters.io/ais/)".

Peer data is self-reported: nothing on the receiving node confirms it. aiscast treats it like an anonymous UDP sender's data. It never makes a vessel trusted by itself, it reaches the raw feed only after another source has heard the vessel, and a late report from it is never accepted into a vessel's history. Other implementations SHOULD apply the same caution.

## Keeping the connection

Both ends SHOULD send WebSocket pings. aiscast pings every 30 seconds and closes a connection whose ping goes unanswered for 10 seconds. A dialer SHOULD start pinging before it reads the welcome, so a receiver that accepts the upgrade and then stalls is dropped and redialed.

The dialer MUST reconnect when the connection ends, with backoff. aiscast starts at 1 second, doubles up to 5 minutes, and resets after a connection that lasted more than a minute. It stops only on the `this node` error.

Approval needs no change on the dialer's side. An unapproved dialer that stays connected, or keeps redialing, is welcomed as a peer on its next connection after the receiver's operator approves it.

## Errors

Errors arrive as `{"type": "error", "error": "<message>"}`. During the handshake the receiver sends:

| Message | Meaning |
| --- | --- |
| `malformed node proof` | The header does not have three parts. |
| `node proof does not verify` | A part does not decode, or the signature does not verify for this host. |
| `node proof must be within 5 minutes of the server clock` | The proof's time is too far from the receiver's clock. |
| `this node` | The dialer reached its own key. Stop dialing this entry. |
| `node proof already used` | An approved key sent a proof no later than its last one. |

After the welcome, a peer that subscribes without `origin: "local"` gets `a peer node subscribes with origin=local`, and a client that is not a peer and sends `origin` gets `origin=local is for approved peers`.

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
- The proof binds the host name, which the receiver reads from the request's `Host` header. A node that receives another node's proof could replay it within five minutes to a server that accepts any `Host`. A later version of the protocol will bind the proof to the receiving node's key instead.
- Nothing checks the CC0 terms on peer data. They rest on each node serving the same contributor agreement, which approval is expected to confirm.
- Moderation is local. Revoking a station or purging data on one node does not reach data it already sent to a peer.
