#!/bin/sh
# Apply the alert rules, their email contact point, and the capacity dashboard to Grafana Cloud. Rerun after
# any change in this directory; each step converges, and rules removed from rules.yaml are deleted. The sync is
# scoped to the aiscast namespace so it leaves rules Grafana Cloud's own apps provision (knowledge-graph) alone.
# Usage: GRAFANA_URL=https://<stack>.grafana.net GRAFANA_TOKEN=<service account token> ALERT_EMAIL=<address> server/deploy/grafana/push.sh
# Needs curl, jq, and mimirtool. GRAFANA_PROM_UID overrides the Prometheus data source the rules query.
set -eu
cd "$(dirname "$0")"
: "${GRAFANA_URL:?}" "${GRAFANA_TOKEN:?}" "${ALERT_EMAIL:?}"
url=${GRAFANA_URL%/}
prom=${GRAFANA_PROM_UID:-grafanacloud-prom}
# Grafana explains a rejected request in the response body, so a failure prints it.
api() {
	out=$(curl -sS --fail-with-body -H "Authorization: Bearer $GRAFANA_TOKEN" -H 'Content-Type: application/json' "$@") ||
		{ printf '%s\n' "$out" >&2; return 1; }
	printf '%s\n' "$out"
}

contact=$(jq -n --arg to "$ALERT_EMAIL" '{uid: "aiscast-email", name: "aiscast email", type: "email", settings: {addresses: $to}}')
contacts=$(api "$url/api/v1/provisioning/contact-points?name=aiscast%20email")
contact_state=$(printf '%s\n' "$contacts" | jq -ser '
	if length != 1 or (.[0] | type) != "array" then error("unexpected contact-point response")
	else .[0] as $integrations
	| ([ $integrations[] | select(.uid == "aiscast-email") ] | length) as $managed
	| if $managed > 1 then error("duplicate managed contact point")
	  elif $managed == 1 then
	    if any($integrations[]; .uid == "aiscast-email" and .name == "aiscast email") then "present"
	    else error("managed contact point has an unexpected name") end
	  else "missing" end
	end')
case "$contact_state" in
present) api -X PUT "$url/api/v1/provisioning/contact-points/aiscast-email" -d "$contact" >/dev/null ;;
missing) api -X POST "$url/api/v1/provisioning/contact-points" -d "$contact" >/dev/null ;;
esac

MIMIR_ADDRESS=$url/api/convert/ MIMIR_AUTH_TOKEN=$GRAFANA_TOKEN MIMIR_TENANT_ID=1 \
	mimirtool rules sync rules.yaml --namespaces aiscast --concurrency 1 \
	--extra-headers "X-Grafana-Alerting-Datasource-UID=$prom" \
	--extra-headers 'X-Grafana-Alerting-Notification-Settings={"receiver":"aiscast email"}'

dashboard=$(jq '{dashboard: ., overwrite: true, message: "server/deploy/grafana/push.sh"}' capacity.json)
result=$(printf '%s\n' "$dashboard" | api -X POST "$url/api/dashboards/db" -d @-)
printf '%s\n' "$result" | jq -ser '
	if length == 1 and .[0].status == "success" and (.[0].url | type == "string" and length > 0)
	then "dashboard: " + .[0].url
	else error("unexpected dashboard response") end'
