package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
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
	for alert, threshold := range map[string]string{"EgressHigh": "7e6", "EgressCritical": "18.66e6"} {
		want := "      - alert: " + alert + "\n        expr: " +
			`sum by (host) (rate(node_network_transmit_bytes_total{device!="lo"}[24h])) > ` + threshold + "\n"
		if !strings.Contains(string(rules), want) {
			t.Errorf("rules lack per-host %s threshold %q", alert, want)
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
	var config struct {
		Panels []struct {
			Title       string `json:"title"`
			FieldConfig struct {
				Overrides []struct {
					Matcher struct {
						Options string `json:"options"`
					} `json:"matcher"`
					Properties []struct {
						ID    string          `json:"id"`
						Value json.RawMessage `json:"value"`
					} `json:"properties"`
				} `json:"overrides"`
			} `json:"fieldConfig"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(dashboard, &config); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, panel := range config.Panels {
		if panel.Title != "Network" {
			continue
		}
		for _, override := range panel.FieldConfig.Overrides {
			if override.Matcher.Options != "/.* sent, 24 h mean/" {
				continue
			}
			for _, property := range override.Properties {
				if property.ID != "thresholds" {
					continue
				}
				var thresholds struct {
					Steps []struct {
						Color string   `json:"color"`
						Value *float64 `json:"value"`
					} `json:"steps"`
				}
				if err := json.Unmarshal(property.Value, &thresholds); err != nil {
					t.Fatal(err)
				}
				if len(thresholds.Steps) != 3 || thresholds.Steps[0].Color != "green" || thresholds.Steps[0].Value != nil ||
					thresholds.Steps[1].Color != "orange" || thresholds.Steps[1].Value == nil || *thresholds.Steps[1].Value != 7e6 ||
					thresholds.Steps[2].Color != "red" || thresholds.Steps[2].Value == nil || *thresholds.Steps[2].Value != 18.66e6 {
					t.Errorf("dashboard egress thresholds = %+v, want green, orange 7 MB/s, red 18.66 MB/s", thresholds.Steps)
				}
				found = true
			}
		}
	}
	if !found {
		t.Error("dashboard lacks thresholds for the Network panel's 24-hour sent series")
	}
}
