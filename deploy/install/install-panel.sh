#!/usr/bin/env bash
# install-panel.sh - install or upgrade the ZenitDeck panel on a standalone Linux VM
# (systemd). Every downloaded artifact is verified before it is installed:
#
#   1. release.pub must match the fingerprint given with --key-fingerprint, which the
#      operator takes from a source independent of the download (docs/INSTALL.md).
#   2. SHA256SUMS must carry a valid Ed25519 signature of that key
#      (openssl pkeyutl -rawin, OpenSSL >= 3.0).
#   3. The panel binary and the deploy bundle must match SHA256SUMS.
#   4. The agent release tarball is verified file by file by "zenitdeck-panel releases
#      import" against the same key.
#
# Usage (as root):
#   install-panel.sh --version v1.4.2 --key-fingerprint sha256:<hex> \
#       --public-url https://deck.example.org [--behind-proxy | --tls-cert F --tls-key F]
#   install-panel.sh --upgrade --version v1.5.0 --key-fingerprint sha256:<hex>
#
# Options:
#   --version V           release tag to install (required)
#   --key-fingerprint FP  sha256:<hex> of the release public key (required)
#   --public-url URL      public https URL (first installation only)
#   --behind-proxy        panel serves HTTP on 127.0.0.1:8080 for a local TLS proxy
#   --tls-cert F --tls-key F   own certificate for the panel (first installation)
#   --base-url URL        download location (default: GitHub release of --version)
#   --from-dir DIR        use already downloaded release assets (offline installation)
#   --upgrade             replace the binary of an existing installation (backup,
#                         migrate, restart, health check)
#   --skip-backup         do not run zenitdeck-panel-backup before an upgrade
#   --no-start            install only, do not migrate/start the service
#
# The database URL is taken from ZENITDECK_DATABASE_URL in the environment of this
# script on the first installation (sudo env ZENITDECK_DATABASE_URL=... install-panel.sh ...)
# so that it never appears in the process list; otherwise edit /etc/zenitdeck/panel.env.
set -euo pipefail
umask 022

readonly REPO_URL="https://github.com/zenit-hosting-de/zenitdeck/releases/download"
readonly BIN=/usr/local/bin/zenitdeck-panel
readonly SBIN=/usr/local/sbin
readonly UNIT_DIR=/etc/systemd/system
readonly CONF_DIR=/etc/zenitdeck
readonly STATE_DIR=/var/lib/zenitdeck
readonly RELEASES_DIR=$STATE_DIR/releases
readonly SVC_USER=zenitdeck

version="" fingerprint="" public_url="" base_url="" from_dir=""
behind_proxy=0 tls_cert="" tls_key="" upgrade=0 skip_backup=0 no_start=0

say() { printf '==> %s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die() {
	printf 'error: %s\n' "$*" >&2
	exit 1
}
usage() {
	sed -n '2,36p' "$0" >&2
	exit 2
}
need_arg() { [ "$#" -ge 2 ] && [ -n "$2" ] || die "$1 needs a value"; }

while [ "$#" -gt 0 ]; do
	case "$1" in
	--version) need_arg "$@"; version=$2; shift 2 ;;
	--key-fingerprint) need_arg "$@"; fingerprint=$2; shift 2 ;;
	--public-url) need_arg "$@"; public_url=$2; shift 2 ;;
	--base-url) need_arg "$@"; base_url=$2; shift 2 ;;
	--from-dir) need_arg "$@"; from_dir=$2; shift 2 ;;
	--tls-cert) need_arg "$@"; tls_cert=$2; shift 2 ;;
	--tls-key) need_arg "$@"; tls_key=$2; shift 2 ;;
	--behind-proxy) behind_proxy=1; shift ;;
	--upgrade) upgrade=1; shift ;;
	--skip-backup) skip_backup=1; shift ;;
	--no-start) no_start=1; shift ;;
	-h | --help) usage ;;
	*) die "unknown option $1 (see --help)" ;;
	esac
done

# ------------------------------------------------------------------ preflight
[ "$(id -u)" -eq 0 ] || die "must run as root"
[ "$(uname -s)" = Linux ] || die "only Linux is supported"
[ -n "$version" ] || die "--version is required"
[[ $version =~ ^v?[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$ ]] || die "invalid version $version"
[[ $fingerprint =~ ^sha256:[0-9a-fA-F]{64}$ ]] || die "--key-fingerprint sha256:<64 hex> is required"
fingerprint=$(printf '%s' "$fingerprint" | tr 'A-F' 'a-f')

case "$(uname -m)" in
x86_64 | amd64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
*) die "unsupported architecture $(uname -m) (amd64 and arm64 are released)" ;;
esac

hint_pkg() {
	# Print the package that provides a missing command; nothing is installed automatically.
	local id=""
	if [ -r /etc/os-release ]; then
		# shellcheck disable=SC1091
		id=$(. /etc/os-release && printf '%s %s' "${ID:-}" "${ID_LIKE:-}")
	fi
	case "$id" in
	*debian* | *ubuntu*) printf 'apt-get install %s' "$1" ;;
	*rhel* | *fedora* | *centos*) printf 'dnf install %s' "$1" ;;
	*arch*) printf 'pacman -S %s' "$1" ;;
	*) printf 'install the package providing %s' "$1" ;;
	esac
}
for cmd in sha256sum openssl systemctl systemd-run tar install runuser getent; do
	command -v "$cmd" >/dev/null 2>&1 || die "$cmd is required ($(hint_pkg "$cmd"))"
done
[ -n "$from_dir" ] || command -v curl >/dev/null 2>&1 || die "curl is required ($(hint_pkg curl)) or use --from-dir"
ossl=$(openssl version | awk '{print $2}')
case "$ossl" in
[0-2].*) die "OpenSSL $ossl cannot verify Ed25519 release signatures; OpenSSL >= 3.0 is required (Debian 12, Ubuntu 22.04, RHEL 9 or newer)" ;;
esac

if [ "$upgrade" -eq 1 ]; then
	[ -x "$BIN" ] && [ -f "$CONF_DIR/panel.json" ] || die "--upgrade needs an existing installation ($BIN, $CONF_DIR/panel.json)"
else
	if [ -f "$CONF_DIR/panel.json" ]; then
		say "existing configuration found, keeping it (use --upgrade to update an installation)"
	else
		[ -n "$public_url" ] || die "--public-url is required for the first installation"
	fi
fi

work=$(mktemp -d /tmp/zenitdeck-install.XXXXXXXX)
# shellcheck disable=SC2329 # invoked by the EXIT trap
cleanup() { rm -rf -- "$work"; }
trap cleanup EXIT

# ------------------------------------------------------------------ download
panel_asset="zenitdeck-panel-linux-$arch"
deploy_asset="zenitdeck-panel-deploy-$version.tar.gz"
agents_asset="zenitdeck-agent-releases-$version.tar.gz"
[ -n "$base_url" ] || base_url="$REPO_URL/$version"
base_url=${base_url%/}

fetch() { # fetch NAME [optional]
	local name=$1 optional=${2:-}
	if [ -n "$from_dir" ]; then
		if [ -f "$from_dir/$name" ]; then
			install -m 0600 "$from_dir/$name" "$work/$name"
			return 0
		fi
	else
		if curl --proto '=https' --tlsv1.2 -fsSL --retry 3 -o "$work/$name" "$base_url/$name"; then
			return 0
		fi
		rm -f -- "$work/$name"
	fi
	[ -n "$optional" ] && return 1
	die "could not obtain $name"
}
case "$base_url" in https://*) ;; *) [ -n "$from_dir" ] || die "--base-url must be https" ;; esac

say "obtaining release $version ($arch)"
for f in release.pub SHA256SUMS SHA256SUMS.sig "$panel_asset" "$deploy_asset"; do
	fetch "$f"
done
have_agents=1
fetch "$agents_asset" optional || have_agents=0

# ------------------------------------------------------------------ verify
got_fp="sha256:$(openssl pkey -pubin -in "$work/release.pub" -outform DER | sha256sum | awk '{print $1}')"
[ "$got_fp" = "$fingerprint" ] || die "release key fingerprint mismatch: got $got_fp, expected $fingerprint"
if ! openssl pkeyutl -verify -pubin -inkey "$work/release.pub" -rawin \
	-in "$work/SHA256SUMS" -sigfile "$work/SHA256SUMS.sig" >/dev/null; then
	die "signature of SHA256SUMS is invalid"
fi
# Check only the entries we install; the names must be listed exactly once.
awk -v a="$panel_asset" -v b="$deploy_asset" '{n=$2; sub(/^\*/, "", n)} n==a || n==b {print $1 "  " n}' \
	"$work/SHA256SUMS" >"$work/sums"
[ "$(wc -l <"$work/sums")" -eq 2 ] || die "SHA256SUMS does not list $panel_asset and $deploy_asset exactly once"
(cd "$work" && sha256sum --check --strict --quiet sums) || die "checksum mismatch"
say "signature and checksums verified (key $fingerprint)"

mkdir "$work/deploy"
tar -xzf "$work/$deploy_asset" -C "$work/deploy" --no-same-owner --no-same-permissions
for f in systemd/zenitdeck-panel.service systemd/zenitdeck-panel-backup.service systemd/zenitdeck-panel-backup.timer \
	install/zenitdeck-panelctl install/zenitdeck-panel-backup install/zenitdeck-panel-restore install/uninstall-panel.sh; do
	[ -f "$work/deploy/$f" ] && [ ! -L "$work/deploy/$f" ] || die "deploy bundle lacks $f"
done

# ------------------------------------------------------------------ user and files
nologin=$(command -v nologin || echo /usr/sbin/nologin)
getent group "$SVC_USER" >/dev/null || groupadd --system "$SVC_USER"
if ! getent passwd "$SVC_USER" >/dev/null; then
	useradd --system --gid "$SVC_USER" --home-dir "$STATE_DIR" --no-create-home --shell "$nologin" \
		--comment "ZenitDeck panel" "$SVC_USER"
	say "created system user $SVC_USER"
fi

same_file() { # same_file A B: identical content (cmp is not installed everywhere)
	[ -f "$1" ] && [ -f "$2" ] && [ "$(sha256sum <"$1")" = "$(sha256sum <"$2")" ]
}
install_file() { # install_file MODE SRC DST: atomic replace, reports changes
	local mode=$1 src=$2 dst=$3
	if same_file "$src" "$dst"; then
		return 0
	fi
	install -m "$mode" -o root -g root "$src" "$dst.new"
	mv -f -- "$dst.new" "$dst"
	say "installed $dst"
}

pg_major_warning() {
	# zenitdeck-panel-backup uses pg_dump, which refuses servers of a newer major
	# version (Debian 12 ships pg_dump 15, the panel needs PostgreSQL >= 16).
	local client
	command -v pg_dump >/dev/null 2>&1 || {
		warn "pg_dump not found: zenitdeck-panel-backup needs the PostgreSQL client of the server's major version (docs/INSTALL.md 3.1)"
		return 0
	}
	client=$(pg_dump --version | awk '{print $3}' | cut -d. -f1)
	case "$client" in '' | *[!0-9]*) return 0 ;; esac
	if [ "$client" -lt 16 ]; then
		warn "pg_dump $client is older than the PostgreSQL >= 16 the panel needs; install postgresql-client-16 or newer (PGDG, docs/INSTALL.md 3.1) or backups will fail"
	fi
}
pg_major_warning

if [ "$upgrade" -eq 1 ] && [ "$skip_backup" -eq 0 ]; then
	say "backup before upgrade"
	"$SBIN/zenitdeck-panel-backup" || die "backup failed; fix it or pass --skip-backup after taking a backup yourself"
fi

was_active=0
systemctl is-active --quiet zenitdeck-panel 2>/dev/null && was_active=1
if [ "$upgrade" -eq 1 ] && ! same_file "$work/$panel_asset" "$BIN"; then
	cp -p -- "$BIN" "$BIN.previous"
	say "previous binary kept as $BIN.previous"
	if [ "$was_active" -eq 1 ]; then
		say "stopping zenitdeck-panel"
		systemctl stop zenitdeck-panel
	fi
fi
install_file 0755 "$work/$panel_asset" "$BIN"
install -d -m 0755 "$SBIN"
install_file 0755 "$work/deploy/install/zenitdeck-panelctl" "$SBIN/zenitdeck-panelctl"
install_file 0755 "$work/deploy/install/zenitdeck-panel-backup" "$SBIN/zenitdeck-panel-backup"
install_file 0755 "$work/deploy/install/zenitdeck-panel-restore" "$SBIN/zenitdeck-panel-restore"
install_file 0755 "$work/deploy/install/uninstall-panel.sh" "$SBIN/zenitdeck-panel-uninstall"
install -d -m 0755 "$UNIT_DIR"
for u in zenitdeck-panel.service zenitdeck-panel-backup.service zenitdeck-panel-backup.timer; do
	install_file 0644 "$work/deploy/systemd/$u" "$UNIT_DIR/$u"
done
if command -v restorecon >/dev/null 2>&1; then
	restorecon -F "$BIN" "$SBIN"/zenitdeck-panel* "$UNIT_DIR"/zenitdeck-panel* >/dev/null 2>&1 || true
fi
systemctl daemon-reload

if [ -n "$tls_cert$tls_key" ]; then
	[ -n "$tls_cert" ] && [ -n "$tls_key" ] || die "--tls-cert and --tls-key must be given together"
	# The panel runs as $SVC_USER and must read both files; a typical root:root 0600
	# privkey.pem would make it crash-loop after the installation.
	for f in "$tls_cert" "$tls_key"; do
		case "$f" in /*) ;; *) die "$f: an absolute path is required" ;; esac
		[ -f "$f" ] || die "$f does not exist"
		if ! runuser -u "$SVC_USER" -- test -r "$f"; then
			die "$f is not readable by the service user $SVC_USER. Copy it with
  install -d -m 0750 -o root -g $SVC_USER $CONF_DIR/tls
  install -m 0640 -o root -g $SVC_USER $f $CONF_DIR/tls/
(certbot: deploy hook, docs/INSTALL.md 5.2) and pass the copied paths"
		fi
	done
fi

if [ ! -f "$CONF_DIR/panel.json" ]; then
	say "generating configuration in $CONF_DIR"
	init_args=(--config "$CONF_DIR/panel.json" init --public-url "$public_url" --group "$SVC_USER" --user "$SVC_USER" --releases-dir "$RELEASES_DIR")
	[ "$behind_proxy" -eq 1 ] && init_args+=(--behind-proxy)
	[ -n "$tls_cert" ] && init_args+=(--tls-cert "$tls_cert" --tls-key "$tls_key")
	# init reads ZENITDECK_DATABASE_URL from the environment (not from argv).
	"$BIN" "${init_args[@]}"
fi

if [ "$have_agents" -eq 1 ]; then
	say "importing the signed agent release"
	chgrp "$SVC_USER" "$work" "$work/$agents_asset"
	chmod 0750 "$work"
	chmod 0640 "$work/$agents_asset"
	runuser -u "$SVC_USER" -- "$BIN" --config "$CONF_DIR/panel.json" releases import \
		--fingerprint "$fingerprint" "$work/$agents_asset"
else
	warn "$agents_asset not available: import it later with zenitdeck-panelctl releases import (install.sh answers 503 until then)"
fi

# ------------------------------------------------------------------ start
if [ "$no_start" -eq 1 ]; then
	say "installed; not started (--no-start)"
	exit 0
fi
if ! grep -Eq '^ZENITDECK_DATABASE_URL=.+' "$CONF_DIR/panel.env" 2>/dev/null; then
	say "installed. Next steps (docs/INSTALL.md):"
	printf '  1. set ZENITDECK_DATABASE_URL in %s\n' "$CONF_DIR/panel.env"
	printf '  2. zenitdeck-panelctl check\n'
	printf '  3. systemctl enable --now zenitdeck-panel zenitdeck-panel-backup.timer\n'
	printf '  4. zenitdeck-panelctl admin create --username <name> --role admin\n'
	exit 0
fi

say "applying database migrations"
if ! "$SBIN/zenitdeck-panelctl" migrate; then
	die "migration failed; the service was not started. Restore the backup before starting $BIN.previous again (docs/INSTALL.md, Update)"
fi
systemctl enable --now zenitdeck-panel.service zenitdeck-panel-backup.timer >/dev/null
systemctl restart zenitdeck-panel.service
say "waiting for the panel to become healthy"
for _ in $(seq 1 30); do
	if runuser -u "$SVC_USER" -- "$BIN" --config "$CONF_DIR/panel.json" healthcheck --timeout 3s >/dev/null 2>&1; then
		say "panel is healthy"
		"$SBIN/zenitdeck-panelctl" check || warn "the preflight reported problems (see above)"
		if [ "$upgrade" -eq 0 ]; then
			printf '\nCreate the first administrator (TOTP is mandatory):\n  zenitdeck-panelctl admin create --username <name> --role admin\n'
		fi
		exit 0
	fi
	sleep 2
done
journalctl -u zenitdeck-panel -n 30 --no-pager >&2 || true
die "the panel did not become healthy within 60 s (journalctl -u zenitdeck-panel)"
