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
# Snapshot both the full applied configuration and the restart-required subset before replacement. If only the
# live-reloaded ops user file changes, migrate the existing stamp after confirming the effective grants instead
# of interrupting ClickHouse.
clickhouse_config_sum() {
	cat /etc/clickhouse-server/config.d/aiscast.xml /etc/systemd/system/clickhouse-server.service.d/10-aiscast.conf \
		/etc/clickhouse-server/users.d/s3.xml /etc/clickhouse-server/users.d/loader.xml \
		/etc/clickhouse-server/users.d/ops-readonly.xml /etc/clickhouse-server/config.d/r2.xml \
		/etc/clickhouse-server/r2.env 2>/dev/null | md5sum
}
clickhouse_restart_sum() {
	cat /etc/clickhouse-server/config.d/aiscast.xml /etc/systemd/system/clickhouse-server.service.d/10-aiscast.conf \
		/etc/clickhouse-server/users.d/s3.xml /etc/clickhouse-server/users.d/loader.xml \
		/etc/clickhouse-server/config.d/r2.xml /etc/clickhouse-server/r2.env 2>/dev/null | md5sum
}
ch_stamp=/var/lib/aiscast/clickhouse-config.md5
ch_sum_before=$(clickhouse_config_sum)
ch_restart_sum_before=$(clickhouse_restart_sum)
ch_stamp_before=$(cat "$ch_stamp" 2>/dev/null || true)
# Validate the narrowly scoped ops rules and persistent legacy denial before any can replace installed policy.
command -v visudo >/dev/null || apt-get install -yq sudo
visudo -cf rootfs/etc/sudoers.d/aiscast-clickhouse-read >/dev/null
visudo -cf rootfs/etc/sudoers.d/zz-aiscast-clickhouse-read-legacy-deny >/dev/null
visudo -cf aiscast-ops.sudoers >/dev/null
# Only the first upgrade from the legacy clickhouse-run wrapper needs to drain pre-lock client processes.
legacy_ops_client=false
legacy_sudoers=/etc/sudoers.d/aiscast-clickhouse-read
legacy_state=$(sh rootfs/usr/local/sbin/aiscast-clickhouse-read-legacy-detect "$legacy_sudoers")
if [ "$legacy_state" = legacy ]; then
	legacy_ops_client=true
fi

id aiscast >/dev/null 2>&1 || useradd --system --shell /usr/sbin/nologin aiscast
# This identity can connect only through the fixed local client command and owns only its serialization lock.
id aiscast-ch-read >/dev/null 2>&1 || useradd --system --home-dir /nonexistent --shell /usr/sbin/nologin aiscast-ch-read
# ops reads the journal for investigating alerts and changes nothing; its keys are in rootfs/etc/ssh/authorized_keys.d/ops.
id ops >/dev/null 2>&1 || useradd --system --create-home --shell /bin/bash ops
usermod -aG systemd-journal ops
# caddy-log reads Caddy's access log, which has full client addresses. Replace its member list rather
# than appending, so a user removed from this policy cannot keep reading the logs after the next deploy.
getent group caddy-log >/dev/null || groupadd --system caddy-log
gpasswd -M ops caddy-log
command -v nft >/dev/null || apt-get install -yq nftables
# Check the complete transaction before it can replace the installed boot-time ruleset.
nft -c -f rootfs/etc/aiscast/ops-egress.nft

# Stage the new wrapper's prerequisites before replacing its executable or sudo rule. A failed setup leaves
# the currently installed diagnostic intact, and a deploy interrupted during the later copy fails closed.
install -d -o root -g root -m 0755 /etc/clickhouse-client
sh rootfs/usr/local/sbin/aiscast-clickhouse-read-lock-setup
legacy_drain_marker=/var/lib/aiscast-locks/legacy-client-drain
if [ "$legacy_ops_client" = true ]; then
	install -o root -g root -m 0600 /dev/null "$legacy_drain_marker"
fi

# Exclude security-sensitive activation files from the unordered rootfs copy. The fixed wrapper is installed
# atomically before its sudo rule; sshd sees the ops key only through the runtime copy published by the firewall.
wrapper_stage=rootfs/usr/local/sbin/aiscast-clickhouse-read
sudoers_stage=rootfs/etc/sudoers.d/aiscast-clickhouse-read
ops_keys_stage=rootfs/etc/ssh/authorized_keys.d/ops
ops_grants_stage=rootfs/etc/clickhouse-server/users.d/ops-readonly.xml
client_config_stage=rootfs/etc/clickhouse-client/ops-readonly.xml
sshd_stage=rootfs/etc/ssh/sshd_config.d/10-hardening.conf

# Validate the candidate independently before it can enter sshd's active include directory. The later rename is
# atomic, so interruption leaves either the previous validated drop-in or this validated replacement.
sshd -t -f "$sshd_stage"
# Copy the ordinary rootfs with the previous cp semantics while leaving security-sensitive files for the
# ordered atomic activations below. A disposable filtered tree keeps the extracted deployment re-runnable.
rootfs_copy=$(mktemp -d /tmp/aiscast-rootfs.XXXXXX)
cleanup_rootfs_copy() {
	if [ -n "${rootfs_copy:-}" ]; then
		rm -rf -- "$rootfs_copy"
	fi
}
trap cleanup_rootfs_copy EXIT HUP INT TERM
cp -R rootfs/. "$rootfs_copy"/
rm -f "$rootfs_copy/usr/local/sbin/aiscast-clickhouse-read" \
	"$rootfs_copy/etc/sudoers.d/aiscast-clickhouse-read" \
	"$rootfs_copy/etc/ssh/authorized_keys.d/ops" \
	"$rootfs_copy/etc/clickhouse-server/users.d/ops-readonly.xml" \
	"$rootfs_copy/etc/clickhouse-client/ops-readonly.xml" \
	"$rootfs_copy/etc/ssh/sshd_config.d/10-hardening.conf"
cp -R "$rootfs_copy"/. /
cleanup_rootfs_copy
rootfs_copy=
trap - EXIT HUP INT TERM
chown root:root /usr/local/sbin/aiscast-clickhouse-read-lock-setup \
	/usr/local/sbin/aiscast-clickhouse-read-legacy-detect /usr/local/sbin/aiscast-clickhouse-read-legacy-drain
chown root:root /etc/sudoers.d/zz-aiscast-clickhouse-read-legacy-deny
chmod 0440 /etc/sudoers.d/zz-aiscast-clickhouse-read-legacy-deny
chmod 0755 /usr/local/sbin/aiscast-clickhouse-read-lock-setup /usr/local/sbin/aiscast-clickhouse-read-legacy-detect \
	/usr/local/sbin/aiscast-clickhouse-read-legacy-drain
# The wrapper always sees either the previous complete client config or this complete replacement.
install -o root -g root -m 0644 "$client_config_stage" /etc/clickhouse-client/ops-readonly.xml.new
mv /etc/clickhouse-client/ops-readonly.xml.new /etc/clickhouse-client/ops-readonly.xml
# Renames on the destination filesystem make each activation atomic. Wrapper-first fails closed under the old
# clickhouse sudo identity because only aiscast-ch-read can open the staged lock.
install -o root -g root -m 0755 "$wrapper_stage" /usr/local/sbin/aiscast-clickhouse-read.new
mv /usr/local/sbin/aiscast-clickhouse-read.new /usr/local/sbin/aiscast-clickhouse-read
install -o root -g root -m 0440 "$sudoers_stage" /etc/sudoers.d/aiscast-clickhouse-read.new
mv /etc/sudoers.d/aiscast-clickhouse-read.new /etc/sudoers.d/aiscast-clickhouse-read
# Once no new legacy wrapper can start, converge any durable first-upgrade drain left by this or an interrupted
# attempt. It drains both an old shell that already opened the wrapper and an established client. Only procps
# status 1 means no match; inspection or signalling errors leave the marker and grants intact.
ops_grants_ready=true
if [ -e "$legacy_drain_marker" ]; then
	command -v pgrep >/dev/null || apt-get install -yq procps
	if ! /usr/local/sbin/aiscast-clickhouse-read-legacy-drain; then
		echo 'legacy ops diagnostic did not drain; continuing the application deploy without expanded grants' >&2
		ops_grants_ready=false
	fi
fi
# ClickHouse live-reloads user grants, so expose them only after the hardened wrapper, sudo identity, and drain.
if [ "$ops_grants_ready" = true ]; then
	install -o root -g root -m 0644 "$ops_grants_stage" /etc/clickhouse-server/users.d/ops-readonly.xml.new
	mv /etc/clickhouse-server/users.d/ops-readonly.xml.new /etc/clickhouse-server/users.d/ops-readonly.xml
fi
install -o root -g root -m 0644 "$sshd_stage" /etc/ssh/sshd_config.d/10-hardening.conf.new
mv /etc/ssh/sshd_config.d/10-hardening.conf.new /etc/ssh/sshd_config.d/10-hardening.conf
# Switch the running daemon to runtime-only ops authentication while that key is absent. Root and CI keys keep
# their global paths, so a later firewall failure leaves ops denied without blocking recovery access.
rm -f /run/aiscast-ops/authorized_keys
systemctl reload ssh
# ops reaches only /metrics and pprof directly (ops-egress.nft). Its exact sudo rule runs one
# fixed, read-only source-overlap report as aiscast; it does not open ClickHouse to ops.
# The running daemon already reads the absent runtime path. Replace the persistent source; only a successful
# firewall start/reload below can publish it for new ops authentication.
install -o root -g root -m 0644 "$ops_keys_stage" /etc/ssh/authorized_keys.d/ops.new
mv /etc/ssh/authorized_keys.d/ops.new /etc/ssh/authorized_keys.d/ops
systemctl daemon-reload
# reenable removes obsolete dependency symlinks before recreating only this unit's current install links.
systemctl reenable ops-egress.service
if systemctl is-active --quiet ops-egress.service; then
	# ExecReload applies one nft transaction; a parse/apply failure leaves the previous table installed.
	systemctl reload ops-egress.service
else
	systemctl start ops-egress.service
fi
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
# ClickHouse restarts only when restart-required files differ from the applied state. Its ops user file reloads
# live; after its grants are confirmed, the full stamp advances without interrupting the server.
# aiscast runs without ClickHouse, answering tracks with 503, so a ClickHouse that will not start warns and
# never fails the deploy. Other changed config uses a synchronous restart: write the stamp only after systemd
# has confirmed that ClickHouse started, so a rejected config is retried by the next deploy.
ch_sum=$(clickhouse_config_sum)
ch_restart_sum=$(clickhouse_restart_sum)
if [ "$ch_sum" != "$ch_stamp_before" ]; then
	if [ "$ch_stamp_before" = "$ch_sum_before" ] && [ "$ch_restart_sum" = "$ch_restart_sum_before" ] && \
		systemctl is-active --quiet clickhouse-server; then
		# The only changed ClickHouse input is the automatically reloaded ops user file. Confirm all five grants
		# are effective before advancing the stamp; failure leaves the old stamp so the next deploy retries.
		i=0
		while [ "$i" -lt 100 ]; do
			if grants=$(/usr/bin/clickhouse-client --host 127.0.0.1 --port 9000 --query 'SHOW GRANTS FOR ops_readonly' 2>/dev/null) &&
				printf '%s\n' "$grants" | grep -q 'system.query_log' &&
				printf '%s\n' "$grants" | grep -q 'system.processes' &&
				printf '%s\n' "$grants" | grep -q 'system.merges' &&
				printf '%s\n' "$grants" | grep -q 'system.parts' &&
				printf '%s\n' "$grants" | grep -q 'system.disks'; then
				echo "$ch_sum" >"$ch_stamp"
				break
			fi
			i=$((i + 1))
			sleep 0.1
		done
		if [ "$i" -eq 100 ]; then
			echo 'ClickHouse did not live-reload the expanded ops grants; config will be retried on the next deploy' >&2
			exit 1
		fi
	elif systemctl restart clickhouse-server && systemctl is-active --quiet clickhouse-server; then
		echo "$ch_sum" >"$ch_stamp"
	else
		echo 'clickhouse-server did not restart; config will be retried on the next deploy' >&2
	fi
else
	systemctl --no-block start clickhouse-server || echo 'clickhouse-server did not start' >&2
fi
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
