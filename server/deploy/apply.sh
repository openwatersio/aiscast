#!/bin/sh
# Converge this box to match rootfs/, install the bundled binary, restart once.
# Idempotent; runs as root on the box, invoked by deploy.sh.
set -eu
cd "$(dirname "$0")"

export DEBIAN_FRONTEND=noninteractive
if ! command -v curl >/dev/null; then # a minimal image may lack it, and the repositories below need it first
	apt-get update -q
	apt-get install -yq curl
fi
# Caddy's own apt repository: Ubuntu's caddy package is too old for the Caddyfile. The paths are the
# ones Caddy's install instructions use, so a box set up by hand keeps its files and apt sees one
# source with one key. Each apt-get install below takes the newest release.
if [ ! -f /usr/share/keyrings/caddy-stable-archive-keyring.gpg ]; then
	curl -fsSL https://dl.cloudsmith.io/public/caddy/stable/gpg.key | gpg --dearmor -o /usr/share/keyrings/caddy-stable-archive-keyring.gpg
fi
if [ ! -f /etc/apt/sources.list.d/caddy-stable.list ]; then
	curl -fsSL https://dl.cloudsmith.io/public/caddy/stable/debian.deb.txt -o /etc/apt/sources.list.d/caddy-stable.list
fi
# Grafana's apt repository, for Alloy. The key is fetched once; apt checks every package against it.
if [ ! -f /etc/apt/keyrings/grafana.asc ]; then
	mkdir -p /etc/apt/keyrings
	curl -fsSL https://apt.grafana.com/gpg.key -o /etc/apt/keyrings/grafana.asc
fi
echo 'deb [signed-by=/etc/apt/keyrings/grafana.asc] https://apt.grafana.com stable main' >/etc/apt/sources.list.d/grafana.list
# ClickHouse's own apt repository, on its long-term-support releases.
if [ ! -f /usr/share/keyrings/clickhouse-keyring.gpg ]; then
	curl -fsSL https://packages.clickhouse.com/rpm/lts/repodata/repomd.xml.key | gpg --dearmor -o /usr/share/keyrings/clickhouse-keyring.gpg
fi
echo "deb [signed-by=/usr/share/keyrings/clickhouse-keyring.gpg arch=$(dpkg --print-architecture)] https://packages.clickhouse.com/deb lts main" >/etc/apt/sources.list.d/clickhouse.list
# Refresh the lists and install the packages, getting past a vendor repository that refuses its index.
. ./apt-update.sh
# Caddy compresses /v1/stream, which it sends uncompressed before 2.11.6; 2.11.6 can panic proxying HTTP/2 request bodies.
# A warning, not a stop: apt-update.sh deploys without upgrading while Caddy's repository refuses its index.
caddy_version=$(dpkg-query -W -f='${Version}' caddy)
if ! dpkg --compare-versions "$caddy_version" ge 2.11.7; then
	echo "::warning title=caddy::apply.sh: caddy $caddy_version is older than 2.11.7; check the Caddy apt source in /etc/apt/sources.list.d/caddy-stable.list"
fi
# ClickHouse is installed once and upgraded by hand, so a deploy never changes the database under live data.
if ! command -v clickhouse-server >/dev/null; then
	apt-get install -yq -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold clickhouse-client clickhouse-server
fi
# Validate both narrowly scoped ops rules before either can replace its installed copy.
command -v visudo >/dev/null || apt-get install -yq sudo
visudo -cf rootfs/etc/sudoers.d/aiscast-clickhouse-read >/dev/null
visudo -cf aiscast-ops.sudoers >/dev/null

id aiscast >/dev/null 2>&1 || useradd --system --shell /usr/sbin/nologin aiscast
# ops reads the journal for investigating alerts and changes nothing; its keys are in rootfs/etc/ssh/authorized_keys.d/ops.
id ops >/dev/null 2>&1 || useradd --system --create-home --shell /bin/bash ops
usermod -aG systemd-journal ops
# caddy-log reads Caddy's access log, which has full client addresses. Replace its member list rather
# than appending, so a user removed from this policy cannot keep reading the logs after the next deploy.
getent group caddy-log >/dev/null || groupadd --system caddy-log
gpasswd -M ops caddy-log

# The sshd drop-in is the one file that can lock everyone out of the box, and a bad one
# only bites on the next reboot, so roll it back if it does not validate.
drop=/etc/ssh/sshd_config.d/10-hardening.conf
if [ -f "$drop" ]; then
	cp "$drop" "$drop.bak"
fi
cp -R rootfs/. /
chown root:root /etc/sudoers.d/aiscast-clickhouse-read /usr/local/sbin/aiscast-clickhouse-read
chmod 0440 /etc/sudoers.d/aiscast-clickhouse-read
chmod 0755 /usr/local/sbin/aiscast-clickhouse-read
if ! sshd -t; then
	if [ -f "$drop.bak" ]; then
		mv "$drop.bak" "$drop"
	else
		rm -f "$drop"
	fi
	echo 'sshd config invalid: rolled back the drop-in' >&2
	exit 1
fi
rm -f "$drop.bak"
# ops reaches only /metrics and pprof directly (ops-egress.nft). Its exact sudo rule runs one
# fixed, read-only source-overlap report as aiscast; it does not open ClickHouse to ops.
command -v nft >/dev/null || apt-get install -yq nftables
systemctl daemon-reload
systemctl enable ops-egress.service
systemctl restart ops-egress.service
systemctl reload ssh

mkdir -p /opt/aiscast /var/lib/aiscast/archive /var/lib/alloy/textfile
chown -R aiscast:aiscast /var/lib/aiscast

# The packager and the normalized stream are retired. Boxes converged before may still carry the packager's
# units, script, and staging directory, and the normalized stream's staged hours.
systemctl disable --now packager.timer packager.service 2>/dev/null || true
rm -f /etc/systemd/system/packager.timer /etc/systemd/system/packager.service /opt/aiscast/packager.py
rm -rf /var/lib/aiscast/packager /var/lib/aiscast/normalized

# Tracks read from ClickHouse. Boxes converged before that may still carry the SQLite track store.
rm -f /var/lib/aiscast/tracks.db /var/lib/aiscast/tracks.db-*

# Seed only: secrets live on the box, never in the repo.
if [ ! -f /etc/aiscast.env ]; then
	install -m 600 aiscast.env.example /etc/aiscast.env
	echo 'created /etc/aiscast.env from template: fill in secrets before the service is useful' >&2
fi
if [ ! -f /etc/clickhouse-server/r2.env ]; then
	install -m 600 clickhouse-r2.env.example /etc/clickhouse-server/r2.env
fi
# The cold volume and backups need the R2 keys: without them the disk would stop ClickHouse starting. Once
# installed the file stays, since parts on R2 need it to be read.
if [ "$(grep -cE '^CLICKHOUSE_R2_(COLD_URL|BACKUP_URL|ACCESS_KEY_ID|SECRET_ACCESS_KEY)=[^<]+$' /etc/clickhouse-server/r2.env)" = 4 ]; then
	install -m 644 clickhouse-r2.xml /etc/clickhouse-server/config.d/r2.xml
	# Start the backup's clock when backups are first on, so ClickHouseBackupStale fires if none ever succeeds.
	if [ ! -f /var/lib/alloy/textfile/clickhouse-backup.prom ]; then
		mkdir -p /var/lib/alloy/textfile
		printf '# TYPE aiscast_clickhouse_backup_last_success_timestamp_seconds gauge\naiscast_clickhouse_backup_last_success_timestamp_seconds %s\n' "$(date +%s)" >/var/lib/alloy/textfile/clickhouse-backup.prom
	fi
	install -d -o clickhouse -g clickhouse /var/lib/clickhouse/disks # the server creates its disks' directories here as clickhouse
	systemctl enable clickhouse-backup.timer
elif [ -f /etc/clickhouse-server/config.d/r2.xml ]; then
	echo '/etc/clickhouse-server/r2.env lacks an R2 URL or key, but r2.xml needs all four: ClickHouse will not start' >&2
fi
# Before the restart below, so a binary whose defaults this box does not want never starts without them.
sh ./env-defaults.sh /etc/aiscast.env
if [ ! -f /etc/alloy.env ]; then
	install -m 600 alloy.env.example /etc/alloy.env
	echo 'created /etc/alloy.env from template: fill in the Grafana Cloud credentials to ship metrics' >&2
fi

systemctl daemon-reload
systemctl restart systemd-journald
systemctl enable aiscast caddy clickhouse-server fail2ban
# ClickHouse restarts only when its own files differ from the ones it last restarted with, recorded in a
# stamp, so a deploy does not interrupt it for nothing and one that stopped partway is caught up by the next.
# aiscast runs without ClickHouse, answering tracks with 503, so a ClickHouse that will not start warns and
# never fails the deploy. A changed config uses a synchronous restart: write the stamp only after systemd has
# confirmed that ClickHouse started, so a rejected config is retried by the next deploy.
ch_sum=$(cat /etc/clickhouse-server/config.d/aiscast.xml /etc/systemd/system/clickhouse-server.service.d/10-aiscast.conf \
	/etc/clickhouse-server/users.d/s3.xml /etc/clickhouse-server/users.d/loader.xml \
	/etc/clickhouse-server/users.d/ops-readonly.xml /etc/clickhouse-server/config.d/r2.xml \
	/etc/clickhouse-server/r2.env 2>/dev/null | md5sum)
ch_stamp=/var/lib/aiscast/clickhouse-config.md5
if [ "$ch_sum" != "$(cat "$ch_stamp" 2>/dev/null)" ]; then
	if systemctl restart clickhouse-server && systemctl is-active --quiet clickhouse-server; then
		echo "$ch_sum" >"$ch_stamp"
	else
		echo 'clickhouse-server did not restart; config will be retried on the next deploy' >&2
	fi
else
	systemctl --no-block start clickhouse-server || echo 'clickhouse-server did not start' >&2
fi
# A log the config stops keeping stays on disk with what it held, and one whose TTL the config changes is
# renamed with a number and replaced. Nothing reads either. ClickHouse renames a log at its first flush, not at
# start, so the flush comes first. A ClickHouse that is not up answers nothing, and the next deploy drops them.
# No size limit on the drop: a log that grew past ClickHouse's 50 GB limit is the one that most needs to go.
clickhouse-client -q "SYSTEM FLUSH LOGS" 2>/dev/null || true
clickhouse-client -q "SELECT name FROM system.tables WHERE database = 'system' AND (name IN ('processors_profile_log', 'query_views_log') OR match(name, '^part_log_[0-9]+\$'))" 2>/dev/null |
	while read -r log; do
		clickhouse-client -q "DROP TABLE IF EXISTS system.$log SETTINGS max_table_size_to_drop = 0" ||
			echo "::warning title=clickhouse::apply.sh: system.$log was not dropped and still holds disk"
	done
if [ -f /etc/clickhouse-server/config.d/r2.xml ]; then
	systemctl start clickhouse-backup.timer
fi
systemctl reload-or-restart fail2ban
# setgid, so a log Caddy creates belongs to caddy-log; Caddy's mode 0640 and its rolling keep the group
install -d -o caddy -g caddy-log -m 2750 /var/log/caddy
# the logs written before caddy-log; -type f never follows a link the caddy user planted
find /var/log/caddy -maxdepth 1 -type f -name 'access*' -exec chown caddy:caddy-log {} + -exec chmod 0640 {} +
# as root, validate would create the access log root-owned, which Caddy then cannot open
runuser -u caddy -- env HOME=/var/lib/caddy caddy validate --config /etc/caddy/Caddyfile
# The Caddyfile's stream_close_delay keeps the reload from blocking on open WebSockets; the
# restart is the bounded fallback if it hangs anyway.
systemctl reload-or-restart caddy || systemctl restart caddy

# Alloy runs only once /etc/alloy.env names the Grafana Cloud endpoint; without one it would crash-loop.
alloy=
if grep -q '^GRAFANA_CLOUD_PROM_URL=.' /etc/alloy.env; then
	alloy=1
	# With the unit's environment, so the config is checked as Alloy will run it.
	# shellcheck source=/dev/null
	(set -a && . /etc/alloy.env && alloy validate /etc/alloy/config.alloy)
	systemctl enable alloy
	systemctl restart alloy
else
	systemctl disable --now alloy
	echo 'alloy off: fill in /etc/alloy.env to ship metrics' >&2
fi

if [ -f aiscast-linux ]; then
	install -m 755 aiscast-linux /opt/aiscast/aiscast.new
	mv /opt/aiscast/aiscast.new /opt/aiscast/aiscast
	# Install the privilege only after the binary that implements it is in place. A dot in the temporary
	# name keeps sudo from reading it before validation and the final rename is atomic.
	install -m 440 aiscast-ops.sudoers /etc/sudoers.d/aiscast-ops.new
	visudo -cf /etc/sudoers.d/aiscast-ops.new >/dev/null
	mv /etc/sudoers.d/aiscast-ops.new /etc/sudoers.d/aiscast-ops
fi
systemctl restart aiscast
# Station vessel counts read from ClickHouse. A server from before that wrote the file that kept them as it stopped,
# so it goes once the new one runs.
rm -f /var/lib/aiscast/station-vessels.json /var/lib/aiscast/station-vessels.json.tmp
sleep 3
systemctl is-active aiscast
systemctl is-active caddy
# A boot that loads a large vessel record can take longer than the sleep before it listens.
curl -fsS --retry 20 --retry-connrefused --retry-delay 1 localhost:8080/health
if [ -n "$alloy" ]; then
	systemctl is-active alloy
fi
