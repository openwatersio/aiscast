# Contributing

Every change follows the org-wide [rigor rules](https://github.com/openwatersio/.github/blob/main/docs/agents/rigor.md). The first of them: when something fails or looks wrong, find the cause and fix it there instead of working around it.

## Layout

- [server/](server/): the server, one Go binary: ingest → reassemble → dedupe → decode → bbox fan-out, hourly raw archive to R2. [server/README.md](server/README.md) documents endpoints, environment, access tokens, and sources; [server/deploy/](server/deploy/) the production box.
- [client/](client/): the web client for `openwaters.io/ais/`, React Router on a Cloudflare Worker (TypeScript, vitest). [client/README.md](client/README.md) has the routes, the dev loop, and the deploy.
- [content/](content/): incident and fleet files published as `content-v1.json` on GitHub Pages.
- [pages/](pages/): what GitHub Pages serves at `openwatersio.github.io/aiscast`, where the first viewer lived: pages that redirect its old links to `openwaters.io/ais/`.
- [signalk-plugin/](signalk-plugin/): `signalk-aiscast`, the Signal K plugin (TypeScript, vitest). `npm install && npm test` runs it against a fake aiscast; `npm run build` emits `dist/`. Published to npm by `release.yml` on a `signalk-plugin-v*` tag.
- [docs/](docs/): [architecture.md](docs/architecture.md) is how data flows and why; read it before proposing a change to that. [policy.md](docs/policy.md) covers per-source licensing, privacy, and funding; [limits.md](docs/limits.md) the access tiers.

## Running locally

```sh
cd server
INSECURE_NO_AUTH=1 KYSTVERKET=1 DIGITRAFFIC=1 go run .   # Kystverket + Digitraffic in, WebSocket on 127.0.0.1:8080, UDP NMEA on 127.0.0.1:10110
```

`INSECURE_NO_AUTH=1` turns authentication off, so a caller with no valid token is an admin; never set it on a public host. The upstreams are off unless set. Kystverket allows one TCP connection per source IP, so if another server is already running on your network leave `KYSTVERKET` out. Then put `AIS_API=http://localhost:8080` in `client/.dev.vars`, run `npm run dev -w client`, and open http://localhost:5173/ais/vessels, or point any aisstream.io client at `ws://localhost:8080/v0/stream` with any non-empty `APIKey`.

Go 1.27 and Node 24 (`mise.toml` supplies Node to local development and CI; `server/go.mod` is the authoritative Go version). `go test ./...` runs unit tests, the aisstream golden envelope, and the GPSD/libais public fixtures in `server/testdata/`. `go run ./cmd/loadtest -clients 1000 -duration 30s` against a server started with `WS_CONNECTS_PER_MIN=100000` and an upstream such as `DIGITRAFFIC=1` measures fan-out. `go run ./cmd/aiscast-key` mints and inspects access tokens. `server/deploy/deploy.sh` builds the Linux binary in the Go container when run from macOS.

## Changes

- Run `gh actions-lock` after adding a workflow or changing an action reference and commit the generated lockfile with the workflow changes. Install it with `gh extension install github/gh-actions-lock`; Dependabot updates the lockfile for action version bumps in onboarded workflows.
- Actions lockfiles do not cover reusable workflow calls or the dependencies inside them. Check `SignalK/signalk-server`'s `master` commit monthly and review upstream changes before updating the SHA in `.github/workflows/plugin-ci.yml`, including when Dependabot proposes an update. Confirm the plugin CI run passes before merging.
- Open a pull request against `main`. CI runs gofmt, vet, tests, a linux build, and the web client's browser tests on every push and PR; changes under `server/` deploy aiscast to `ais-server-1`, and Cloudflare Workers Builds watches `client/`. [Fleet and incident edits](content/README.md) publish through Pages.
- `plugin-ci.yml` runs Signal K's shared plugin CI on `signalk-plugin/` on Linux x64 and arm64, for changes to the plugin, the root manifest or lockfile, and every `signalk-plugin-v*` tag. The [Signal K plugin registry](https://signalk.org/signalk-plugin-registry/) scores the plugin partly by this run on the commit a release was published from.
- A plan that takes more than one PR starts as an issue with one checkbox per expected PR. Each PR says `Part of #N`, and only the last PR to merge says `Closes #N`, so GitHub doesn't close the issue early.
- Keep the issue's checkboxes current. When a PR opens, link it from its checkbox. When it merges, check the box. The last PR's merge closes the issue, so check its box at the same time.
- `/v0/stream` is frozen to aisstream.io's wire format; anything new goes under `/v1`. Additive changes to `/v1` are fine; breaking ones need a note in [docs/architecture.md](docs/architecture.md#the-v0-compatibility-contract). `/mcp` is the one exception, because MCP versions itself and clients expect that path; a change to a tool or its schema bumps `mcpVersion` and `server.json` together.
- Every source gets its own `source` value, license tag in the archive path, and env flag, and stays out of the health gate unless it is an open-licensed feed we commit to.
- Comments explain why, not what; durable docs describe the current state, not history.

## License and CLA

The server, the web client and the rest of the repo are [AGPL-3.0](LICENSE). The Signal K plugin (`signalk-plugin/`) is MIT, so receiver software and other projects can build on it. Every contributor signs the [Contributor License Agreement](CLA.md) before a pull request can merge; the CLA workflow asks on your first one. The CLA lets Open Water Software, LLC move code into the Signal K plugin or other MIT packages, and offer other licenses, while an OSI-approved license stays public. Code another project needs to import belongs in an MIT package, not in the AGPL server, or that project becomes AGPL.

## Production

`server/deploy/README.md` has the box, firewall, the managed files under `rootfs/`, the one-step deploy, and the secrets layout. Secrets live in the untracked `.env` at the repo root (issuer seed for tokens, Hetzner/R2/AISHub credentials) and in `/etc/aiscast.env` on the box.

## Releases

Server changes deploy from main after CI compares the server tree with production. The Worker builds on client changes.

The MCP server's registry listing is `server.json`. After each deploy from `main` succeeds, `ci.yml` calls `mcp-registry.yml`, which looks the version up in registry.modelcontextprotocol.io and, if the registry does not have it yet, checks that the live server reports that version and publishes it, signing in with the `MCP_REGISTRY_KEY` secret; the matching public key is served by the openwaters.io repo at `/.well-known/mcp-registry-auth`. A change to `server.json` reaches the registry only with a new `version`, and `mcpVersion` in `server/mcp.go` moves with it (a test checks the two match). Server deploys need no publish: clients read the tool list live.

The Signal K plugin publishes to npm from `release.yml` when a `signalk-plugin-v*` tag is pushed. It uses trusted publishing over OIDC with provenance, so there is no npm token and the workflow needs `id-token: write`. Node 24 in that workflow is deliberate, because trusted publishing needs npm >= 11.5.1. Tags for other release tracks do not match the prefix and are ignored.

Before cutting a release, work the [Open Waters release preparation checklist](https://github.com/openwatersio/.github/blob/main/docs/agents/releases.md#release-preparation-checklist): review specs and plans from this cycle, move lasting guidance into the docs above and user-facing changes into the release notes, delete completed ones, and have a human review those deletions in the release PR.

To release the plugin:

1. Open a pull request that sets the new version in `signalk-plugin/package.json` and in the `signalk-plugin` entry near the end of the root `package-lock.json`, and renames the `## Unreleased` heading in `signalk-plugin/CHANGELOG.md` to that version. Merge it once CI passes.
2. Tag that merge commit and push only the tag:

   ```sh
   git fetch origin && git tag signalk-plugin-v<version> origin/main && git push origin signalk-plugin-v<version>
   ```

3. Watch the run. Before publishing it checks the tag against `package.json` and that the changelog has an entry under that version, so a tag pushed too early fails with nothing shipped. It then tests, publishes, and creates the GitHub release with that changelog entry as the notes.

Title and notes follow the [Open Waters release notes guidance](https://github.com/openwatersio/.github/blob/main/docs/agents/releases.md#release-notes). The changelog entry is the release notes, so open it with a sentence or two on what changed and for whom, put breaking changes and upgrade steps first, and write each bullet for people installing the plugin, linking its pull request. The workflow titles the release `signalk-aiscast <version>`, which the updates page shows as a bare package and version. Once the run is green, give it a headline with the version left out, in sentence case with no period, and name any new requirement in it:

```sh
gh release edit signalk-plugin-v<version> --repo openwatersio/aiscast --title "<headline>"
```

The version lands before the tag, so a release tag always describes the tree it points at and the workflow never writes to `main`. Push the tag from a terminal rather than creating the release in the web UI, because the workflow triggers on the tag and makes the release itself.

npm accepts a publish and then takes a few minutes to serve it, so `npm view signalk-aiscast version` can still answer with the previous version after a green run. The run is the signal; the registry catches up.
