#!/bin/sh
# Gives the settings file $1 the lines this box needs and has no value for. The server listens on loopback and
# pulls no upstream unless told to; this box takes UDP from anywhere, pulls Kystverket and Digitraffic, and
# keeps both archives under the unit's working directory. Where an entitlement feed is configured, paid plans ride out
# an accounts outage of up to 48 hours on the last good feed; elsewhere the setting does nothing. A line is appended, never changed,
# and the file is copied to $1.pre-defaults before the first one.
set -eu
file=$1
for line in UDP_ADDR=:10110 KYSTVERKET=1 DIGITRAFFIC=1 ARCHIVE_DIR=/var/lib/aiscast/archive ACCESS_DIR=/var/lib/aiscast/access ENTITLEMENTS_MAX_STALENESS=48h; do
	key=${line%%=*}
	# As systemd reads the file: blanks around the name and the value are dropped, and a name's last line wins.
	value=$(sed -n "s/^[[:space:]]*${key}[[:space:]]*=[[:space:]]*//p" "$file" | tail -n 1 | sed 's/[[:space:]]*$//')
	case "$value" in
	'' | '""' | "''")
		[ -f "$file.pre-defaults" ] || cp -p "$file" "$file.pre-defaults"
		# On a line of its own even when the file's last line has no newline.
		[ -z "$(tail -c 1 "$file")" ] || echo >>"$file"
		printf '%s\n' "$line" >>"$file"
		echo "added $line to $file" >&2
		;;
	esac
done
