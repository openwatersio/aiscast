# Access tiers and limits

Open Waters AIS has free Anonymous and Personal tiers for non-commercial use. Anyone can feed data. Qualifying receiver contributors get higher limits and free commercial access within those limits. For other commercial use, [compare paid plans](https://openwaters.io/ais/pricing/). Each data source keeps its own [license and attribution requirements](https://openwaters.io/ais/#license).

## Tiers at a glance

| Limit or feature                 | Anonymous     | Personal | Contributor                      |
| -------------------------------- | ------------- | -------- | -------------------------------- |
| Cost                             | Free          | Free     | Free                             |
| Commercial use                   | No            | No       | Yes, for qualifying contributors |
| Concurrent streams               | 2 per address | 2        | 5                                |
| Messages per second per stream   | 20            | 50       | 200                              |
| Subscribed area (square degrees) | 100           | 400      | Unlimited                        |
| Vessel IDs per subscription      | 10            | 50       | 200                              |
| Lookup by IMO number             | No            | No       | Yes                              |
| Lookup by ENI                    | Yes           | Yes      | Yes                              |
| Area and list queries per minute | 20            | 60       | Counted with other requests      |
| Track history                    | 7 days        | 7 days, or all with a free account | All          |
| Raw NMEA feed (`/v1/nmea`)       | No            | No       | Yes                              |

aiscast enforces limits per token, and per network address on top of that. One address gets at most 32 concurrent streams, no matter how many tokens are behind it (2 without a token, or 5 from a network that feeds by UDP). That is roomy enough for a marina, a carrier-grade NAT, or a VPN exit, and it still makes minting many tokens pointless. When you exceed a per-second rate, aiscast thins the stream: you get fewer messages and the connection stays up. When you exceed a connection, area, or MMSI-list limit, aiscast refuses the request with a message that says so. The MMSI list bounds how many vessels you follow, not the area, so every tier allows a world-wide MMSI subscription. Contributor and paid plans can also follow vessels by IMO number. Each IMO counts as one entry on the same list and follows up to 10 vessels, since some IMO numbers are reported by more than one. Every tier sees the IMO number in the vessels it gets back. Every tier can also look vessels up by ENI, the eight-digit number of an inland vessel. Each ENI counts as one entry on the same list and answers with up to 10 vessels on `/v1/vessels`, since an ENI typed into a transponder by hand can be reported by more than one. The stream takes no ENI.

## What each tier is for

**Anonymous** is for a first try and for the public map. Open the viewer, subscribe to a region or follow up to ten vessels by MMSI on `/v1/stream`, and ask `/v1/vessels` what is in an area. There is no sign-up. Two concurrent streams per network address, so a reconnect on a flaky link still works and a plotter and a phone on one boat both work.

**Personal** is for non-commercial use, such as a chart plotter or a hobby project. aiscast mints a personal token for a keypair you generate, when you sign the request with it. It costs nothing, needs no account, and never expires unless you ask for a token that does. A token from a free [Open Waters account](https://openwaters.io/account) also reads track history from more than 7 days ago. Two concurrent streams, 50 messages a second each, a 20°×20° area or up to 50 vessels followed by MMSI wherever they go: enough for a chart plotter, a home dashboard, a buddy-boat tracker, or a regional app. Personal tokens can also publish what their own receiver hears, which is the first step to becoming a feeder.

**Feeder** is earned by feeding, and there is no application. When the station behind a personal token has been credited with at least 1,000 messages the network had not already heard in the last 24 hours, aiscast treats every connection that token makes as a feeder: five streams, 200 messages a second per stream, any area, up to 200 vessels by MMSI or IMO per subscription, and the raw NMEA feed. The tier lapses when the rolling count falls below 1,000 and returns when you qualify again. UDP stations can qualify for the same tier when their network is credited with 1,000 such messages in 24 hours. Anonymous and Personal connections from that network then get feeder limits. Each source address is its own UDP station, so a receiver whose IPv6 privacy address rotates keeps its count. `/v0/stream` is the exception, since it always needs a token. A UDP station that sends its own ship's position (`!AIVDO`) does not earn the tier this way, because that position is self-reported and anyone can claim it. Feed such a receiver with a token instead. The same network means the same IPv4 address, or the same IPv6 /64, so read from the network your receiver feeds from. A receiver that sends over IPv4 and an app that reads over IPv6 do not match. Behind a shared address, such as carrier-grade NAT, one feeder lifts every connection from that address. Binding your address to your token on the token page adds credit: the UDP station counts toward the token from anywhere, and takes the token's station name. The token still works from every address.

A token can also draw on limits it shares with other tokens of the same owner, such as a plan. See [Shared allowances](#shared-allowances).

**Commercial plans.** [Fleet, Region, and World](https://openwaters.io/ais/pricing/) are available through self-serve checkout with a trial. Fleet follows specific vessels worldwide by MMSI or IMO. Region and World also support area subscriptions. The pricing page lists current prices and plan limits. Contact Open Waters for a Custom plan with negotiated limits and an SLA.

## Shared allowances

An operator can give aiscast an entitlement feed that groups keys under one owner, with the owner's UDP stations and an optional plan. [server/README.md](../server/README.md) has the format. A personal or paid `acct:` token whose key the feed lists under an owner can then use up to three allowances:

| Allowance | Who has it                                                                | Counted by |
| --------- | ------------------------------------------------------------------------- | ---------- |
| Plan      | Tokens whose owner has an active plan                                     | The owner  |
| Feeder    | Tokens whose owner's stations together qualify                            | The owner  |
| Its own   | Every token: personal limits, or feeder limits when its station qualifies | The token  |

An owner qualifies when its stations together deliver 1,000 new messages in 24 hours. Each station counts once, whether it sends with one of the owner's tokens or by UDP from one of the owner's addresses. The feeder and plan allowances come with the raw NMEA feed and lookup by IMO number. Feeder and partner tokens keep their own limits.

Each stream and request uses the first allowance, in the order plan, feeder, own, that admits all of it. Limits from different allowances are never added together. For example, take a plan that follows vessels by MMSI only, beside feeder limits. An area subscription uses feeder limits and a list of 300 vessels uses the plan. A subscription that asks for an area and 300 vessels is refused, because no one allowance admits both. A stream that has not subscribed, or only sends data, uses the token's own allowance, or a shared one when the token's own streams are all in use. On `/v1/stream`, each subscribe frame can move the socket to another allowance. The `welcome` frame's `limits` are always the token's own, so a client that reads only those never asks for more. A token with more than one allowance also gets them all in the welcome's `allowances` list, in the order they are tried, so a client can fit its subscription within any of them. A shared allowance can have all its streams in use, and a subscription that needs one is then refused with the stream cap while the socket keeps its earlier subscription.

- The shared allowances count concurrent streams and stream connections across all of the owner's tokens, so more keys do not add streams.
- A token never gets less than its own allowance. When the owner's streams are all in use, a token can still open streams on its own.
- Area and list queries on a shared allowance count toward the per-address request limit, as a feeder's do.
- Personal tokens can also publish while they use a plan.
- A stream that uses a plan or feeder allowance closes when that allowance ends or its limits change.
- When aiscast has had no valid feed for 5 minutes, or the longer window its operator sets, tokens fall back to their own allowance and are never refused for it. Paid `acct:` tokens stop working until a valid feed arrives.

## Sending data

- **Authenticated** (AIS-catcher `-Q wssmqtt://x:<token>@…` or `-H … USERPWD x:<token>`, the Signal K plugin, `/v1/stream` publish): 6,000 sentences per minute per token, 1,000 per frame, 1 MB per HTTP post or MQTT packet. Your station appears under your token's id, and aiscast credits the data to you. Nodes the operator lists in `NODE_SUBS` publish over `/v1/stream` without this limit; see [Run a node](../README.md#run-a-node). MQTT is the realtime path: AIS-catcher publishes each message as it is decoded, where its HTTP output batches on an interval.
- **UDP** (`udp.ais.openwaters.io:10110`, any forwarder): no token, 500 sentences per second per source address. UDP carries no authentication, so a station is named by a hash of its address, `udp:<id>`, and keeps that name only while its address stays the same. aiscast treats its reports as it treats any station's: it checks each one for plausibility, serves the ones that pass, and counts the ones that fail against the station. Feeding by UDP earns the feeder tier for connections from the same network. If you want credit and a station name for a receiver that can only send UDP, get it a port of its own.
- **UDP on your station's own port** (`POST /v1/udp-port` with a personal token): 6,000 lines per minute per port, and the limit per source address above. Everything sent to the port is your station's, from any address, so it appears under your token's id and earns you the feeder tier as authenticated data does. Own-vessel sentences (`!AIVDO`) sent there are published as a vessel your station heard, and do not name the station. Ones your software marks as built from GPS (TAG `s:self`) are dropped. You can name it in your Open Waters account. Anyone who knows the port, or finds it by scanning, can send to it. If someone else does, ask for another with `{"rotate": true}`, up to 3 times a day. One address can get 10 ports a day and 50 in 30 days, rotations included, where an IPv6 /48 counts as one address. If the server runs out of ports, it takes back ports that have been silent for a year, and ports assigned over a day ago that never received an AIS sentence.

Paid and hand-issued partner tokens can only read. A send with one is refused with a message that says so and points to a station's token.

Tokens do not block bad data, and the lack of one does not mark data as bad. Rate caps and plausibility checks (impossible position jumps, invalid identifiers) catch it for every station alike. `/v1/stations` shows how many of each station's position reports were rejected and marks a station `flagged` when its impossible jumps cover many vessels. These checks compare a report with what is already known of the vessel, so they do not catch a sender that makes up vessels nobody else hears, or relays plausible reports from elsewhere. aiscast can revoke a token or block a UDP station, and every message is archived with its source, so aiscast can purge a bad source. Report a problem station to hello@openwaters.io.

## Everything else

aiscast rate-limits every HTTP endpoint per network address:

- 120 requests per minute for `/v1/vessels/{mmsi}`, a search on `/v1/vessels?q=`, `/v1/vessels/{mmsi}/track`, `/v1/stations`, `/v1/stats`, and `/mcp`. From the feeder tier up, area and list queries count toward it too.
- 20 area and list queries per minute on `/v1/vessels` without a token, and 60 with a personal token, apart from the 120 above. These are requests that name a `bbox`, an `around`, or a list of vessels. They are the expensive answers, and a client that wants continuous updates subscribes to `/v1/stream` instead of polling. A personal token's budget counts per address, like the anonymous one, since anyone can mint a token. It also counts per token, so a token used from several addresses has 60 a minute in all. A refusal from the token's own budget says so.
- 12 track requests per minute without a token, apart from the 120 above. With a token, tracks count toward the shared limit.
- Track history from the last 7 days without an account. A track that starts earlier, over HTTP or from the MCP tool, needs a personal token that belongs to a free Open Waters account, or a feeder, partner, or paid token. Otherwise it gets a `403` that says so, and never a shortened track. [Sign in](https://openwaters.io/account) and create an API token there. A new account works within a minute. While aiscast cannot reach the accounts service, it reads the accounts it already knew and does not refuse a personal token it is unsure of. A server with no entitlement feed has no accounts, and does not apply this.
- A search on `/v1/vessels?q=` returns at most 50 vessels, and an area answer takes at most 500 vessels last heard more than 30 minutes ago; both say when they cut the list. A track returns at most 1,000 positions anonymous or with a personal token, and 5,000 at the feeder tier and above, and covers at most 366 days per request. Below the feeder tier, anonymous and personal tracks that ask for an interval and reach past the last 48 hours have it rounded up to whole minutes. An MCP tool call is one request, and the area and MMSI limits above apply to each call as they do to `/v1/vessels`. A call that answers an area, a list of vessels, or a track also counts against that budget, the same one `/v1/vessels` and the track endpoint count against. A call returns at most 200 rows (50 unless asked) and says when it cut the list.
- 600 requests per minute for the vector tiles on `/v1/vessels/tiles/{z}/{x}/{y}`, apart from the limits above. A map view is about 20 tiles, so this covers panning and a reload every 10 to 30 seconds. The area cap does not apply to tiles: a tile holding more than 2,000 vessels keeps the most recently heard one in each 8-pixel cell, and that bounds what any tile costs. `/v1/vessels/tiles.json` counts toward the shared limit.
- 10 per minute for `/v1/keys` and the in-band `register` frame on `/v1/stream`, in one shared window. One address is given tokens for at most 5 new keys an hour. A key that has held a token before does not count, so a client that renews a short-lived token is not affected. One token is all a client ever needs, and a shared address may hold several clients.
- 20 stream connections per minute per token across `/v1/stream` and `/v1/nmea`, or per owner for the shared allowances, and 10 per minute per address without a token. `/v0/stream` counts 20 per address, because its token arrives after the handshake. A working client connects once and waits between reconnects.

A request past a limit gets a `429` with a `Retry-After` header. The body names the limit and says what to do instead.

## Penalties

A client that keeps sending after its `429`s earns a strike. During a penalty, aiscast refuses every request it makes to an endpoint with a limit before counting it against a limit or answering it, except on `/v0/stream`, which counts a connection before its token arrives: a `429` with `Retry-After` over HTTP, whose body starts with `held:` and names the penalty, an error frame on `/v0/stream` once the subscription names the token, and CONNACK code 3 on MQTT.

- A strike is a minute in which a caller is refused, by one limit, as many times as that limit allows in a minute, and at least 10 times. A client that stops at its first `429` gets there only if it had twice the limit in flight at once. Otherwise, reaching it means sending twice the limit in a minute and ignoring the refusals along the way. A tight reconnect loop is the same rule applied to the connection limit, except on `/v0/stream`, whose token arrives only after the connection opens.
- Each strike sets a longer penalty: 1 minute, 5 minutes, 30 minutes, 6 hours, then 24 hours for every strike after that. A caller earns at most one strike a minute. Each full day without a new strike forgives one.
- Requests refused during a penalty do not add strikes. A caller that is still going past its limits when the penalty ends earns the next one.
- A client that waits for `Retry-After`, and never has more than its limit in flight at once, gets one strike at most.
- Without a token, the strike goes to the address. With a personal token, it goes to the token, and also to the address when the limit counts by address, since anyone can mint another token. A personal token is only struck for refusals it got itself, so a neighbor refused once at a shared address is not struck along with the client that went past the limit.
- An address under penalty cannot be given a token for a new key over `/v1/keys` or the `register` frame. A personal token issued after the penalty began is held at that address too. A personal token issued before the penalty passes it, unless the token has strikes of its own. A key that held a token before the penalty can renew it during the penalty, under the same condition, and the new token passes too. This way, one client behind a campus or carrier NAT does not lock out neighbors who already hold tokens.
- Feeder, partner, and paid tokens, and personal tokens whose own station earns the feeder tier or who use a shared feeder or plan allowance, earn strikes for the token only, and only from limits that count by the token, such as stream connections. A penalty on their address does not hold them.
- A personal token that gets the feeder tier from its network's UDP stations is treated as a personal token here.
- A token that carries its own request limit is never struck or held. Its limit still applies.
- When 8 IPv6 /64s inside one /48 are under penalty at the same time, the /48 earns a strike, and its penalty holds every address inside it.
- Sending data over an open connection, `/v1/receive`, and `udp.ais.openwaters.io:10110` are never penalized. A feeder past its publish or post limit loses what it sent over the limit. A penalty does hold a feeder token's new stream and MQTT connections, and a penalty on a token drops what arrives on its station's own UDP port while it lasts.
- A penalty does not close streams that are already open.

Strikes and penalties carry over when the server restarts, and time it is down counts toward them.

A token can carry its own request limit. aiscast then counts requests to the endpoints that share the request limit by the name the token was issued to, not by address, so a server that shares its address with other clients keeps its own budget. Tokens issued to the same name, such as a token and its replacement, share one budget. The limit can also be lifted altogether, and then the tile limit no longer applies either. Write to hello@openwaters.io if you need one.

Behind the proxy, the client address is the last hop of `X-Forwarded-For`. Every per-address limit on requests, connections, and tokens counts an IPv6 /64 as one address. The UDP limit counts each source address, since each is its own station. aiscast disconnects a client that cannot keep up with its stream (1,024 queued events) and gives a close reason.

## Revocation

Personal tokens do not expire, unless the request that minted one asked for a `ttl` of 5 minutes to 30 days. Expiry, like revocation, takes effect from the next connection. aiscast can revoke a token to handle misuse. It refuses a revoked token on every endpoint from the next connection, and closes its station's UDP port. A token that expires leaves the port open. A token the entitlement feed revokes is refused on every endpoint, and its open streams and its station's UDP port close. That revocation holds while the feed is stale and across restarts. The feed can also say that a key's token was replaced. aiscast then refuses the key's older personal tokens and closes their streams, and the station keeps its ID, its history and its UDP port. A tier earned by feeding UDP from a network ends when aiscast blocks that UDP source and its count lapses. For higher limits, [compare plans](https://openwaters.io/ais/pricing/).
