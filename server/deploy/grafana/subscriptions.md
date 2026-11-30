# AISCast subscription demand

The [Grafana dashboard](subscriptions.json) reports accepted AISCast vessel REST requests, SSE subscriptions, and JSON WebSocket subscriptions. AISCast sends batches directly to a dedicated, loopback-only Loki instance that retains subscription telemetry for 30 days. Collection is opt-in at deployment.

## Enable collection

1. Install Loki 3.x at `/usr/local/bin/loki` and deploy AISCast to install [the Loki config](../rootfs/etc/aiscast/subscriptions-loki.yaml) and [the systemd service](../rootfs/etc/systemd/system/aiscast-subscriptions-loki.service). Mount a size-limited filesystem at `/var/lib/private/aiscast-subscriptions-loki`. The service requires this mount so telemetry cannot exhaust the filesystem used by AIS ingest. Start it with `systemctl enable --now aiscast-subscriptions-loki` and check `curl --fail http://127.0.0.1:3100/ready`. Keep port 3100 out of Caddy and the public firewall.
2. Export the subject mapping from the private customer or billing registry. Install it at `/etc/aiscast/subscription-customers.json`, owned by `root:aiscast` with mode `0640`. Use stable customer IDs and put every subject belonging to the same customer in one entry. Map service tokens used to render public vessel pages to `internal`. The file contains subjects and commercial metadata only.
3. Add `SUBSCRIPTION_CUSTOMERS_FILE=/etc/aiscast/subscription-customers.json` to `/etc/aiscast.env` and restart AISCast. Check that `aiscast_subscription_enabled` is 1 and verify the collection heartbeat in Grafana. A missing or invalid mapping leaves collection disabled.
4. In a private Grafana instance that can reach Loki over a private connection, add a Loki data source with UID `aiscast-subscriptions`. For Grafana on the AISCast host, use URL `http://127.0.0.1:3100`. Import `subscriptions.json` into a restricted folder. Grant data-source query access only to the intended team. For Grafana without data-source permissions, use a private instance or organization whose members are all authorized. Keep anonymous access and public dashboard sharing disabled.

## Customer mapping

```json
[
  {
    "customer": "example",
    "customer_name": "Example Customer",
    "segment": "paid",
    "plan": "fleet",
    "subjects": ["partner:example", "partner:example:backup"]
  }
]
```

Use segment `paid`, `trial`, `free`, `contributor`, or `internal`. Paid plans are `fleet`, `region`, `world`, and `negotiated`. Use plan `none` for every other segment. `internal` includes peer and other non-customer subjects. Unmapped partner and feeder tokens appear as `unclassified`. A token from the personal issuer appears as free, or as a contributor when it has earned feeder access. Peer and admin roles default to internal. Only the private mapping can classify a subject as paid or trial. Update the file and restart AISCast after a plan change. Events retain the name, segment, and plan recorded when they occurred. A window that spans a change can show the same customer in more than one segment or plan. Use the same customer ID across changes.

## Read the report

Use the **Lookback** selector for 1, 7, or 30 days. Filter by customer ID, token subject, segment, plan, and protocol. A stream is counted when it first has an accepted authenticated subscription. In-band registration starts the clock for any active anonymous subscription once it becomes authenticated. Duration runs until disconnect or planned server shutdown, including time spent unsubscribed, and appears in the window containing that end. The protocol table counts accepted subscription changes and REST requests separately from stream starts. REST coverage includes vessel lists, vessel search, vessel details, vessel tracks, and vessel tiles. It captures parsed vessel and area filters plus exact vessel IDs from search and path lookups.

The tables show up to 100 entries. Filter by customer or subject for detailed review. Exact duplicate boxes are grouped after rounding to 0.1°. Geographic clusters group boxes by the 5° cell containing their center, with broad requests grouped separately. Counts are requests for each target. One request can count toward several targets. Vessel IDs come from vessel filters, numeric searches and vessel paths. REST request counts include map tile requests that reach the origin.

For the top exact vessels and boxes for one subject in the last 30 days, run this instant query against the private Loki data source and replace `partner:example` as needed.

```logql
topk(100, sum by (kind, target) (
  count_over_time({job="aiscast-subscriptions", kind=~"bbox|mmsi|imo"}
    | json sub, target | __error__="" | sub="partner:example" [30d])
))
```

For unusually busy subjects, select one `kind` and add a target filter after the JSON parser to narrow the query. Loki limits the lookback and query runtime. AISCast writes through a bounded queue. The `aiscast_subscription_dropped_total` counter covers queue drops and events Loki could not fully accept. The collection coverage panel shows whether Loki stored a heartbeat for each minute of the lookback, including gaps before enablement or during an outage. Check the drop counter for missing activity even at full heartbeat coverage. If the telemetry filesystem fills, Loki can refuse writes until space is available. A planned restart prioritizes disconnect records within the shutdown drain budget. Check the shutdown log for delivery failures or a drain timeout, which can leave gaps between metric scrapes.

## Disable collection

Remove `SUBSCRIPTION_CUSTOMERS_FILE` from `/etc/aiscast.env` and restart AISCast. Keep Loki running until its compactor has expired the last retained data, or decommission the dedicated state volume under the data-retention policy. Restart `aiscast-subscriptions-loki` after changing its config.

[Grafana Loki retention settings](https://grafana.com/docs/loki/latest/operations/storage/retention/)
