# aiscast · Open Waters AIS

The software behind [Open Waters AIS](https://openwaters.io/ais/), a live vessel network combining government feeds, partner aggregates, and volunteer receivers. aiscast deduplicates incoming reports and serves vessel positions, tracks, and live streams while preserving each report’s source.

## Use the network

- [Live vessel map](https://openwaters.io/ais/vessels) — explore vessel traffic.
- [API documentation](https://openwaters.io/api/ais/) — query vessels and tracks, stream traffic, or connect an aisstream.io-compatible client. Includes authentication, examples, and access limits.
- [AI assistants](https://openwaters.io/ais/mcp/) — connect through MCP.
- [Sources and coverage](https://openwaters.io/ais/network) — see active sources, stations, and current delays.
- [Service status](https://status.openwaters.io) — availability and uptime history.

Anonymous and Personal access are free for non-commercial use. [Get a free personal token](https://openwaters.io/ais/token/) for higher limits. Qualifying receiver contributors can use the service commercially within contributor limits at no cost. For other commercial use, [compare plans and start a trial](https://openwaters.io/ais/pricing/).

## Contribute data

Run an AIS receiver? [Connect it to Open Waters](https://openwaters.io/ais/contribute/) using AIS-catcher, Signal K, docker-shipfeeder, or another NMEA forwarder. The guide covers setup, checking reception, and contributor access. Read the [contributor agreement](docs/contributor-agreement.md) before sharing data.

## Run a node

aiscast nodes form one network. A node connects on start to each node listed in [server/peers.go](server/peers.go) and proves its node key. Once that node's operator approves the key, the two nodes exchange what their own volunteer receivers hear. Government feeds and aggregates stay out of it, and nothing is passed on to a third node. The list holds Open Waters. Your node's key is in `node.key`, and the server logs it at start as `node ed25519:...`. To ask Open Waters for approval, write to hello@openwaters.io with that key. [server/README.md](server/README.md#peer-network) covers the protocol.

## Contribute code

This repository contains the [Go server](server/), [web client](client/), and [Signal K plugin](signalk-plugin/). See [CONTRIBUTING.md](CONTRIBUTING.md) for local setup, checks, deployment, and code contributions, and [the architecture guide](docs/architecture.md) for how data flows through the system.

## Licensing and attribution

The software is [AGPL-3.0](LICENSE), except for the [Signal K plugin](signalk-plugin/), which is [MIT](signalk-plugin/LICENSE). Copyright Open Water Software, LLC and contributors. Code contributors sign the [Contributor License Agreement](CLA.md).

Data keeps its source’s terms; the software license does not cover it. See the [Open Waters AIS licensing and attribution guidance](https://openwaters.io/ais/#license) for per-source licenses and credits. Preserve the attribution supplied with the data when displaying or redistributing it. The [data policy](docs/policy.md) covers licensing, privacy, and funding in more detail.
