#!/bin/sh
# Nightly backup of the aiscast database to the backups disk on R2. The first backup of a month is full;
# every other night is incremental against that month's full backup, so a restore needs two backups at most.
# The bucket deletes incr- backups after 14 days and everything after 40: the full one must outlive its month.
set -eu
month=$(date -u +%Y-%m)
day=$(date -u +%Y-%m-%dT%H%M)
# A backup answers only when it is done, which for a full one is well past the client's default 300 s wait.
q() { clickhouse-client --receive_timeout 86400 --query "$1"; }
# An incremental backup needs the month's full one, which lives in the bucket rather than in this box's logs, so
# a replacement box restored from it carries on. Without it, as on the first night of a month, the full one is made.
if ! q "BACKUP DATABASE aiscast TO Disk('backups', 'incr-$day') SETTINGS base_backup = Disk('backups', 'full-$month')"; then
	q "BACKUP DATABASE aiscast TO Disk('backups', 'full-$month')"
fi
# Alloy's textfile collector ships this, and ClickHouseBackupStale alerts on its age.
dir=/var/lib/alloy/textfile
mkdir -p "$dir"
printf '# TYPE aiscast_clickhouse_backup_last_success_timestamp_seconds gauge\naiscast_clickhouse_backup_last_success_timestamp_seconds %s\n' "$(date +%s)" >"$dir/clickhouse-backup.prom.tmp"
mv "$dir/clickhouse-backup.prom.tmp" "$dir/clickhouse-backup.prom"
