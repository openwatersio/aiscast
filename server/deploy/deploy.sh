#!/bin/sh
# One-step deploy: ship the binary and the config bundle, converge the box,
# restart once.
# Usage: server/deploy/deploy.sh root@ais.example.org [linux-amd64-binary]
# Without a binary argument it builds first: natively on linux/amd64, and in the Go container elsewhere.
# Bookworm's glibc is older than the box's, so the binary runs there. Works the same on a fresh Ubuntu box
# and the live one; CI runs it on every push to main with the tested build artifact.
set -eu
host=${1:?usage: deploy.sh root@host [linux-amd64-binary]}
bin=${2:-}
if [ -n "$bin" ]; then
	bin=$(cd "$(dirname "$bin")" && pwd)/$(basename "$bin")
fi
cd "$(dirname "$0")"
if [ -z "$bin" ]; then
	if [ "$(uname -s)/$(uname -m)" = Linux/x86_64 ]; then
		(cd .. && go build -trimpath -o /tmp/aiscast-linux .)
	else
		gover=$(sed -n 's/^toolchain go//p' ../go.mod)
		docker run --rm --platform linux/amd64 -v "$(cd .. && pwd)":/src -w /src -v /tmp:/out \
			"golang:${gover:?no toolchain line in go.mod}-bookworm" go build -buildvcs=false -trimpath -o /out/aiscast-linux .
	fi
	bin=/tmp/aiscast-linux
fi
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
cp "$bin" "$stage/aiscast-linux"
# Finish and validate the local archive before touching the remote staging directory. A tar error in a
# pipeline can otherwise be hidden by a successful ssh and leave the box with a partial bundle.
bundle="$stage/aiscast-deploy.tar.gz"
tar czf "$bundle" apply.sh apt-update.sh env-defaults.sh aiscast-ops.sudoers aiscast.env.example alloy.env.example clickhouse-r2.env.example clickhouse-r2.xml rootfs -C "$stage" aiscast-linux
# The box is silent for most of the converge and GitHub-hosted runners drop idle TCP after
# about four minutes, so keep the session alive from this side.
ssh -o ServerAliveInterval=30 "$host" 'set -eu; stage=$(mktemp -d /tmp/aiscast-deploy.XXXXXX); [ -n "$stage" ]; trap "rm -rf $stage" EXIT; tar xzf - -C "$stage"; flock /var/lock/aiscast-deploy.lock sh "$stage/apply.sh"' <"$bundle"
