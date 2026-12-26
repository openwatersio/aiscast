package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/xml"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The Cloudsmith outage of 2026-10-09 as apt reported it on the box, which every deploy failed on.
const cloudsmith402 = `Err:2 https://dl.cloudsmith.io/public/caddy/stable/deb/debian any-version InRelease
  402  Payment Required [IP: 2600:9000:2375:8600:e:f4d2:20c0:93a1 443]
E: Failed to fetch https://dl.cloudsmith.io/public/caddy/stable/deb/debian/dists/any-version/InRelease  402  Payment Required [IP: 2600:9000:2375:8600:e:f4d2:20c0:93a1 443]
E: The repository 'https://dl.cloudsmith.io/public/caddy/stable/deb/debian any-version InRelease' is no longer signed.
`

// Grafana's repository answering 503, in apt's words; its source names no path after the host.
const grafana503 = `E: Failed to fetch https://apt.grafana.com/dists/stable/InRelease  503  Service Unavailable [IP: 104.18.0.1 443]
E: The repository 'https://apt.grafana.com stable InRelease' is no longer signed.
`

func TestOpsReadonlyClickHouseGrants(t *testing.T) {
	type config struct {
		Profile struct {
			Readonly                string `xml:"readonly"`
			MaxMemoryUsage          string `xml:"max_memory_usage"`
			MaxThreads              string `xml:"max_threads"`
			MaxExecutionTime        string `xml:"max_execution_time"`
			MaxResultRows           string `xml:"max_result_rows"`
			MaxResultBytes          string `xml:"max_result_bytes"`
			MaxConcurrentQueries    string `xml:"max_concurrent_queries_for_user"`
			AllowIntrospectionFuncs string `xml:"allow_introspection_functions"`
		} `xml:"profiles>ops_readonly"`
		User struct {
			Profile string   `xml:"profile"`
			Grants  []string `xml:"grants>query"`
		} `xml:"users>ops_readonly"`
	}

	b, err := os.ReadFile("deploy/rootfs/etc/clickhouse-server/users.d/ops-readonly.xml")
	if err != nil {
		t.Fatal(err)
	}
	var got config
	if err := xml.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Profile.Readonly != "1" {
		t.Fatalf("ops_readonly profile must remain read-only, got %q", got.Profile.Readonly)
	}
	if got.User.Profile != "ops_readonly" {
		t.Fatalf("ops_readonly user must use the bounded profile, got %q", got.User.Profile)
	}
	wantLimits := map[string][2]string{
		"memory": {got.Profile.MaxMemoryUsage, "1500000000"}, "threads": {got.Profile.MaxThreads, "2"},
		"runtime": {got.Profile.MaxExecutionTime, "1800"}, "result rows": {got.Profile.MaxResultRows, "1000000"},
		"result bytes": {got.Profile.MaxResultBytes, "100000000"}, "concurrency": {got.Profile.MaxConcurrentQueries, "1"},
		"introspection": {got.Profile.AllowIntrospectionFuncs, "0"},
	}
	for name, values := range wantLimits {
		if values[0] != values[1] {
			t.Errorf("ops_readonly %s limit changed: got %q want %q", name, values[0], values[1])
		}
	}

	wantTables := []string{"system.query_log", "system.processes", "system.merges", "system.parts", "system.disks"}
	wantColumns := map[string]string{
		"system.query_log": "type, event_time, query_start_time, query_duration_ms, read_rows, read_bytes, written_rows, written_bytes, result_rows, result_bytes, memory_usage, normalized_query_hash, query_kind, databases, tables, columns, exception_code, is_initial_query, user, peak_threads_usage, ProfileEvents",
		"system.processes": "is_initial_query, user, elapsed, is_cancelled, is_all_data_sent, read_rows, read_bytes, total_rows_approx, written_rows, written_bytes, memory_usage, peak_memory_usage, normalized_query_hash, query_kind, peak_threads_usage, ProfileEvents, current_database, is_internal",
		"system.merges":    "database, table, elapsed, progress, num_parts, source_part_names, result_part_name, partition_id, partition, is_mutation, total_size_bytes_compressed, total_size_bytes_uncompressed, total_size_marks, bytes_read_uncompressed, rows_read, bytes_written_uncompressed, rows_written, columns_written, memory_usage, thread_id, merge_type, merge_algorithm",
		"system.parts":     "partition, name, part_type, active, marks, rows, files, bytes_on_disk, data_compressed_bytes, data_uncompressed_bytes, modification_time, remove_time, refcount, min_time, max_time, partition_id, min_block_number, max_block_number, level, data_version, database, table, engine, disk_name",
		"system.disks":     "name, free_space, total_space, unreserved_space, keep_free_space, type, object_storage_type, metadata_type, is_encrypted, is_read_only, is_write_once, is_remote, is_broken",
	}
	if len(got.User.Grants) != 1+2*len(wantTables) {
		t.Fatalf("unexpected ops_readonly grants: %q", got.User.Grants)
	}
	if got.User.Grants[0] != "GRANT SELECT ON aiscast.*" {
		t.Fatalf("AIS data grant changed: %q", got.User.Grants[0])
	}
	for i, table := range wantTables {
		selectGrant := got.User.Grants[1+2*i]
		showGrant := got.User.Grants[2+2*i]
		wantSelect := "GRANT SELECT(" + wantColumns[table] + ") ON " + table
		if selectGrant != wantSelect {
			t.Errorf("%s must have exactly the reviewed column-scoped SELECT grant\n got: %q\nwant: %q", table, selectGrant, wantSelect)
		}
		if showGrant != "GRANT SHOW COLUMNS ON "+table {
			t.Errorf("%s must have only metadata discovery beside SELECT, got %q", table, showGrant)
		}
	}
	for _, grant := range got.User.Grants {
		upper := strings.ToUpper(grant)
		if strings.Contains(upper, "SYSTEM.*") || strings.Contains(upper, "WITH GRANT OPTION") {
			t.Errorf("broad or delegable grant is forbidden: %q", grant)
		}
		if !strings.HasPrefix(upper, "GRANT SELECT") && !strings.HasPrefix(upper, "GRANT SHOW COLUMNS") {
			t.Errorf("non-read privilege is forbidden: %q", grant)
		}
	}
}

func TestOpsClickHouseWrapperIsSingleFlight(t *testing.T) {
	b, err := os.ReadFile("deploy/rootfs/usr/local/sbin/aiscast-clickhouse-read")
	if err != nil {
		t.Fatal(err)
	}
	script := string(b)
	cwd := strings.Index(script, "cd /\n")
	input := strings.Index(script, "dd iflag=fullblock bs=1048577 count=1 of=\"$input\"")
	nul := strings.Index(script, "tr -d '\\000' <\"$input\"")
	localFiles := strings.Index(script, "(infile|outfile)")
	includes := strings.Index(script, "client-side SQL includes are not allowed")
	lock := strings.Index(script, "exec 9>/var/lib/aiscast-locks/clickhouse-read.lock")
	flock := strings.Index(script, "flock -n -E 75 9")
	client := strings.Index(script, "timeout --foreground --signal=TERM --kill-after=10s 1900s /usr/bin/clickhouse-client")
	if cwd < 0 || input < cwd || nul < input || localFiles < nul || includes < localFiles || lock < includes || flock < lock || client < flock {
		t.Fatal("the fixed wrapper must binary-safely bound and validate input, then take its independent nonblocking lock before starting the foreground bounded client")
	}
	for _, want := range []string{
		"target=$!",
		"exec timeout --foreground --signal=TERM --kill-after=10s 1900s /usr/bin/clickhouse-client",
		"--config-file=/etc/clickhouse-client/ops-readonly.xml",
		"--user ops_readonly",
		"--database aiscast",
		"--multiquery <&8",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("wrapper is missing fixed client option %q", want)
		}
	}
	setup, err := os.ReadFile("deploy/rootfs/usr/local/sbin/aiscast-clickhouse-read-lock-setup")
	if err != nil {
		t.Fatal(err)
	}
	setupScript := string(setup)
	for _, want := range []string{
		"install -d -o root -g root -m 0755 \"$dir\"",
		"[ -L \"$lock\" ]",
		"install -o aiscast-ch-read -g aiscast-ch-read -m 0600 /dev/null \"$lock\"",
		"chown aiscast-ch-read:aiscast-ch-read \"$lock\"",
	} {
		if !strings.Contains(setupScript, want) {
			t.Errorf("lock setup is missing %q", want)
		}
	}
	legacyDetect, err := os.ReadFile("deploy/rootfs/usr/local/sbin/aiscast-clickhouse-read-legacy-detect")
	if err != nil {
		t.Fatal(err)
	}
	legacyDetectScript := string(legacyDetect)
	for _, want := range []string{"echo absent", "echo legacy", "echo current", "could not inspect $rule (grep exit $status)"} {
		if !strings.Contains(legacyDetectScript, want) {
			t.Errorf("legacy detection is missing %q", want)
		}
	}
	legacyDrain, err := os.ReadFile("deploy/rootfs/usr/local/sbin/aiscast-clickhouse-read-legacy-drain")
	if err != nil {
		t.Fatal(err)
	}
	legacyDrainScript := string(legacyDrain)
	for _, want := range []string{"[ -e \"$marker\" ] || exit 0", "legacy_wrapper='^/bin/sh /usr/local/sbin/aiscast-clickhouse-read$'", "if [ \"$status\" -eq 1 ]; then", "rm -f \"$marker\""} {
		if !strings.Contains(legacyDrainScript, want) {
			t.Errorf("legacy drain is missing %q", want)
		}
	}
	apply, err := os.ReadFile("deploy/apply.sh")
	if err != nil {
		t.Fatal(err)
	}
	applyScript := string(apply)
	user := strings.Index(applyScript, "useradd --system --home-dir /nonexistent --shell /usr/sbin/nologin aiscast-ch-read")
	setupCall := strings.Index(applyScript, "sh rootfs/usr/local/sbin/aiscast-clickhouse-read-lock-setup")
	stageWrapper := strings.Index(applyScript, "wrapper_stage=rootfs/usr/local/sbin/aiscast-clickhouse-read")
	stageSudoers := strings.Index(applyScript, "sudoers_stage=rootfs/etc/sudoers.d/aiscast-clickhouse-read")
	stageKeys := strings.Index(applyScript, "ops_keys_stage=rootfs/etc/ssh/authorized_keys.d/ops")
	stageGrants := strings.Index(applyScript, "ops_grants_stage=rootfs/etc/clickhouse-server/users.d/ops-readonly.xml")
	stageClientConfig := strings.Index(applyScript, "client_config_stage=rootfs/etc/clickhouse-client/ops-readonly.xml")
	stageSSHD := strings.Index(applyScript, "sshd_stage=rootfs/etc/ssh/sshd_config.d/10-hardening.conf")
	validateSSHD := strings.Index(applyScript, "sshd -t -f \"$sshd_stage\"")
	copyRootfs := strings.Index(applyScript, "cp -R \"$rootfs_copy\"/. /")
	activateClientConfig := strings.Index(applyScript, "mv /etc/clickhouse-client/ops-readonly.xml.new /etc/clickhouse-client/ops-readonly.xml")
	activateWrapper := strings.Index(applyScript, "mv /usr/local/sbin/aiscast-clickhouse-read.new /usr/local/sbin/aiscast-clickhouse-read")
	activateSudoers := strings.Index(applyScript, "mv /etc/sudoers.d/aiscast-clickhouse-read.new /etc/sudoers.d/aiscast-clickhouse-read")
	legacyDetection := strings.Index(applyScript, "legacy_ops_client=true")
	markLegacy := strings.Index(applyScript, "install -o root -g root -m 0600 /dev/null \"$legacy_drain_marker\"")
	drainLegacy := strings.LastIndex(applyScript, "if ! /usr/local/sbin/aiscast-clickhouse-read-legacy-drain; then")
	activateGrants := strings.Index(applyScript, "mv /etc/clickhouse-server/users.d/ops-readonly.xml.new /etc/clickhouse-server/users.d/ops-readonly.xml")
	activateSSHD := strings.Index(applyScript, "mv /etc/ssh/sshd_config.d/10-hardening.conf.new /etc/ssh/sshd_config.d/10-hardening.conf")
	activateKeys := strings.Index(applyScript, "mv /etc/ssh/authorized_keys.d/ops.new /etc/ssh/authorized_keys.d/ops")
	if user < 0 || legacyDetection < 0 || markLegacy < legacyDetection || markLegacy > activateWrapper || setupCall < user || stageWrapper < setupCall || stageSudoers < setupCall || stageKeys < setupCall || stageGrants < setupCall || stageClientConfig < setupCall || stageSSHD < setupCall ||
		validateSSHD < stageSSHD || copyRootfs < validateSSHD || activateClientConfig < copyRootfs || activateWrapper < activateClientConfig || activateSudoers < activateWrapper || drainLegacy < activateSudoers ||
		activateGrants < drainLegacy || activateSSHD < activateGrants || activateKeys < activateSSHD ||
		!strings.Contains(applyScript, "rm -f \"$rootfs_copy/usr/local/sbin/aiscast-clickhouse-read\"") ||
		!strings.Contains(applyScript, "\"$rootfs_copy/etc/sudoers.d/aiscast-clickhouse-read\"") ||
		!strings.Contains(applyScript, "\"$rootfs_copy/etc/ssh/authorized_keys.d/ops\"") ||
		!strings.Contains(applyScript, "\"$rootfs_copy/etc/clickhouse-server/users.d/ops-readonly.xml\"") ||
		!strings.Contains(applyScript, "\"$rootfs_copy/etc/clickhouse-client/ops-readonly.xml\"") ||
		!strings.Contains(applyScript, "\"$rootfs_copy/etc/ssh/sshd_config.d/10-hardening.conf\"") ||
		!strings.Contains(applyScript, "legacy_state=$(sh rootfs/usr/local/sbin/aiscast-clickhouse-read-legacy-detect \"$legacy_sudoers\")") ||
		!strings.Contains(applyScript, "continuing the application deploy without expanded grants") {
		t.Fatal("deploy must durably mark and converge the legacy drain, exclude sensitive files from bulk copy, then atomically activate wrapper, sudo rule, grants, and persistent ops key in fail-closed order")
	}
	sudoers, err := os.ReadFile("deploy/rootfs/etc/sudoers.d/aiscast-clickhouse-read")
	if err != nil {
		t.Fatal(err)
	}
	sudoersScript := string(sudoers)
	if !strings.Contains(sudoersScript, "ops ALL=(aiscast-ch-read) NOPASSWD: /usr/local/sbin/aiscast-clickhouse-read") || strings.Contains(sudoersScript, "(clickhouse)") {
		t.Fatal("sudo must expose only the fixed wrapper under the dedicated client identity")
	}
	legacyDeny, err := os.ReadFile("deploy/rootfs/etc/sudoers.d/zz-aiscast-clickhouse-read-legacy-deny")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(legacyDeny), "ops ALL=(clickhouse) !/usr/local/sbin/aiscast-clickhouse-read") ||
		!strings.Contains(applyScript, "visudo -cf rootfs/etc/sudoers.d/zz-aiscast-clickhouse-read-legacy-deny") ||
		!strings.Contains(applyScript, "chmod 0440 /etc/sudoers.d/zz-aiscast-clickhouse-read-legacy-deny") {
		t.Fatal("a persistent, validated sudoers rule must deny the legacy clickhouse-account wrapper across rollback")
	}
	config, err := os.ReadFile("deploy/rootfs/etc/clickhouse-client/ops-readonly.xml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(config), "<clickhouse>") || !strings.Contains(applyScript, "install -o root -g root -m 0644 \"$client_config_stage\" /etc/clickhouse-client/ops-readonly.xml.new") {
		t.Fatal("deploy must stage a root-controlled explicit ClickHouse client config before replacing the wrapper")
	}
	for _, want := range []string{"ch_sum_before=$(clickhouse_config_sum)", "ch_restart_sum_before=$(clickhouse_restart_sum)", "[ \"$ch_restart_sum\" = \"$ch_restart_sum_before\" ]", "SHOW GRANTS FOR ops_readonly", "ClickHouse did not live-reload the expanded ops grants"} {
		if !strings.Contains(applyScript, want) {
			t.Errorf("ClickHouse live-reload migration is missing %q", want)
		}
	}
	unit, err := os.ReadFile("deploy/rootfs/etc/systemd/system/ops-egress.service")
	if err != nil {
		t.Fatal(err)
	}
	unitScript := string(unit)
	firewallStart := strings.Index(applyScript, "systemctl start ops-egress.service")
	sshd, err := os.ReadFile("deploy/rootfs/etc/ssh/sshd_config.d/10-hardening.conf")
	if err != nil {
		t.Fatal(err)
	}
	stopOverride, err := os.ReadFile("deploy/rootfs/etc/systemd/system/ops-egress.service.d/10-retain-rules.conf")
	if err != nil {
		t.Fatal(err)
	}
	withdrawKey := strings.Index(applyScript, "rm -f /run/aiscast-ops/authorized_keys")
	firstSSHReload := strings.Index(applyScript, "systemctl reload ssh")
	if !strings.Contains(unitScript, "ExecStart=/bin/sh -c '/usr/bin/rm -f /run/aiscast-ops/authorized_keys &&") ||
		!strings.Contains(unitScript, "ExecReload=/bin/sh -c '/usr/bin/rm -f /run/aiscast-ops/authorized_keys &&") ||
		strings.Count(unitScript, "/usr/sbin/nft -f /etc/aiscast/ops-egress.nft && /usr/bin/install") != 2 ||
		strings.Contains(unitScript, "nft delete table") || !strings.Contains(string(stopOverride), "ExecStop=\nExecStop=/usr/bin/rm -f") ||
		strings.Contains(unitScript, "RequiredBy=ssh.service") || strings.Contains(applyScript, "systemctl restart ops-egress.service") ||
		!strings.Contains(applyScript, "nft -c -f rootfs/etc/aiscast/ops-egress.nft") || firewallStart < 0 ||
		withdrawKey < activateGrants || firstSSHReload < withdrawKey || activateKeys < firstSSHReload || activateKeys > firewallStart ||
		!strings.Contains(string(sshd), "AuthorizedKeysFile /run/aiscast-ops/authorized_keys") {
		t.Fatal("ops login must use a runtime key published only after a validated transactional network restriction, without making recovery SSH depend on it")
	}
}

// TestAptUpdate runs deploy/apt-update.sh, which apply.sh sources on the box, against apt's output with
// apt-get, dpkg-query and clickhouse-server stood in for.
func TestOpsSourceOverlapPrivilege(t *testing.T) {
	apply, err := os.ReadFile("deploy/apply.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := string(apply)
	binary := strings.Index(script, "mv /opt/aiscast/aiscast.new /opt/aiscast/aiscast")
	rule := strings.Index(script, "mv /etc/sudoers.d/aiscast-ops.new /etc/sudoers.d/aiscast-ops")
	if binary < 0 || rule < 0 || rule < binary {
		t.Fatal("the ops privilege must be installed only after the supporting binary")
	}
	if _, err := os.Stat("deploy/rootfs/etc/sudoers.d/aiscast-ops"); !os.IsNotExist(err) {
		t.Fatal("the ops privilege must not be copied before the supporting binary")
	}
	sudoers, err := os.ReadFile("deploy/aiscast-ops.sudoers")
	if err != nil {
		t.Fatal(err)
	}
	line := "ops ALL=(aiscast) NOPASSWD: /opt/aiscast/aiscast source-overlap"
	if !strings.Contains(string(sudoers), line) || strings.Contains(string(sudoers), "*") {
		t.Fatal("the ops privilege must match only the argument-free report command")
	}
}

func TestCaddyLogGroupMembershipConverges(t *testing.T) {
	apply, err := os.ReadFile("deploy/apply.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := string(apply)
	if !strings.Contains(script, "gpasswd -M ops caddy-log") {
		t.Fatal("deploy must replace the caddy-log member list with ops")
	}
	if strings.Contains(script, "usermod -aG caddy-log") {
		t.Fatal("appending caddy-log membership leaves removed users with access")
	}
}

func TestDeployBundleIncludesOpsPrivilege(t *testing.T) {
	// Read the script in Go as well as through sh so the test cache follows shell-only changes.
	if _, err := os.ReadFile("deploy/deploy.sh"); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	binary := filepath.Join(tmp, "aiscast-linux")
	if err := os.WriteFile(binary, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	capture := filepath.Join(tmp, "bundle.tar.gz")
	args := filepath.Join(tmp, "ssh-args")
	ssh := filepath.Join(tmp, "ssh")
	if err := os.WriteFile(ssh, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >\"$ARGS\"\ncat >\"$CAPTURE\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "deploy/deploy.sh", "example.invalid", binary)
	cmd.Env = append(os.Environ(), "PATH="+tmp+":"+os.Getenv("PATH"), "CAPTURE="+capture, "ARGS="+args)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("deploy bundle: %v\n%s", err, out)
	}

	f, err := os.Open(capture)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	members := map[string]bool{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		members[h.Name] = true
	}
	for _, name := range []string{
		"apply.sh", "apt-update.sh", "env-defaults.sh", "aiscast-ops.sudoers", "aiscast.env.example",
		"alloy.env.example", "clickhouse-r2.env.example", "clickhouse-r2.xml", "rootfs/", "aiscast-linux",
	} {
		if !members[name] {
			t.Errorf("deployment bundle is missing %s", name)
		}
	}
	gotArgs, err := os.ReadFile(args)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"mktemp -d /tmp/aiscast-deploy.XXXXXX", "flock /var/lock/aiscast-deploy.lock"} {
		if !strings.Contains(string(gotArgs), want) {
			t.Errorf("ssh command is missing %q: %s", want, gotArgs)
		}
	}
	if strings.Contains(string(gotArgs), "rm -rf aiscast-deploy") {
		t.Errorf("ssh command still uses the shared staging directory: %s", gotArgs)
	}
}

func TestAptUpdate(t *testing.T) {
	// Opened here as well as by sh, so the test cache sees the script change.
	if _, err := os.ReadFile("deploy/apt-update.sh"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, out string
		code      string
		missing   string // a package dpkg-query reports removed
		noCH      bool   // no clickhouse-server on the box
		ok        bool
		installs  bool
	}{
		{name: "refresh", out: "Hit:1 http://archive.ubuntu.com/ubuntu noble InRelease\n", code: "0", ok: true, installs: true},
		{name: "a repository refuses, every package installed", out: cloudsmith402, code: "100", ok: true},
		{name: "a repository refuses, a package missing", out: cloudsmith402, code: "100", missing: "caddy"},
		{name: "a repository refuses, ClickHouse missing", out: cloudsmith402, code: "100", noCH: true},
		{name: "a repository is down", out: grafana503, code: "100", ok: true},
		{name: "two repositories refuse", out: cloudsmith402 + grafana503, code: "100", ok: true},
		{name: "a repository forbids", code: "100",
			out: "E: Failed to fetch https://apt.grafana.com/dists/stable/InRelease  403  Forbidden [IP: 104.18.0.1 443]\nE: The repository 'https://apt.grafana.com stable InRelease' is no longer signed.\n"},
		{name: "unsigned without a refusal", code: "100",
			out: cloudsmith402 + "E: The repository 'https://apt.grafana.com stable InRelease' is no longer signed.\n"},
		{name: "a key apt cannot verify", code: "100",
			out: "W: GPG error: https://apt.grafana.com stable InRelease: NO_PUBKEY 963FA27710458545\nE: The repository 'https://apt.grafana.com stable InRelease' is not signed.\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			bin := t.TempDir()
			stub := func(name, body string) {
				if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			stub("apt-get", `if [ "$1" = install ]; then echo INSTALLED; exit 0; fi; printf '%s' "$APT_OUT"; exit "$APT_CODE"`+"\n")
			stub("dpkg-query", `eval p=\${$#}; if [ "$p" = "$MISSING" ]; then printf 'rc '; else printf 'ii '; fi`+"\n")
			if !c.noCH {
				stub("clickhouse-server", "")
			}
			cmd := exec.Command("sh", "-c", `set -eu; . ./deploy/apt-update.sh; echo REACHED`)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "APT_OUT="+c.out, "APT_CODE="+c.code, "MISSING="+c.missing)
			out, err := cmd.CombinedOutput()
			got := string(out)
			if c.ok != (err == nil && strings.Contains(got, "REACHED")) {
				t.Fatalf("ok %v: %v\n%s", c.ok, err, got)
			}
			if c.installs != strings.Contains(got, "INSTALLED") {
				t.Errorf("installs %v:\n%s", c.installs, got)
			}
			if refused := c.ok && !c.installs; refused != strings.Contains(got, "::warning title=apt::") {
				t.Errorf("warning %v:\n%s", refused, got)
			}
		})
	}
}

// TestEnvDefaults runs deploy/env-defaults.sh, which apply.sh runs before each restart, against settings files
// as a box may hold them. An unset or empty line meant on, or the working directory, to the binaries that ran
// before the server's defaults were off and loopback, so each must come out set; a value the operator chose stays.
func TestEnvDefaults(t *testing.T) {
	if _, err := os.ReadFile("deploy/env-defaults.sh"); err != nil { // so the test cache sees the script change
		t.Fatal(err)
	}
	all := []string{"UDP_ADDR=:10110", "KYSTVERKET=1", "DIGITRAFFIC=1", "ARCHIVE_DIR=/var/lib/aiscast/archive", "ACCESS_DIR=/var/lib/aiscast/access", "ENTITLEMENTS_MAX_STALENESS=48h"}
	for _, c := range []struct {
		name, in string
		added    []string
	}{
		{name: "no lines", in: "ISSUER_PUBKEYS=a:b\n", added: all},
		{name: "no final newline", in: "ISSUER_PUBKEYS=a:b", added: all},
		{name: "every line set", in: "UDP_ADDR=127.0.0.1:10110\nKYSTVERKET=0\nDIGITRAFFIC=0\nARCHIVE_DIR=off\nACCESS_DIR=off\nENTITLEMENTS_MAX_STALENESS=5m\n"},
		{name: "empty, quoted empty and blank values", in: "UDP_ADDR=\nKYSTVERKET=\"\"\nDIGITRAFFIC= \nARCHIVE_DIR=''\nACCESS_DIR=\nENTITLEMENTS_MAX_STALENESS=\n", added: all},
		{name: "indented and spaced lines are set", in: "  UDP_ADDR=127.0.0.1:10110\nKYSTVERKET =0\nDIGITRAFFIC= 0\nARCHIVE_DIR=a\nACCESS_DIR=b\nENTITLEMENTS_MAX_STALENESS = 5m\n"},
		{name: "the last line of a name wins", in: "KYSTVERKET=1\nKYSTVERKET=\nDIGITRAFFIC=\nDIGITRAFFIC=0\nUDP_ADDR=x:1\nARCHIVE_DIR=a\nACCESS_DIR=b\nENTITLEMENTS_MAX_STALENESS=5m\n", added: []string{"KYSTVERKET=1"}},
		{name: "a comment is not a value", in: "#KYSTVERKET=0\nDIGITRAFFIC=1\nUDP_ADDR=x:1\nARCHIVE_DIR=a\nACCESS_DIR=b\nENTITLEMENTS_MAX_STALENESS=5m\n", added: []string{"KYSTVERKET=1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "aiscast.env")
			if err := os.WriteFile(file, []byte(c.in), 0o600); err != nil {
				t.Fatal(err)
			}
			for run := 1; run <= 2; run++ { // a second deploy adds nothing more
				if out, err := exec.Command("sh", "deploy/env-defaults.sh", file).CombinedOutput(); err != nil {
					t.Fatalf("run %d: %v\n%s", run, err, out)
				}
			}
			got, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			want := c.in
			if len(c.added) > 0 {
				want = strings.TrimSuffix(want, "\n") + "\n" + strings.Join(c.added, "\n") + "\n"
			}
			if string(got) != want {
				t.Errorf("settings file:\n%s\nwant:\n%s", got, want)
			}
			backup, err := os.ReadFile(file + ".pre-defaults")
			if len(c.added) == 0 {
				if !os.IsNotExist(err) {
					t.Errorf("an unchanged file was backed up (err %v)", err)
				}
			} else if string(backup) != c.in {
				t.Errorf("backup = %q (err %v), want the file as it was", backup, err)
			} else if fi, _ := os.Stat(file + ".pre-defaults"); fi.Mode().Perm() != 0o600 {
				t.Errorf("backup mode %v: it holds the file's secrets, want 0600", fi.Mode().Perm())
			}
		})
	}
}

// Each Hetzner server has its own included traffic allowance. Keep alerts and dashboard series split by host,
// so two individually-under-budget servers cannot be added together into a false overage alert.
func TestEgressMonitoringIsPerHost(t *testing.T) {
	rules, err := os.ReadFile("deploy/grafana/rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, threshold := range []string{"7e6", "11.2e6"} {
		want := `sum by (host) (rate(node_network_transmit_bytes_total{device!="lo"}[24h])) > ` + threshold
		if !strings.Contains(string(rules), want) {
			t.Errorf("rules lack per-host threshold %q", want)
		}
	}

	dashboard, err := os.ReadFile("deploy/grafana/capacity.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`sum by (host) (rate(node_network_transmit_bytes_total{device!=\"lo\"}[$__rate_interval]))`,
		`sum by (host) (rate(node_network_receive_bytes_total{device!=\"lo\"}[$__rate_interval]))`,
		`sum by (host) (rate(node_network_transmit_bytes_total{device!=\"lo\"}[24h]))`,
	} {
		if !strings.Contains(string(dashboard), want) {
			t.Errorf("dashboard lacks per-host query %q", want)
		}
	}
}
