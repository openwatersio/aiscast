# AIScast content

Edit [fleets](fleets/README.md) or add an incident under `incidents/`. Keep data-only PRs under `content/` so they can publish without restarting ingest or deploying the web Worker.

## Incident files

One JSON file per replay. Name it `YYYY-MM-DD-vessel-name.json` using the event date and lowercase name with spaces replaced by hyphens. Keep the slug stable for shared links. See [Woods Hole](incidents/2026-11-23-woods-hole.json) for a sourced landmark and [Madison III](incidents/2026-12-14-madison-iii.json) for a marker at an observed report.

Each position contains the UTC report time, speed in knots, longitude and latitude. Use full dates on reports across midnight. Keep reports ordered. Set `marker.report` to one exact time in the list. Explain what the marker represents and any uncertainty in its label and note. Include a location override only with a source for its coordinates. Never infer contact from a gap. Set exactly one verified source flag (`barentsWatch`, `volunteer` or `aishubAndAisstream`) to true. Extend the renderer and publisher before adding a different provider combination. Preserve source credits and use `breakBefore` to show an additional discontinuity.

## Publication

Run `npm test -w client` from the repository root. The tests compare the publisher's output with the files the app validates. On main the Pages workflow runs these checks before publishing both collections in [one snapshot](https://openwatersio.github.io/aiscast/content-v1.json). Rolling the Worker back to a pre-snapshot build restores its bundled records until the runtime reader returns. Retry a failed publication with a fresh Pages workflow dispatch on main. Older run attempts cannot publish. Revert a data commit to republish the previous records. Keep the v1 format compatible with deployed Workers.

The published Pages edition is authoritative on openwaters.io, even while a newer checkout awaits publication. Preview hosts use their branch checkout. The production Worker revalidates via ETag at most once per minute per isolate. Pages and existing page, image and sitemap caches can delay visibility. On fetch or validation failure it retains its last good edition, initially the build checkout. Local development and browser tests use the checkout. Check the live snapshot and affected pages after publication.
