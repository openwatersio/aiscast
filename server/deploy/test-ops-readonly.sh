#!/bin/sh
# Exercise the deployed XML and fixed wrapper against the ClickHouse patch running in production.
set -eu

server_dir=$(CDPATH='' cd -- "$(dirname "$0")/.." && pwd)
image=clickhouse/clickhouse-server:26.8.15.10
name=aiscast-ops-readonly-test-$$
lock=/var/lib/aiscast-locks/clickhouse-read.lock
legacy_marker=/var/lib/aiscast-locks/legacy-client-drain
runner=aiscast-ch-read
stage=$(mktemp -d /tmp/aiscast-ops-readonly-test.XXXXXX)
install -d "$stage/users.d" "$stage/client" "$stage/sbin"
install -m 0644 "$server_dir/deploy/rootfs/etc/clickhouse-server/config.d/aiscast.xml" "$stage/aiscast.xml"
install -m 0644 "$server_dir/deploy/rootfs/etc/clickhouse-server/users.d/ops-readonly.xml" "$stage/users.d/ops-readonly.xml"
install -m 0644 "$server_dir/deploy/rootfs/etc/clickhouse-client/ops-readonly.xml" "$stage/client/ops-readonly.xml"
for script in aiscast-clickhouse-read aiscast-clickhouse-read-lock-setup aiscast-clickhouse-read-legacy-detect aiscast-clickhouse-read-legacy-drain; do
	install -m 0755 "$server_dir/deploy/rootfs/usr/local/sbin/$script" "$stage/sbin/$script"
done
cleanup() {
	docker stop "$name" >/dev/null 2>&1 || true
	rm -rf -- "$stage"
}
trap cleanup EXIT INT TERM

docker run -d --rm --name "$name" \
	-v "$stage/aiscast.xml:/etc/clickhouse-server/config.d/aiscast.xml:ro" \
	-v "$stage/users.d:/etc/clickhouse-server/users.d" \
	--tmpfs /etc/clickhouse-client:rw,mode=0755 \
	-v "$stage/sbin:/usr/local/sbin" \
	"$image" >/dev/null
docker exec -i --user root "$name" sh -c 'cat >/etc/clickhouse-client/ops-readonly.xml && chmod 0644 /etc/clickhouse-client/ops-readonly.xml' <"$stage/client/ops-readonly.xml"

ready=false
i=0
while [ "$i" -lt 60 ]; do
	if docker exec "$name" clickhouse-client --query "SELECT count() FROM system.tables WHERE database = 'system' AND name = 'query_log'" 2>/dev/null | grep -qx 1; then
		ready=true
		break
	fi
	i=$((i + 1))
	sleep 1
done
if [ "$ready" != true ]; then
	docker logs "$name" >&2
	exit 1
fi

# Detection distinguishes legacy/current/absent rules and propagates inspection failures.
docker exec --user root "$name" sh -c "printf '%s\n' 'ops ALL=(clickhouse) NOPASSWD: /usr/local/sbin/aiscast-clickhouse-read' >/tmp/legacy.sudoers; printf '%s\n' 'ops ALL=(aiscast-ch-read) NOPASSWD: /usr/local/sbin/aiscast-clickhouse-read' >/tmp/current.sudoers"
docker exec "$name" /usr/local/sbin/aiscast-clickhouse-read-legacy-detect /tmp/legacy.sudoers | grep -qx legacy
docker exec "$name" /usr/local/sbin/aiscast-clickhouse-read-legacy-detect /tmp/current.sudoers | grep -qx current
docker exec "$name" /usr/local/sbin/aiscast-clickhouse-read-legacy-detect /tmp/absent.sudoers | grep -qx absent
docker exec --user root "$name" sh -c "install -d -m 0755 /tmp/bad-detect; printf '#!/bin/sh\\nexit 3\\n' >/tmp/bad-detect/grep; chmod 0755 /tmp/bad-detect/grep"
set +e
docker exec --env PATH=/tmp/bad-detect:/usr/bin:/bin "$name" /usr/local/sbin/aiscast-clickhouse-read-legacy-detect /tmp/legacy.sudoers >/dev/null 2>&1
detect_error_status=$?
set -e
if [ "$detect_error_status" -ne 3 ]; then
	echo "legacy sudoers inspection error returned $detect_error_status, want 3" >&2
	exit 1
fi

docker exec --user root "$name" useradd --system --home-dir /nonexistent --shell /usr/sbin/nologin "$runner"
docker exec --user root "$name" /usr/local/sbin/aiscast-clickhouse-read-lock-setup
if ! docker exec --user root "$name" stat -c '%U:%G %a' "$lock" | grep -qx "$runner:$runner 600"; then
	echo 'lock ownership or mode is wrong' >&2
	exit 1
fi
# A root smoke test can leave the lock root-owned. Reapplying setup repairs it without replacing its inode.
docker exec --user root "$name" chown root:root "$lock"
docker exec --user root "$name" /usr/local/sbin/aiscast-clickhouse-read-lock-setup
docker exec --user root "$name" stat -c '%U:%G %a' "$lock" | grep -qx "$runner:$runner 600"
# The runner may write the file, but the root-owned parent prevents replacing its directory entry.
if docker exec --user "$runner" "$name" sh -c 'touch /var/lib/aiscast-locks/replacement && mv -f /var/lib/aiscast-locks/replacement /var/lib/aiscast-locks/clickhouse-read.lock' >/dev/null 2>&1; then
	echo "$runner unexpectedly replaced the root-controlled lock" >&2
	exit 1
fi

docker exec "$name" clickhouse-client --query 'CREATE DATABASE aiscast'
docker exec "$name" clickhouse-client --query 'CREATE TABLE aiscast.grant_test (n UInt8) ENGINE = MergeTree ORDER BY n'
docker exec "$name" clickhouse-client --query 'INSERT INTO aiscast.grant_test VALUES (1)'
wrapper() {
	docker exec -i --user "$runner" "$name" /usr/local/sbin/aiscast-clickhouse-read
}
allowed() {
	docker exec "$name" clickhouse-client --user ops_readonly --query "$1 FORMAT Null"
}
denied() {
	if output=$(docker exec "$name" clickhouse-client --user ops_readonly --query "$1 FORMAT Null" 2>&1); then
		echo "restricted query unexpectedly succeeded: $1" >&2
		exit 1
	fi
	if ! printf '%s\n' "$output" | grep -Eq 'ACCESS_DENIED|QUERY_IS_PROHIBITED'; then
		echo "restricted query failed for the wrong reason: $1" >&2
		printf '%s\n' "$output" >&2
		exit 1
	fi
}

allowed 'SELECT type, event_time, query_start_time, query_duration_ms, read_rows, read_bytes, written_rows, written_bytes, result_rows, result_bytes, memory_usage, normalized_query_hash, query_kind, databases, tables, columns, exception_code, is_initial_query, user, peak_threads_usage, ProfileEvents FROM system.query_log LIMIT 0'
allowed 'SELECT is_initial_query, user, elapsed, is_cancelled, is_all_data_sent, read_rows, read_bytes, total_rows_approx, written_rows, written_bytes, memory_usage, peak_memory_usage, normalized_query_hash, query_kind, peak_threads_usage, ProfileEvents, current_database, is_internal FROM system.processes LIMIT 0'
allowed 'SELECT database, table, elapsed, progress, num_parts, source_part_names, result_part_name, partition_id, partition, is_mutation, total_size_bytes_compressed, total_size_bytes_uncompressed, total_size_marks, bytes_read_uncompressed, rows_read, bytes_written_uncompressed, rows_written, columns_written, memory_usage, thread_id, merge_type, merge_algorithm FROM system.merges LIMIT 0'
allowed 'SELECT partition, name, part_type, active, marks, rows, files, bytes_on_disk, data_compressed_bytes, data_uncompressed_bytes, modification_time, remove_time, refcount, min_time, max_time, partition_id, min_block_number, max_block_number, level, data_version, database, table, engine, disk_name FROM system.parts LIMIT 0'
allowed 'SELECT name, free_space, total_space, unreserved_space, keep_free_space, type, object_storage_type, metadata_type, is_encrypted, is_read_only, is_write_once, is_remote, is_broken FROM system.disks LIMIT 0'
allowed 'DESCRIBE TABLE system.query_log'
# ClickHouse implicitly exposes metadata for tables a user can see; keep this residual path visibility explicit.
allowed "SELECT data_paths, metadata_path FROM system.tables WHERE database = 'system' AND name = 'query_log'"

# Prove the installed wrapper, not only direct clients, fixes database identity and readonly behavior.
expected_identity=$(printf 'ops_readonly\taiscast\t1')
actual_identity=$(printf '%s\n' "SELECT currentUser(), currentDatabase(), getSetting('readonly') FORMAT TSV" | wrapper)
if [ "$actual_identity" != "$expected_identity" ]; then
	echo "wrapper identity was $actual_identity" >&2
	exit 1
fi
# A malformed config in a caller-controlled cwd is ignored in favor of the explicit root-owned config.
docker exec --user root "$name" sh -c "install -d -o $runner -g $runner -m 0755 /tmp/caller && printf '<broken' >/tmp/caller/clickhouse-client.xml"
actual_identity=$(printf '%s\n' "SELECT currentUser(), currentDatabase(), getSetting('readonly') FORMAT TSV" | docker exec -i --workdir /tmp/caller --user "$runner" "$name" /usr/local/sbin/aiscast-clickhouse-read)
if [ "$actual_identity" != "$expected_identity" ]; then
	echo "caller cwd changed wrapper identity to $actual_identity" >&2
	exit 1
fi
# Atomic client-config replacement never exposes a missing or partial explicit config to a starting wrapper.
docker exec --user root "$name" cp /etc/clickhouse-client/ops-readonly.xml /tmp/ops-readonly-client.xml
docker exec --user root "$name" rm -f /tmp/config-replace-ready /tmp/config-replace-stop
(
	i=0
	while ! docker exec --user root "$name" test -e /tmp/config-replace-stop; do
		docker exec --user root "$name" sh -c 'install -o root -g root -m 0644 /tmp/ops-readonly-client.xml /etc/clickhouse-client/ops-readonly.xml.new && mv /etc/clickhouse-client/ops-readonly.xml.new /etc/clickhouse-client/ops-readonly.xml'
		i=$((i + 1))
		if [ "$i" -eq 1 ]; then
			docker exec --user root "$name" touch /tmp/config-replace-ready
		fi
	done
) &
config_replacer=$!
i=0
while ! docker exec --user root "$name" test -e /tmp/config-replace-ready; do
	i=$((i + 1))
	if [ "$i" -eq 100 ]; then
		echo 'client config replacement did not begin' >&2
		exit 1
	fi
	sleep 0.1
done
i=0
while [ "$i" -lt 20 ]; do
	printf '%s\n' 'SELECT 1' | wrapper | grep -qx 1
	i=$((i + 1))
done
docker exec --user root "$name" touch /tmp/config-replace-stop
wait "$config_replacer"
printf '%s\n' 'SELECT normalized_query_hash FROM system.query_log LIMIT 0' | wrapper >/dev/null
if printf '%s\n' 'CREATE TABLE aiscast.wrapper_forbidden (n UInt8) ENGINE = Memory' | wrapper >/dev/null 2>&1; then
	echo 'wrapper unexpectedly permitted a write' >&2
	exit 1
fi
if docker exec --user "$runner" "$name" /usr/local/sbin/aiscast-clickhouse-read --user default </dev/null >/dev/null 2>&1; then
	echo 'wrapper unexpectedly accepted arguments' >&2
	exit 1
fi
# Client-side file clauses are rejected by the wrapper itself, even for a writable destination.
set +e
outfile_error=$(printf '%s\n' "SELECT 1 InTo OuTfIlE '/tmp/ops-readonly-output-test'" | wrapper 2>&1 >/dev/null)
outfile_status=$?
infile_error=$(printf '%s\n' "INSERT INTO aiscast.grant_test FROM InFiLe '/tmp/input'" | wrapper 2>&1 >/dev/null)
infile_status=$?
docker exec --user root "$name" sh -c "printf 'SELECT 1\\n' >/tmp/included-query.sql && chmod 0644 /tmp/included-query.sql"
include_error=$(printf '%s\n' '\i /tmp/included-query.sql' | wrapper 2>&1 >/dev/null)
include_status=$?
set -e
if [ "$outfile_status" -ne 65 ] || [ "$infile_status" -ne 65 ] || \
	[ "$include_status" -ne 65 ] || \
	! printf '%s\n' "$outfile_error" | grep -q 'client-side file words are not allowed' || \
	! printf '%s\n' "$infile_error" | grep -q 'client-side file words are not allowed' || \
	! printf '%s\n' "$include_error" | grep -q 'client-side SQL includes are not allowed'; then
	echo "client-side file features returned $outfile_status/$infile_status/$include_status" >&2
	exit 1
fi
if docker exec --user root "$name" test -e /tmp/ops-readonly-output-test; then
	echo 'client-side output file exists despite wrapper rejection' >&2
	exit 1
fi
printf '%s\n' 'SELECT 1 AS outfile_count' | wrapper | grep -qx 1

for sql in \
	'SELECT query FROM system.query_log LIMIT 0' \
	'SELECT Settings FROM system.query_log LIMIT 0' \
	'SELECT exception FROM system.query_log LIMIT 0' \
	'SELECT client_name FROM system.query_log LIMIT 0' \
	'SELECT address FROM system.query_log LIMIT 0' \
	'SELECT * FROM system.query_log LIMIT 0' \
	'SELECT query FROM system.processes LIMIT 0' \
	'SELECT source_part_paths FROM system.merges LIMIT 0' \
	'SELECT path FROM system.parts LIMIT 0' \
	'SELECT path FROM system.disks LIMIT 0' \
	'SELECT name FROM system.users LIMIT 0' \
	'CREATE DATABASE forbidden_ops_readonly_test'
do
	denied "$sql"
done

# Read real rows from another user's current and retained work, plus the test part and disk.
(docker exec "$name" clickhouse-client --query 'SELECT sleep(3)' >/dev/null) &
load=$!
visible=false
i=0
while [ "$i" -lt 20 ]; do
	if docker exec "$name" clickhouse-client --user ops_readonly --query "SELECT count() FROM system.processes WHERE user = 'default'" | grep -Eq '^[1-9][0-9]*$'; then
		visible=true
		break
	fi
	i=$((i + 1))
	sleep 0.1
done
if [ "$visible" != true ]; then
	echo 'ops_readonly did not see another user current query' >&2
	exit 1
fi
wait "$load"
docker exec "$name" clickhouse-client --query 'SYSTEM FLUSH LOGS'
docker exec "$name" clickhouse-client --user ops_readonly --query "SELECT count() FROM system.query_log WHERE user = 'default'" | grep -Eq '^[1-9][0-9]*$'
docker exec "$name" clickhouse-client --user ops_readonly --query "SELECT count() FROM system.parts WHERE database = 'aiscast' AND table = 'grant_test'" | grep -Eq '^[1-9][0-9]*$'
docker exec "$name" clickhouse-client --user ops_readonly --query 'SELECT count() FROM system.disks' | grep -Eq '^[1-9][0-9]*$'

# Incomplete input is read before the lock, so it cannot block another complete diagnostic.
{ printf '%s' 'SELECT 1'; sleep 3; } | wrapper >/dev/null &
incomplete=$!
sleep 1
printf '%s\n' 'SELECT 1' | wrapper >/dev/null
wait "$incomplete"
# Exactly 1 MiB passes the wrapper boundary (the server's smaller max_query_size may then reject it);
# larger and NUL-containing inputs are rejected by the wrapper before the client or lock.
set +e
{ printf 'SELECT 1 --'; head -c 1048565 /dev/zero | tr '\000' ' '; } | wrapper >/dev/null 2>/dev/null
exact_status=$?
head -c 1048577 /dev/zero | tr '\000' ' ' | wrapper >/dev/null 2>/dev/null
large_status=$?
{ printf 'SELECT 1'; printf '\000'; printf '2'; } | wrapper >/dev/null 2>/dev/null
nul_status=$?
{ printf 'SELECT 1'; head -c 1048568 /dev/zero | tr '\000' ' '; printf '\000'; } | wrapper >/dev/null 2>/dev/null
large_nul_status=$?
set -e
if [ "$exact_status" -ne 62 ]; then
	echo "exact-limit input returned $exact_status, want ClickHouse max-query-size status 62" >&2
	exit 1
fi
if [ "$large_status" -ne 65 ]; then
	echo "oversized input returned $large_status, want 65" >&2
	exit 1
fi
if [ "$nul_status" -ne 65 ] || [ "$large_nul_status" -ne 65 ]; then
	echo "NUL inputs returned $nul_status/$large_nul_status, want 65/65" >&2
	exit 1
fi

# First upgrade drains an old shell that opened the replaced wrapper but has not exec'd its client yet.
legacy_wrapper='^/bin/sh /usr/local/sbin/aiscast-clickhouse-read$'
docker exec --user root "$name" sh -c "cp /usr/local/sbin/aiscast-clickhouse-read /tmp/current-wrapper; rm -f /tmp/legacy-gate; mkfifo /tmp/legacy-gate; cat >/usr/local/sbin/aiscast-clickhouse-read <<'EOF'
#!/bin/sh
read ignored </tmp/legacy-gate
exec /usr/bin/clickhouse-client --host 127.0.0.1 --port 9000 --user ops_readonly --database aiscast --multiquery
EOF
chmod 0755 /usr/local/sbin/aiscast-clickhouse-read"
docker exec --user clickhouse "$name" /usr/local/sbin/aiscast-clickhouse-read >/dev/null 2>&1 &
legacy_shell_exec=$!
legacy_shell_active=false
i=0
while [ "$i" -lt 100 ]; do
	if docker exec --user root "$name" pgrep -u clickhouse -f "$legacy_wrapper" >/dev/null; then
		legacy_shell_active=true
		break
	fi
	i=$((i + 1))
	sleep 0.1
done
if [ "$legacy_shell_active" != true ]; then
	echo 'legacy wrapper shell did not begin' >&2
	exit 1
fi
docker exec --user root "$name" sh -c "install -o root -g root -m 0600 /dev/null '$legacy_marker' && /usr/local/sbin/aiscast-clickhouse-read-legacy-drain"
i=0
while kill -0 "$legacy_shell_exec" 2>/dev/null && [ "$i" -lt 20 ]; do
	i=$((i + 1))
	sleep 0.1
done
if kill -0 "$legacy_shell_exec" 2>/dev/null; then
	docker exec --user root "$name" pkill -KILL -u clickhouse -f "$legacy_wrapper" 2>/dev/null || true
	kill "$legacy_shell_exec" 2>/dev/null || true
	wait "$legacy_shell_exec" 2>/dev/null || true
	echo 'legacy wrapper shell did not exit after the drain' >&2
	exit 1
fi
set +e
wait "$legacy_shell_exec"
legacy_shell_status=$?
set -e
if [ "$legacy_shell_status" -eq 0 ] || docker exec --user root "$name" pgrep -u clickhouse -f "$legacy_wrapper" >/dev/null || \
	docker exec --user root "$name" test -e "$legacy_marker"; then
	echo 'legacy wrapper shell was not drained' >&2
	exit 1
fi
docker exec --user root "$name" sh -c 'cp /tmp/current-wrapper /usr/local/sbin/aiscast-clickhouse-read && chmod 0755 /usr/local/sbin/aiscast-clickhouse-read'

# The same transition drains the exact established client, including one waiting on stdin and absent from
# system.processes, before activating expanded grants.
legacy_client='^/usr/bin/clickhouse-client --host 127[.]0[.]0[.]1 --port 9000 --user ops_readonly --database aiscast --multiquery$'
{ printf '%s' 'SELECT 1'; sleep 30; } | docker exec -i --user clickhouse "$name" /usr/bin/clickhouse-client \
	--host 127.0.0.1 --port 9000 --user ops_readonly --database aiscast --multiquery >/dev/null 2>&1 &
legacy=$!
legacy_active=false
i=0
while [ "$i" -lt 100 ]; do
	if docker exec --user root "$name" pgrep -u clickhouse -f "$legacy_client" >/dev/null; then
		legacy_active=true
		break
	fi
	i=$((i + 1))
	sleep 0.1
done
if [ "$legacy_active" != true ]; then
	echo 'legacy diagnostic client did not begin' >&2
	exit 1
fi
docker exec --user root "$name" sh -c "install -o root -g root -m 0600 /dev/null '$legacy_marker' && /usr/local/sbin/aiscast-clickhouse-read-legacy-drain"
set +e
wait "$legacy"
legacy_status=$?
set -e
if [ "$legacy_status" -eq 0 ] || docker exec --user root "$name" pgrep -u clickhouse -f "$legacy_client" >/dev/null || \
	docker exec --user root "$name" test -e "$legacy_marker"; then
	echo 'legacy diagnostic client was not drained' >&2
	exit 1
fi
# An inspection failure retains the durable marker; the next successful convergence removes it.
docker exec --user root "$name" sh -c "install -o root -g root -m 0600 /dev/null '$legacy_marker'; install -d -m 0755 /tmp/bad-drain; printf '#!/bin/sh\\nexit 1\\n' >/tmp/bad-drain/pkill; printf '#!/bin/sh\\nexit 3\\n' >/tmp/bad-drain/pgrep; chmod 0755 /tmp/bad-drain/pkill /tmp/bad-drain/pgrep"
set +e
docker exec --env PATH=/tmp/bad-drain:/usr/bin:/bin --user root "$name" /usr/local/sbin/aiscast-clickhouse-read-legacy-drain >/dev/null 2>&1
drain_error_status=$?
set -e
if [ "$drain_error_status" -ne 3 ] || ! docker exec --user root "$name" test -e "$legacy_marker"; then
	echo "legacy inspection error returned $drain_error_status or cleared its marker" >&2
	exit 1
fi
docker exec --user root "$name" /usr/local/sbin/aiscast-clickhouse-read-legacy-drain
docker exec --user root "$name" test ! -e "$legacy_marker"
printf '%s\n' 'SELECT count() FROM system.processes' | wrapper >/dev/null

# A system.processes-first query bypasses ClickHouse's user concurrency limit. The wrapper must still reject overlap.
(printf '%s\n' 'SELECT sleep(3)' | wrapper >/dev/null) &
first=$!
held=false
i=0
while [ "$i" -lt 100 ]; do
	if docker exec "$name" clickhouse-client --query "SELECT count() FROM system.processes WHERE user = 'ops_readonly'" | grep -Eq '^[1-9][0-9]*$'; then
		held=true
		break
	fi
	i=$((i + 1))
	sleep 0.1
done
if [ "$held" != true ]; then
	echo 'first wrapper did not begin its query' >&2
	exit 1
fi
inode_before=$(docker exec --user root "$name" stat -c %i "$lock")
docker exec --user root "$name" /usr/local/sbin/aiscast-clickhouse-read-lock-setup
inode_after=$(docker exec --user root "$name" stat -c %i "$lock")
if [ "$inode_before" != "$inode_after" ]; then
	echo 'lock setup replaced a held inode' >&2
	exit 1
fi
set +e
printf '%s\n' 'SELECT 1' | wrapper >/dev/null 2>/dev/null
second_status=$?
printf '%s\n' 'SELECT count() FROM system.processes' | wrapper >/dev/null 2>/dev/null
processes_status=$?
set -e
wait "$first"
if [ "$second_status" -ne 75 ] || [ "$processes_status" -ne 75 ]; then
	echo "overlapping wrappers returned $second_status/$processes_status, want 75/75" >&2
	exit 1
fi

# A signal to only the wrapper PID (which execs timeout) stops a workload that cannot finish naturally
# within the two-second assertion deadline and releases the lock promptly.
docker exec -d --user "$runner" "$name" sh -c "printf '%s\\n' 'SELECT sum(cityHash64(number)) FROM numbers_mt(1000000000000)' | /usr/local/sbin/aiscast-clickhouse-read >/dev/null"
wrapper_pid=
i=0
while [ "$i" -lt 100 ]; do
	wrapper_pid=$(docker exec --user root "$name" pgrep -u "$runner" -f '^timeout --foreground --signal=TERM --kill-after=10s 1900s /usr/bin/clickhouse-client ' | head -n 1 || true)
	active=$(docker exec "$name" clickhouse-client --query "SELECT count() FROM system.processes WHERE user = 'ops_readonly'" || true)
	if [ -n "$wrapper_pid" ] && printf '%s\n' "$active" | grep -Eq '^[1-9][0-9]*$' && ! docker exec --user "$runner" "$name" flock -n "$lock" true >/dev/null 2>&1; then
		break
	fi
	wrapper_pid=
	i=$((i + 1))
	sleep 0.1
done
if [ -z "$wrapper_pid" ]; then
	echo 'could not find an active interruptible wrapper' >&2
	exit 1
fi
docker exec --user root "$name" kill -TERM "$wrapper_pid"
released=false
(sleep 2) &
release_timer=$!
while kill -0 "$release_timer" 2>/dev/null; do
	if docker exec --user root "$name" test ! -d "/proc/$wrapper_pid" && docker exec --user "$runner" "$name" flock -n "$lock" true >/dev/null 2>&1; then
		released=true
		kill "$release_timer" 2>/dev/null || true
		break
	fi
	sleep 0.05
done
wait "$release_timer" 2>/dev/null || true
if [ "$released" != true ]; then
	echo 'wrapper-PID interruption did not stop the long client and release its lock within two seconds' >&2
	exit 1
fi

# Validator failures fail closed before the client runs.
docker exec --user root "$name" sh -c "install -d -m 0755 /tmp/bad-grep && printf '#!/bin/sh\\nexit 70\\n' >/tmp/bad-grep/grep && chmod 0755 /tmp/bad-grep/grep"
set +e
validation_error=$(printf '%s\n' 'SELECT 1' | docker exec -i --env PATH=/tmp/bad-grep:/usr/bin:/bin --user "$runner" "$name" /usr/local/sbin/aiscast-clickhouse-read 2>&1 >/dev/null)
validation_status=$?
set -e
if [ "$validation_status" -ne 74 ] || ! printf '%s\n' "$validation_error" | grep -q 'could not validate query input'; then
	echo "validator error returned $validation_status with: $validation_error" >&2
	exit 1
fi

# Operational flock failures retain their status and are not reported as another running query.
docker exec --user root "$name" sh -c "install -d -m 0755 /tmp/bad-flock && printf '#!/bin/sh\\nexit 70\\n' >/tmp/bad-flock/flock && chmod 0755 /tmp/bad-flock/flock"
set +e
lock_error=$(printf '%s\n' 'SELECT 1' | docker exec -i --env PATH=/tmp/bad-flock:/usr/bin:/bin --user "$runner" "$name" /usr/local/sbin/aiscast-clickhouse-read 2>&1 >/dev/null)
lock_status=$?
set -e
if [ "$lock_status" -ne 70 ] || ! printf '%s\n' "$lock_error" | grep -q 'could not lock ops_readonly query slot'; then
	echo "flock error returned $lock_status with: $lock_error" >&2
	exit 1
fi

printf 'ops_readonly grants and wrapper passed on ClickHouse 26.8.15.10\n'
