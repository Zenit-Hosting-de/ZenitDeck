#!/usr/bin/env bash
# install-panel.sh - install or update the ZenitDeck panel on a Linux VM (systemd) or
# with Docker Compose. One command for a fresh VM:
#
#   sudo bash install-panel.sh --public-url https://deck.example.org --with-local-db
#
# Without --version the latest published release is installed. Running the same
# command again updates an existing installation (backup, migrate, restart).
#
# Every download is verified before it is used:
#   1. release.pub must match the release key fingerprint: --key-fingerprint, else the
#      fingerprint pinned by an earlier installation, else trust on first use after an
#      explicit confirmation (compare it with the release notes!).
#   2. SHA256SUMS must carry a valid Ed25519 signature of that key (OpenSSL >= 3.0).
#   3. Every downloaded asset must match SHA256SUMS; the agent release tarball is
#      verified again file by file by "zenitdeck-panel releases import".
#
# Options:
#   --public-url URL         public https URL of the panel (first installation)
#   --with-local-db          install PostgreSQL 16 + TimescaleDB on this VM from the
#                            vendor repositories (PGDG, Timescale) and create the
#                            database, its owner zenitdeck (migrations, URL in the
#                            root-only migrate.env) and the runtime role zenitdeck_app
#                            (DML only, panel.env), with random passwords (Debian 12,
#                            Ubuntu 22.04/24.04, RHEL/Rocky/Alma 9). Otherwise the
#                            database URL comes from ZENITDECK_DATABASE_URL (optionally
#                            ZENITDECK_MIGRATION_DATABASE_URL, docs/INSTALL.md 3.3).
#   --caddy                  install Caddy (official repository) as TLS reverse proxy
#                            with an automatic Let's Encrypt certificate
#   --acme-email ADDR        contact address for Let's Encrypt (with --caddy, optional)
#   --behind-proxy           own reverse proxy on this host: panel serves HTTP on
#                            127.0.0.1:8080
#   --tls-cert F --tls-key F own certificate for the panel
#   --version V              release tag to install (default: latest release)
#   --key-fingerprint FP     sha256:<hex> of the release key (from the release notes)
#   --yes-trust-fingerprint  accept the downloaded release key without a prompt (first
#                            installation only; the fingerprint is pinned afterwards)
#   --admin-user NAME        user name of the first administrator (default: prompt)
#   --no-admin               do not create the first administrator
#   --compose                Docker Compose instead of systemd (directory --compose-dir,
#                            default /opt/zenitdeck)
#   --repo OWNER/NAME        GitHub repository (default zenit-hosting-de/zenitdeck)
#   --base-url URL           download assets from this https URL instead of GitHub
#   --from-dir DIR           use already downloaded release assets (offline)
#   --skip-backup            no backup before an update
#   --no-start               install only; do not migrate or start
#   --upgrade                fail unless an installation exists (updates need no flag)
#
# Private GitHub repository: put a token with read access to the repository (classic
# PAT with "repo", or fine-grained with "Contents: read") into GITHUB_TOKEN or
# ZENITDECK_GITHUB_TOKEN, e.g. sudo --preserve-env=GITHUB_TOKEN bash install-panel.sh ...
# Interactive runs ask for it when GitHub answers 404. The token is only used for the
# GitHub API and never stored.
#
# Non-interactive use: --key-fingerprint (or --yes-trust-fingerprint), --no-admin or
# ZENITDECK_ADMIN_PASSWORD in the environment (user name from --admin-user, default admin).
set -euo pipefail
umask 022

readonly BIN=/usr/local/bin/zenitdeck-panel
readonly SBIN=/usr/local/sbin
readonly UNIT_DIR=/etc/systemd/system
readonly CONF_DIR=/etc/zenitdeck
readonly STATE_DIR=/var/lib/zenitdeck
readonly RELEASES_DIR=$STATE_DIR/releases
readonly SVC_USER=zenitdeck
readonly DB_NAME=zenitdeck DB_ROLE=zenitdeck DB_APP_ROLE=zenitdeck_app PG_MAJOR=16
readonly GITHUB_API=${ZENITDECK_GITHUB_API:-https://api.github.com}

# Vendor repository signing keys (primary key fingerprints, as published by the
# vendors). A downloaded key is only installed if it carries exactly this key.
readonly PGDG_APT_FPR=B97B0AFCAA1A47F044F244A07FCC7D46ACCC4CF8
readonly PGDG_RPM_FPR=D4BF08AE67A0B4C7A1DBCCD240BCA2B408B40D20
readonly TIMESCALE_FPR=1005FB68604CE9B8F6879CF759F18EDF47F24417
readonly CADDY_APT_FPR=65760C51EDEA2017CEA2CA15155B6D79CA56EA34
readonly CADDY_COPR_FPR=4A76F92FF6D40440F8FC4F36C52191B1D605147E

repo=${ZENITDECK_REPO:-zenit-hosting-de/zenitdeck}
token=${ZENITDECK_GITHUB_TOKEN:-${GITHUB_TOKEN:-}}
version="" fingerprint="" public_url="" base_url="" from_dir="" acme_email=""
behind_proxy=0 tls_cert="" tls_key="" caddy=0 local_db=0 trust_fp=0
require_existing=0 skip_backup=0 no_start=0 no_admin=0 admin_user=""
compose=0 compose_dir=/opt/zenitdeck

say() { printf '==> %s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die() {
	printf 'error: %s\n' "$*" >&2
	exit 1
}
usage() {
	awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0" >&2
	exit 2
}
need_arg() { [ "$#" -ge 2 ] && [ -n "$2" ] || die "$1 needs a value"; }

while [ "$#" -gt 0 ]; do
	case "$1" in
	--version) need_arg "$@"; version=$2; shift 2 ;;
	--key-fingerprint) need_arg "$@"; fingerprint=$2; shift 2 ;;
	--public-url) need_arg "$@"; public_url=${2%/}; shift 2 ;;
	--base-url) need_arg "$@"; base_url=${2%/}; shift 2 ;;
	--from-dir) need_arg "$@"; from_dir=$2; shift 2 ;;
	--tls-cert) need_arg "$@"; tls_cert=$2; shift 2 ;;
	--tls-key) need_arg "$@"; tls_key=$2; shift 2 ;;
	--acme-email) need_arg "$@"; acme_email=$2; shift 2 ;;
	--admin-user) need_arg "$@"; admin_user=$2; shift 2 ;;
	--repo) need_arg "$@"; repo=$2; shift 2 ;;
	--compose-dir) need_arg "$@"; compose_dir=${2%/}; compose=1; shift 2 ;;
	--behind-proxy) behind_proxy=1; shift ;;
	--caddy) caddy=1; shift ;;
	--with-local-db) local_db=1; shift ;;
	--yes-trust-fingerprint) trust_fp=1; shift ;;
	--compose) compose=1; shift ;;
	--upgrade) require_existing=1; shift ;;
	--skip-backup) skip_backup=1; shift ;;
	--no-start) no_start=1; shift ;;
	--no-admin) no_admin=1; shift ;;
	-h | --help) usage ;;
	*) die "unknown option $1 (see --help)" ;;
	esac
done

# ------------------------------------------------------------------ helpers
# tty_ok: a terminal is available for questions (also when the script itself is
# piped into bash).
tty_ok() { (exec </dev/tty) 2>/dev/null; }
ask() { # ask PROMPT -> answer on stdout
	local answer
	printf '%s' "$1" >/dev/tty
	IFS= read -r answer </dev/tty || true
	printf '%s' "$answer"
}
os_id() {
	# shellcheck disable=SC1091
	[ -r /etc/os-release ] && (. /etc/os-release && printf '%s %s' "${ID:-}" "${ID_LIKE:-}")
}
hint_pkg() { # package manager command that provides a missing tool
	case "$(os_id)" in
	*debian* | *ubuntu*) printf 'apt-get install %s' "$1" ;;
	*rhel* | *fedora* | *centos*) printf 'dnf install %s' "$1" ;;
	*arch*) printf 'pacman -S %s' "$1" ;;
	*) printf 'install the package providing %s' "$1" ;;
	esac
}
pkg_family() {
	if command -v apt-get >/dev/null 2>&1; then
		echo apt
	elif command -v dnf >/dev/null 2>&1; then
		echo dnf
	else
		echo other
	fi
}
pkg_install() { # pkg_install PKG... (vendor or distribution repositories)
	case "$(pkg_family)" in
	apt) DEBIAN_FRONTEND=noninteractive apt-get install -y -q --no-install-recommends "$@" >/dev/null ;;
	dnf) dnf install -y -q "$@" >/dev/null ;;
	*) die "no supported package manager (apt-get, dnf) to install $*" ;;
	esac
}
same_file() { # identical content (cmp is not installed everywhere)
	[ -f "$1" ] && [ -f "$2" ] && [ "$(sha256sum <"$1")" = "$(sha256sum <"$2")" ]
}
install_file() { # install_file MODE SRC DST [OWNER:GROUP]: atomic replace, reports changes
	local mode=$1 src=$2 dst=$3 owner=${4:-root:root}
	if same_file "$src" "$dst"; then
		return 0
	fi
	install -m "$mode" -o "${owner%%:*}" -g "${owner##*:}" "$src" "$dst.new"
	mv -f -- "$dst.new" "$dst"
	say "installed $dst"
}
key_fp() { # sha256 fingerprint of a PEM public key (DER encoding)
	printf 'sha256:%s' "$(openssl pkey -pubin -in "$1" -outform DER | sha256sum | awk '{print $1}')"
}

# ------------------------------------------------------------------ preflight
[ "$(id -u)" -eq 0 ] || die "must run as root (sudo bash $0 ...)"
[ "$(uname -s)" = Linux ] || die "only Linux is supported"
[ -z "$version" ] || [[ $version =~ ^v?[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$ ]] || die "invalid version $version"
if [ -n "$fingerprint" ]; then
	[[ $fingerprint =~ ^sha256:[0-9a-fA-F]{64}$ ]] || die "--key-fingerprint must look like sha256:<64 hex>"
	fingerprint=$(printf '%s' "$fingerprint" | tr 'A-F' 'a-f')
fi
[[ $repo =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]] || die "--repo must look like owner/name"
case "$GITHUB_API" in https://*) ;; *) die "ZENITDECK_GITHUB_API must be an https URL" ;; esac
[ -z "$base_url" ] || [ -n "$from_dir" ] || case "$base_url" in https://*) ;; *) die "--base-url must be https" ;; esac
[ -z "$base_url$from_dir" ] || [ -n "$version" ] || [ -n "$from_dir" ] || die "--base-url needs --version"
[ -z "$from_dir" ] || [ -d "$from_dir" ] || die "--from-dir $from_dir is not a directory"
if [ -n "$tls_cert$tls_key" ]; then
	[ -n "$tls_cert" ] && [ -n "$tls_key" ] || die "--tls-cert and --tls-key must be given together"
fi
[ $((caddy + behind_proxy + (${#tls_cert} > 0))) -le 1 ] || die "choose one of --caddy, --behind-proxy, --tls-cert"

case "$(uname -m)" in
x86_64 | amd64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
*) die "unsupported architecture $(uname -m) (amd64 and arm64 are released)" ;;
esac

required=(sha256sum openssl tar install awk)
if [ "$compose" -eq 1 ]; then
	required+=(docker)
else
	required+=(systemctl systemd-run runuser getent)
fi
for cmd in "${required[@]}"; do
	command -v "$cmd" >/dev/null 2>&1 || die "$cmd is required ($(hint_pkg "$cmd"))"
done
[ -n "$from_dir" ] || command -v curl >/dev/null 2>&1 || die "curl is required ($(hint_pkg curl)) or use --from-dir"
ossl=$(openssl version | awk '{print $2}')
case "$ossl" in
[0-2].*) die "OpenSSL $ossl cannot verify Ed25519 release signatures; OpenSSL >= 3.0 is required (Debian 12, Ubuntu 22.04, RHEL 9 or newer)" ;;
esac
if [ "$compose" -eq 1 ]; then
	docker compose version >/dev/null 2>&1 || die "the Docker Compose plugin is required (docker compose version)"
	[ -z "$tls_cert" ] || die "--compose: put the certificate into $compose_dir/tls and use setup.sh --tls (docs/INSTALL.md)"
	[ "$local_db" -eq 0 ] || die "--compose brings its own TimescaleDB container; --with-local-db is for systemd installations"
fi

# State of an existing installation.
case "$compose_dir" in /*) ;; *) compose_dir=$PWD/$compose_dir ;; esac
if [ "$compose" -eq 1 ]; then
	pin_file=$compose_dir/release-key.fingerprint
	installed=0
	[ -f "$compose_dir/.env" ] && installed=1
else
	pin_file=$CONF_DIR/release-key.fingerprint
	installed=0
	[ -f "$CONF_DIR/panel.json" ] && installed=1
fi
if [ "$installed" -eq 0 ]; then
	[ "$require_existing" -eq 0 ] || die "--upgrade needs an existing installation"
	[ -n "$public_url" ] || die "--public-url https://<name of the panel> is required for the first installation"
else
	say "existing installation found: updating it (configuration and secrets are kept)"
fi
public_host=""
if [ -n "$public_url" ]; then
	[[ $public_url =~ ^https://([A-Za-z0-9.-]+)(:([0-9]{1,5}))?$ ]] ||
		die "--public-url must look like https://deck.example.org (https, no path)"
	public_host=${BASH_REMATCH[1]}
	public_port=${BASH_REMATCH[3]:-443}
fi

# TLS: offer Caddy on a fresh installation when nothing was chosen.
if [ "$installed" -eq 0 ] && [ $((caddy + behind_proxy + ${#tls_cert})) -eq 0 ]; then
	if tty_ok; then
		cat >/dev/tty <<EOF

How should https://$public_host get a trusted TLS certificate?
  1) Install Caddy as reverse proxy with an automatic Let's Encrypt certificate
     (recommended; DNS of $public_host must point here, ports 80 and 443 reachable)
  2) I run my own reverse proxy on this host (panel listens on 127.0.0.1:8080)
  3) Self-signed certificate of the panel's internal CA (tests only)
EOF
		case "$(ask 'Choice [1]: ')" in
		'' | 1) caddy=1 ;;
		2) behind_proxy=1 ;;
		3) ;;
		*) die "invalid choice" ;;
		esac
	else
		warn "no TLS option given: the panel serves a certificate of its internal CA that browsers and curl do not trust (use --caddy, --behind-proxy or --tls-cert)"
	fi
fi
if [ "$caddy" -eq 1 ]; then
	[ -n "$public_host" ] || die "--caddy needs --public-url"
	case "$public_port" in 8080 | 8443) die "--caddy: port $public_port is used by the panel itself; use https://$public_host" ;; esac
	behind_proxy=1
	if [ "$installed" -eq 1 ] && [ "$compose" -eq 0 ] &&
		! grep -Eq '"insecure"[[:space:]]*:[[:space:]]*true' "$CONF_DIR/panel.json"; then
		die "--caddy needs the panel in reverse proxy mode, but $CONF_DIR/panel.json serves TLS itself (docs/INSTALL.md 5.1: http.listen 127.0.0.1:8080, http.insecure true)"
	fi
fi

work=$(mktemp -d /tmp/zenitdeck-install.XXXXXXXX)
import_dir=""
# shellcheck disable=SC2329 # invoked by the EXIT trap
cleanup() {
	local rc=$?
	[ -z "$import_dir" ] || rm -rf -- "$import_dir" || true
	rm -rf -- "$work" || true
	return "$rc"
}
trap cleanup EXIT

# ------------------------------------------------------------------ release lookup
curl_https=(curl --proto '=https' --proto-redir '=https' --tlsv1.2 -sSL --retry 3 --connect-timeout 20)
write_auth() {
	# The token goes to curl in a file (-H @file), never on a command line.
	(umask 077 && printf 'Authorization: Bearer %s\n' "$token" >"$work/auth.hdr")
}
gh_api() { # gh_api PATH OUT -> prints the HTTP status
	local args=("${curl_https[@]}" -o "$2" -w '%{http_code}' -H 'Accept: application/vnd.github+json'
		-H 'X-GitHub-Api-Version: 2022-11-28')
	[ -n "$token" ] && args+=(-H "@$work/auth.hdr")
	(umask 077 && "${args[@]}" "$GITHUB_API/repos/$repo$1") || true
}
resolve_release() {
	local path=/releases/latest code
	[ -n "$version" ] && path=/releases/tags/$version
	[ -n "$token" ] && write_auth
	code=$(gh_api "$path" "$work/release.json")
	if [ "$code" = 404 ] && [ -z "$token" ] && tty_ok; then
		printf '\nGitHub answered 404 for %s: the repository is private or has no release yet.\n' "$repo" >/dev/tty
		printf 'GitHub token with read access (input hidden, empty to abort): ' >/dev/tty
		IFS= read -rs token </dev/tty || true
		printf '\n' >/dev/tty
		[ -n "$token" ] || die "no token given"
		write_auth
		code=$(gh_api "$path" "$work/release.json")
	fi
	case "$code" in
	200) ;;
	401) die "GitHub rejected the token (401): check GITHUB_TOKEN/ZENITDECK_GITHUB_TOKEN" ;;
	403 | 429) die "GitHub API refused the request ($code, rate limit or missing permission); set GITHUB_TOKEN or retry later" ;;
	404)
		if [ -n "$version" ]; then
			die "release $version not found in $repo (private repository? set GITHUB_TOKEN with read access)"
		fi
		die "no published release found in $repo (private repository? set GITHUB_TOKEN with read access; docs/RELEASES.md: Release erstellen)"
		;;
	*) die "GitHub API request failed (HTTP ${code:-none}) for $GITHUB_API/repos/$repo$path" ;;
	esac
	local tag
	tag=$(grep -oE '"tag_name"[[:space:]]*:[[:space:]]*"[^"]*"' "$work/release.json" | head -n 1 | sed -E 's/.*"([^"]*)"$/\1/')
	[[ $tag =~ ^v?[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$ ]] || die "unexpected tag name '$tag' from GitHub"
	[ -z "$version" ] || [ "$tag" = "$version" ] || die "GitHub returned release $tag instead of $version"
	version=$tag
	# Asset list "<id> <name>" in document order: each asset object starts with its API
	# url (.../releases/assets/<id>) followed by its name.
	(
		umask 077
		grep -oE '"(url|name)"[[:space:]]*:[[:space:]]*"[^"]*"' "$work/release.json" |
			awk '{ v = $0; sub(/^"[a-z]+"[[:space:]]*:[[:space:]]*"/, "", v); sub(/"$/, "", v) }
				/^"url"/ { id = ""; if (v ~ /\/releases\/assets\/[0-9]+$/) { id = v; sub(/.*\//, "", id) } next }
				/^"name"/ && id != "" { print id, v; id = "" }' >"$work/assets.lst"
	)
}
if [ -n "$from_dir" ]; then
	if [ -z "$version" ]; then
		# Version from the deploy bundle in the directory.
		set -- "$from_dir"/zenitdeck-panel-deploy-*.tar.gz
		[ "$#" -eq 1 ] && [ -f "$1" ] || die "--from-dir: exactly one zenitdeck-panel-deploy-<version>.tar.gz expected (or pass --version)"
		version=${1##*/zenitdeck-panel-deploy-}
		version=${version%.tar.gz}
		[[ $version =~ ^v?[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$ ]] || die "invalid version in $1"
	fi
elif [ -z "$base_url" ]; then
	say "looking up ${version:-the latest release} of $repo"
	resolve_release
fi

fetch() { # fetch NAME [optional]
	local name=$1 optional=${2:-} id
	if [ -n "$from_dir" ]; then
		if [ -f "$from_dir/$name" ]; then
			install -m 0600 "$from_dir/$name" "$work/$name"
			return 0
		fi
	elif [ -n "$base_url" ]; then
		(umask 077 && "${curl_https[@]}" -f -o "$work/$name" "$base_url/$name") 2>/dev/null && return 0
	else
		id=$(awk -v n="$name" '$2 == n { print $1; exit }' "$work/assets.lst")
		if [ -n "$id" ]; then
			if [ -n "$token" ]; then
				# Private repositories: API asset endpoint; curl drops the Authorization
				# header on the redirect to the storage host.
				(umask 077 && "${curl_https[@]}" -f -o "$work/$name" -H "@$work/auth.hdr" -H 'Accept: application/octet-stream' \
					"$GITHUB_API/repos/$repo/releases/assets/$id") && return 0
			else
				(umask 077 && "${curl_https[@]}" -f -o "$work/$name" "https://github.com/$repo/releases/download/$version/$name") && return 0
			fi
		fi
	fi
	rm -f -- "$work/$name"
	[ -n "$optional" ] && return 1
	die "could not obtain $name of release $version"
}

# ------------------------------------------------------------------ download + verify
panel_asset="zenitdeck-panel-linux-$arch"
deploy_asset="zenitdeck-panel-deploy-$version.tar.gz"
agents_asset="zenitdeck-agent-releases-$version.tar.gz"
image_asset="zenitdeck-panel-image.txt"

say "obtaining release $version ($arch)"
assets=(release.pub SHA256SUMS SHA256SUMS.sig "$deploy_asset")
[ "$compose" -eq 1 ] || assets+=("$panel_asset")
for f in "${assets[@]}"; do
	fetch "$f"
done
checked=("$deploy_asset")
[ "$compose" -eq 1 ] || checked+=("$panel_asset")
have_agents=0
if fetch "$agents_asset" optional; then
	have_agents=1
	checked+=("$agents_asset")
fi
have_image=0
if [ "$compose" -eq 1 ] && fetch "$image_asset" optional; then
	have_image=1
	checked+=("$image_asset")
fi

got_fp=$(key_fp "$work/release.pub")
pinned=""
if [ -f "$pin_file" ]; then
	pinned=$(tr -d '[:space:]' <"$pin_file")
elif [ "$compose" -eq 0 ] && [ -f "$RELEASES_DIR/release.pub" ]; then
	pinned=$(key_fp "$RELEASES_DIR/release.pub")
fi
if [ -n "$fingerprint" ]; then
	[ "$got_fp" = "$fingerprint" ] || die "release key fingerprint mismatch: downloaded $got_fp, expected $fingerprint. Do not continue."
	[ -z "$pinned" ] || [ "$pinned" = "$fingerprint" ] ||
		die "--key-fingerprint differs from the pinned release key $pinned ($pin_file). After a deliberate key rotation remove that file and import the agent release with --rotate-key (docs/INSTALL-AGENT.md 3.4)."
elif [ -n "$pinned" ]; then
	[ "$got_fp" = "$pinned" ] ||
		die "the release key changed: downloaded $got_fp, pinned $pinned ($pin_file). Do not continue unless the key was rotated deliberately (docs/INSTALL-AGENT.md 3.4)."
elif [ "$trust_fp" -eq 1 ]; then
	warn "trusting release key $got_fp without confirmation (--yes-trust-fingerprint)"
elif tty_ok; then
	cat >/dev/tty <<EOF

  ================================================================================
   FIRST INSTALLATION: confirm the release signing key
  ================================================================================
  Release $version is signed with the key

      $got_fp

  Compare this fingerprint with the release notes of $version on GitHub (or another
  source you trust, NOT this download). It is pinned in $pin_file
  and every later update must be signed with the same key.

EOF
	[ "$(ask "  Type 'yes' if the fingerprint matches: ")" = yes ] || die "aborted: release key not confirmed"
else
	die "no terminal to confirm the release key $got_fp: compare it with the release notes and pass --key-fingerprint $got_fp (or --yes-trust-fingerprint)"
fi
fingerprint=$got_fp

if ! openssl pkeyutl -verify -pubin -inkey "$work/release.pub" -rawin \
	-in "$work/SHA256SUMS" -sigfile "$work/SHA256SUMS.sig" >/dev/null; then
	die "signature of SHA256SUMS is invalid"
fi
# Check only the entries we use; each name must be listed exactly once.
(umask 077 && : >"$work/sums")
for f in "${checked[@]}"; do
	(umask 077 && awk -v a="$f" '{ n = $2; sub(/^\*/, "", n) } n == a { print $1 "  " n }' "$work/SHA256SUMS" >"$work/sum1")
	[ "$(wc -l <"$work/sum1")" -eq 1 ] || die "SHA256SUMS does not list $f exactly once"
	cat "$work/sum1" >>"$work/sums"
done
(cd "$work" && sha256sum --check --strict --quiet sums) || die "checksum mismatch"
say "signature and checksums verified (release key $fingerprint)"

mkdir "$work/deploy"
tar -xzf "$work/$deploy_asset" -C "$work/deploy" --no-same-owner --no-same-permissions
bundle_files=(install/install-panel.sh compose/compose.yaml compose/setup.sh)
[ "$compose" -eq 1 ] || bundle_files+=(systemd/zenitdeck-panel.service systemd/zenitdeck-panel-backup.service
	systemd/zenitdeck-panel-backup.timer install/zenitdeck-panelctl install/zenitdeck-panel-backup
	install/zenitdeck-panel-restore install/uninstall-panel.sh)
for f in "${bundle_files[@]}"; do
	[ -f "$work/deploy/$f" ] && [ ! -L "$work/deploy/$f" ] || die "deploy bundle lacks $f"
done

write_pin() { # write_pin DIR: remember the confirmed release key for later updates
	if [ "$(cat "$pin_file" 2>/dev/null || true)" != "$fingerprint" ]; then
		[ -d "$1" ] || install -d -m 0755 "$1"
		printf '%s\n' "$fingerprint" >"$pin_file.new"
		chmod 0644 "$pin_file.new"
		mv -f -- "$pin_file.new" "$pin_file"
		say "pinned release key $fingerprint in $pin_file"
	fi
}

# ------------------------------------------------------------------ vendor repositories
gnupg_home=""
check_key() { # check_key FILE FPR: FILE must contain exactly the primary key FPR
	command -v gpg >/dev/null 2>&1 || pkg_install gnupg
	if [ -z "$gnupg_home" ]; then
		gnupg_home=$work/gnupg
		install -d -m 0700 "$gnupg_home"
	fi
	local primaries
	primaries=$(GNUPGHOME="$gnupg_home" gpg --batch --with-colons --show-keys "$1" 2>/dev/null |
		awk -F: '$1 == "pub" { want = 1; next } $1 == "fpr" && want { print $10; want = 0 }')
	[ "$primaries" = "$2" ] || die "signing key from $3 has fingerprint '${primaries//$'\n'/ }', expected $2; not installing it"
}
fetch_key() { # fetch_key URL FPR NAME -> verified key file in $work/NAME.asc
	(umask 077 && "${curl_https[@]}" -f -o "$work/$3.asc" "$1") || die "could not download signing key $1"
	check_key "$work/$3.asc" "$2" "$1"
}
apt_source_exists() { # an apt source for this host is already configured (other than ours)
	grep -rlsE "$1" /etc/apt/sources.list /etc/apt/sources.list.d/ 2>/dev/null | grep -qv "/zenitdeck-$2\."
}
apt_add_repo() { # apt_add_repo NAME KEY_URL FPR "deb-line-without-signed-by" HOST_REGEX
	local name=$1 keyring=/usr/share/keyrings/zenitdeck-$1.gpg list=/etc/apt/sources.list.d/zenitdeck-$1.list
	if apt_source_exists "$5" "$name"; then
		say "apt repository for $name already configured, using it"
		return 0
	fi
	fetch_key "$2" "$3" "$name"
	(umask 077 && GNUPGHOME="$gnupg_home" gpg --batch --yes --dearmor -o "$work/$name.gpg" "$work/$name.asc")
	install_file 0644 "$work/$name.gpg" "$keyring"
	(umask 077 && printf 'deb [signed-by=%s] %s\n' "$keyring" "$4" >"$work/$name.list")
	install_file 0644 "$work/$name.list" "$list"
}
dnf_add_repo() { # dnf_add_repo NAME KEY_URL FPR REPO_BODY (without gpgkey)
	local name=$1 keyfile=/etc/pki/rpm-gpg/ZENITDECK-$1 repofile=/etc/yum.repos.d/zenitdeck-$1.repo
	fetch_key "$2" "$3" "$name"
	install -d -m 0755 /etc/pki/rpm-gpg
	install_file 0644 "$work/$name.asc" "$keyfile"
	rpm --import "$keyfile"
	(umask 077 && printf '%s\ngpgkey=file://%s\n' "$4" "$keyfile" >"$work/$name.repo")
	install_file 0644 "$work/$name.repo" "$repofile"
}
os_release() { # os_release VAR
	# shellcheck disable=SC1091
	(. /etc/os-release && printf '%s' "${!1:-}")
}
apt_updated=0
apt_update() {
	[ "$apt_updated" -eq 0 ] || return 0
	DEBIAN_FRONTEND=noninteractive apt-get update -q >/dev/null || die "apt-get update failed"
	apt_updated=1
}

# ------------------------------------------------------------------ local PostgreSQL
pg_bin="" pg_port=5432
psql_su() { # psql_su ARGS...: psql as the postgres superuser over the local socket
	(cd / && runuser -u postgres -- "$pg_bin/psql" -X -q -v ON_ERROR_STOP=1 -p "$pg_port" "$@")
}
set_role_password() { # set_role_password ROLE PASSWORD: create the login role or set its password
	local verb=CREATE
	[ "$(psql_su -d postgres -Atc "SELECT 1 FROM pg_roles WHERE rolname = '$1'")" = 1 ] && verb=ALTER
	printf "%s ROLE %s LOGIN PASSWORD '%s';\n" "$verb" "$1" "$2" | psql_su -d postgres -f - >/dev/null
}
setup_local_db() {
	[ -r /etc/os-release ] || die "--with-local-db: /etc/os-release missing"
	local id ver codename like
	id=$(os_release ID) ver=$(os_release VERSION_ID) codename=$(os_release VERSION_CODENAME) like=$(os_release ID_LIKE)
	say "setting up PostgreSQL $PG_MAJOR + TimescaleDB (vendor repositories)"
	case "$id:$ver" in
	debian:12 | ubuntu:22.04 | ubuntu:24.04)
		apt_update
		pkg_install ca-certificates curl gnupg
		apt_add_repo pgdg https://www.postgresql.org/media/keys/ACCC4CF8.asc "$PGDG_APT_FPR" \
			"https://apt.postgresql.org/pub/repos/apt $codename-pgdg main" 'apt\.postgresql\.org'
		apt_add_repo timescaledb https://packagecloud.io/timescale/timescaledb/gpgkey "$TIMESCALE_FPR" \
			"https://packagecloud.io/timescale/timescaledb/$id/ $codename main" 'packagecloud\.io/timescale'
		apt_updated=0
		apt_update
		pkg_install "postgresql-$PG_MAJOR" "postgresql-client-$PG_MAJOR" "timescaledb-2-postgresql-$PG_MAJOR"
		pg_bin=/usr/lib/postgresql/$PG_MAJOR/bin
		if ! pg_lsclusters --no-header 2>/dev/null | awk -v m="$PG_MAJOR" '$1 == m && $2 == "main" { f = 1 } END { exit !f }'; then
			pg_createcluster "$PG_MAJOR" main >/dev/null
		fi
		pg_port=$(pg_lsclusters --no-header | awk -v m="$PG_MAJOR" '$1 == m && $2 == "main" { print $3 }')
		pg_unit=postgresql@$PG_MAJOR-main
		systemctl enable --now postgresql >/dev/null 2>&1 || true
		systemctl start "$pg_unit" || die "could not start $pg_unit (journalctl -u $pg_unit)"
		;;
	*:9 | *:9.*)
		case "$id $like" in *rhel* | *centos* | *fedora*) ;; *) die "--with-local-db: unsupported distribution $id $ver" ;; esac
		[ "$id" != fedora ] || die "--with-local-db: Fedora is not supported (Debian 12, Ubuntu 22.04/24.04, RHEL 9 family)"
		local barch
		barch=$(uname -m)
		dnf_add_repo pgdg https://download.postgresql.org/pub/repos/yum/keys/PGDG-RPM-GPG-KEY-RHEL "$PGDG_RPM_FPR" \
			"[zenitdeck-pgdg$PG_MAJOR]
name=PostgreSQL $PG_MAJOR for RHEL 9 ($barch, PGDG)
baseurl=https://download.postgresql.org/pub/repos/yum/$PG_MAJOR/redhat/rhel-9-$barch
enabled=1
gpgcheck=1
repo_gpgcheck=1"
		dnf_add_repo timescaledb https://packagecloud.io/timescale/timescaledb/gpgkey "$TIMESCALE_FPR" \
			"[zenitdeck-timescaledb]
name=TimescaleDB (packagecloud)
baseurl=https://packagecloud.io/timescale/timescaledb/el/9/$barch
enabled=1
gpgcheck=0
repo_gpgcheck=1"
		# The distribution's postgresql module would hide the PGDG packages.
		dnf -qy module disable postgresql >/dev/null 2>&1 || true
		pkg_install "postgresql$PG_MAJOR-server" "postgresql$PG_MAJOR" "timescaledb-2-postgresql-$PG_MAJOR"
		pg_bin=/usr/pgsql-$PG_MAJOR/bin
		pg_unit=postgresql-$PG_MAJOR
		if [ ! -f "/var/lib/pgsql/$PG_MAJOR/data/PG_VERSION" ]; then
			PGSETUP_INITDB_OPTIONS="--auth-local=peer --auth-host=scram-sha-256 --encoding=UTF8 --locale=C.UTF-8" \
				"$pg_bin/postgresql-$PG_MAJOR-setup" initdb >/dev/null
		fi
		systemctl enable --now "$pg_unit" >/dev/null 2>&1 || die "could not start $pg_unit (journalctl -u $pg_unit)"
		;;
	*) die "--with-local-db supports Debian 12, Ubuntu 22.04/24.04 and RHEL/Rocky/Alma 9 (found $id $ver); set up PostgreSQL yourself (docs/INSTALL.md 3)" ;;
	esac
	[[ $pg_port =~ ^[0-9]+$ ]] || die "could not determine the PostgreSQL port"
	for _ in $(seq 1 30); do
		psql_su -d postgres -c 'SELECT 1' >/dev/null 2>&1 && break
		sleep 1
	done
	psql_su -d postgres -c 'SELECT 1' >/dev/null || die "PostgreSQL $PG_MAJOR does not answer on port $pg_port"

	# TimescaleDB must be preloaded; keep libraries configured by someone else.
	local preload
	preload=$(psql_su -d postgres -Atc 'SHOW shared_preload_libraries')
	case ",${preload// /}," in
	*,timescaledb,*) ;;
	*)
		psql_su -d postgres -c "ALTER SYSTEM SET shared_preload_libraries = '${preload:+$preload,}timescaledb'"
		say "restarting PostgreSQL to load TimescaleDB"
		systemctl restart "$pg_unit"
		for _ in $(seq 1 30); do
			psql_su -d postgres -c 'SELECT 1' >/dev/null 2>&1 && break
			sleep 1
		done
		# No usage telemetry to Timescale (the setting only exists in builds with telemetry).
		if [ "$(psql_su -d postgres -Atc "SELECT 1 FROM pg_settings WHERE name = 'timescaledb.telemetry_level'")" = 1 ]; then
			psql_su -d postgres -c "ALTER SYSTEM SET timescaledb.telemetry_level = 'off'" -c 'SELECT pg_reload_conf()' >/dev/null ||
				warn "could not disable TimescaleDB telemetry"
		fi
		;;
	esac

	local env_has_url=0 two_roles=0
	grep -Eq '^ZENITDECK_DATABASE_URL=.+' "$CONF_DIR/panel.env" 2>/dev/null && env_has_url=1
	if [ "$env_has_url" -eq 0 ]; then
		# Two roles (docs/INSTALL.md 3.3): $DB_ROLE owns the database and applies the
		# migrations (migrate.env, root only), $DB_APP_ROLE is the panel's runtime role
		# with DML privileges only (granted by "zenitdeck-panel migrate").
		# New random passwords; the statements go through stdin, not the process list.
		local pw app_pw
		pw=$(openssl rand -hex 24)
		app_pw=$(openssl rand -hex 24)
		set_role_password "$DB_ROLE" "$pw"
		set_role_password "$DB_APP_ROLE" "$app_pw"
		mig_url="postgres://$DB_ROLE:$pw@127.0.0.1:$pg_port/$DB_NAME?sslmode=disable"
		mig_new=1
		db_url="postgres://$DB_APP_ROLE:$app_pw@127.0.0.1:$pg_port/$DB_NAME?sslmode=disable"
		two_roles=1
	elif [ "$(psql_su -d postgres -Atc "SELECT 1 FROM pg_roles WHERE rolname = '$DB_ROLE'")" != 1 ]; then
		warn "$CONF_DIR/panel.env already names a database; the local role $DB_ROLE was not created"
		return 0
	fi
	if [ "$(psql_su -d postgres -Atc "SELECT 1 FROM pg_database WHERE datname = '$DB_NAME'")" != 1 ]; then
		psql_su -d postgres -c "CREATE DATABASE $DB_NAME OWNER $DB_ROLE ENCODING 'UTF8' LOCALE 'C.UTF-8' TEMPLATE template0"
		say "created database $DB_NAME"
	fi
	if [ "$two_roles" -eq 1 ]; then
		# Only the two panel roles may connect; the runtime role cannot create schemas
		# or temporary tables.
		psql_su -d postgres -c "REVOKE ALL ON DATABASE $DB_NAME FROM PUBLIC" \
			-c "GRANT CONNECT ON DATABASE $DB_NAME TO $DB_APP_ROLE" >/dev/null
		psql_su -d postgres -c "ALTER ROLE $DB_APP_ROLE NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS" >/dev/null
	fi
	# Before the panel's first migration: the migrations decide once between
	# hypertables and plain tables.
	psql_su -d "$DB_NAME" -c 'CREATE EXTENSION IF NOT EXISTS timescaledb' 2>&1 | grep -v 'already exists' || true
	[ "$(psql_su -d "$DB_NAME" -Atc "SELECT 1 FROM pg_extension WHERE extname = 'timescaledb'")" = 1 ] ||
		die "TimescaleDB extension could not be created in $DB_NAME"
	say "PostgreSQL $PG_MAJOR with TimescaleDB ready (127.0.0.1:$pg_port, database $DB_NAME)"
}

set_migration_env() { # write ZENITDECK_MIGRATION_DATABASE_URL into migrate.env (root only)
	local f=$CONF_DIR/migrate.env
	# Written straight to $f.new with umask 077 inside the subshell (so the redirect
	# itself creates mode 0600): no copy of the owner's password in $work and no
	# world-readable window before chmod.
	rm -f -- "$f.new"
	if ! (
		umask 077
		{
			printf '# ZenitDeck schema owner, written by install-panel.sh. Mode 0600 root:root.\n'
			printf '# Only "zenitdeck-panelctl migrate|check" (read as root, the panel binary then\n'
			printf '# switches to the panel user) and the backup read it; the panel service runs with\n'
			printf '# ZENITDECK_DATABASE_URL (panel.env), a role with DML privileges only.\n'
			printf 'ZENITDECK_MIGRATION_DATABASE_URL=%s\n' "$mig_url"
		} >"$f.new"
	) || ! chown root:root "$f.new" || ! chmod 0600 "$f.new" || ! mv -f -- "$f.new" "$f"; then
		rm -f -- "$f.new"
		return 1
	fi
	say "migration role URL written to $f"
}
set_env_url() { # write ZENITDECK_DATABASE_URL into an existing panel.env that lacks it
	local f=$CONF_DIR/panel.env
	rm -f -- "$f.new"
	if ! (
		umask 077
		{
			rc=0
			grep -v '^ZENITDECK_DATABASE_URL=' "$f" || rc=$?
			[ "$rc" -le 1 ] || return 1
			printf 'ZENITDECK_DATABASE_URL=%s\n' "$db_url"
		} >"$f.new"
	) || ! chown root:"$SVC_USER" "$f.new" || ! chmod 0640 "$f.new" || ! mv -f -- "$f.new" "$f"; then
		rm -f -- "$f.new"
		return 1
	fi
	say "database URL written to $f"
}

# ------------------------------------------------------------------ Caddy
caddy_default_or_ours() { # the Caddyfile may be replaced
	[ ! -s /etc/caddy/Caddyfile ] || grep -q 'zenitdeck install-panel.sh' /etc/caddy/Caddyfile ||
		grep -q '/usr/share/caddy' /etc/caddy/Caddyfile
}
setup_caddy() {
	say "setting up Caddy (TLS with Let's Encrypt for $public_host)"
	if ! command -v caddy >/dev/null 2>&1; then
		case "$(pkg_family)" in
		apt)
			apt_update
			pkg_install ca-certificates curl gnupg
			apt_add_repo caddy https://dl.cloudsmith.io/public/caddy/stable/gpg.key "$CADDY_APT_FPR" \
				"https://dl.cloudsmith.io/public/caddy/stable/deb/debian any-version main" 'dl\.cloudsmith\.io/public/caddy'
			apt_updated=0
			apt_update
			;;
		dnf)
			local rel
			rel=$(rpm -E '%{rhel}')
			[[ $rel =~ ^[0-9]+$ ]] || die "--caddy: only RHEL-family dnf systems are supported"
			dnf_add_repo caddy https://download.copr.fedorainfracloud.org/results/@caddy/caddy/pubkey.gpg "$CADDY_COPR_FPR" \
				"[zenitdeck-caddy]
name=Caddy (COPR @caddy/caddy)
baseurl=https://download.copr.fedorainfracloud.org/results/@caddy/caddy/epel-$rel-\$basearch/
enabled=1
gpgcheck=1
repo_gpgcheck=0"
			;;
		*) die "--caddy: no supported package manager" ;;
		esac
		pkg_install caddy
	fi
	caddy_default_or_ours || die "/etc/caddy/Caddyfile was changed by someone else; add the site from docs/INSTALL.md 5.1 yourself and use --behind-proxy"
	local site=$public_host
	[ "$public_port" = 443 ] || site=$public_host:$public_port
	(
		umask 077
		{
			printf '# Managed by zenitdeck install-panel.sh (--caddy); rewritten on updates.\n'
			printf '# Remove this line to manage the file yourself.\n'
			[ -z "$acme_email" ] || printf '{\n\temail %s\n}\n\n' "$acme_email"
			cat <<EOF
$site {
	request_body {
		max_size 16MB
	}
	# Panel on loopback (http.insecure, behind-proxy mode). Port 8443 (agents)
	# stays directly at the panel: TCP passthrough only, never terminated here.
	reverse_proxy 127.0.0.1:8080 {
		flush_interval -1
		transport http {
			read_timeout 1h
			write_timeout 1h
		}
	}
}
EOF
		} >"$work/Caddyfile"
	)
	caddy validate --adapter caddyfile --config "$work/Caddyfile" >/dev/null 2>&1 ||
		die "the generated Caddyfile is invalid: $(caddy validate --adapter caddyfile --config "$work/Caddyfile" 2>&1 | tail -n 1)"
	install -d -m 0755 /etc/caddy
	if ! same_file "$work/Caddyfile" /etc/caddy/Caddyfile; then
		install_file 0644 "$work/Caddyfile" /etc/caddy/Caddyfile
		systemctl enable caddy >/dev/null 2>&1 || true
		systemctl restart caddy
	else
		systemctl enable --now caddy >/dev/null 2>&1 || true
	fi
}

open_firewall() { # open_firewall PORT... (only firewalld/ufw when active)
	local p
	if command -v firewall-cmd >/dev/null 2>&1 && firewall-cmd --state >/dev/null 2>&1; then
		for p in "$@"; do firewall-cmd -q --permanent --add-port="$p/tcp" || true; done
		firewall-cmd -q --reload || true
		say "firewalld: opened $* (tcp)"
	elif command -v ufw >/dev/null 2>&1 && ufw status 2>/dev/null | grep -q '^Status: active'; then
		for p in "$@"; do ufw allow "$p/tcp" >/dev/null || true; done
		say "ufw: opened $* (tcp)"
	fi
}

# ------------------------------------------------------------------ first administrator
admin_pending=$CONF_DIR/.admin-pending
create_admin() { # create_admin CMD...: runs CMD --username U --role admin
	local u=$admin_user tries
	if [ -z "$u" ]; then
		if [ -n "${ZENITDECK_ADMIN_PASSWORD:-}" ] && ! tty_ok; then
			u="admin" # unattended: password given, no --admin-user
		else
			tty_ok || {
				warn "no terminal: create the first administrator later (docs/INSTALL.md 7)"
				return 1
			}
			u=$(ask $'\nUser name of the first administrator [admin]: ')
			u=${u:-admin}
		fi
	fi
	[[ $u =~ ^[A-Za-z0-9][A-Za-z0-9._@-]{0,63}$ ]] || die "invalid user name $u"
	printf '\nCreating administrator %s. Add the TOTP secret shown below to an authenticator\napp right away (TOTP is mandatory, it is shown only once).\n' "$u"
	for tries in 1 2 3; do
		if [ -n "${ZENITDECK_ADMIN_PASSWORD:-}" ]; then
			ZENITDECK_ADMIN_PASSWORD="$ZENITDECK_ADMIN_PASSWORD" "$@" --username "$u" --role admin && return 0
			return 1
		fi
		"$@" --username "$u" --role admin </dev/tty >/dev/tty 2>&1 && return 0
		[ "$tries" -lt 3 ] && warn "creating the administrator failed, try again"
	done
	return 1
}

summary() { # summary [PANEL_JSON]
	local cfg=${1:-$CONF_DIR/panel.json} url=${public_url:-} agent_ep
	[ -n "$url" ] || url=$(sed -n 's/.*"public_url"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$cfg" 2>/dev/null | head -n 1)
	agent_ep=$(sed -n 's/.*"endpoint"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$cfg" 2>/dev/null | head -n 1)
	[ -n "$agent_ep" ] || agent_ep="${public_host:-<panel host>}:8443"
	# Reverse proxy mode of an existing installation (flags are not repeated on updates).
	grep -Eq '"insecure"[[:space:]]*:[[:space:]]*true' "$cfg" 2>/dev/null && behind_proxy=1
	printf '\n================================================================================\n'
	printf ' ZenitDeck panel %s is running\n' "$version"
	printf '================================================================================\n'
	printf '  Web UI:            %s\n' "${url:-see public_url in the configuration}"
	printf '  Agent gateway:     %s (TCP passthrough, reachable for all servers)\n' "$agent_ep"
	printf '  Release key:       %s (pinned in %s)\n' "$fingerprint" "$pin_file"
	if [ "$compose" -eq 1 ]; then
		printf '  Directory:         %s (compose.yaml, panel.json, .env)\n' "$compose_dir"
		printf '  Secrets:           %s/secrets/ (master_key, db_password), %s/panel.env\n' "$compose_dir" "$compose_dir"
		printf '  Backups:           %s/backups (before updates); daily: docs/INSTALL.md 10.4\n' "$compose_dir"
		printf '  Logs:              cd %s && docker compose logs -f panel\n' "$compose_dir"
	else
		printf '  Configuration:     %s\n' "$cfg"
		printf '  Secrets:           %s/panel.env (database URL), %s/master.key\n' "$CONF_DIR" "$CONF_DIR"
		[ ! -f "$CONF_DIR/migrate.env" ] ||
			printf '  Schema owner:      %s/migrate.env (root only; the panel runs with a DML-only role)\n' "$CONF_DIR"
		printf '  Backups:           /var/backups/zenitdeck (daily, zenitdeck-panel-backup.timer)\n'
		printf '  Logs:              journalctl -u zenitdeck-panel\n'
	fi
	printf '\nNext steps:\n'
	if [ "$compose" -eq 1 ]; then
		printf '  1. Copy %s/secrets/master_key to an offline place NOW (separate from backups).\n' "$compose_dir"
	else
		printf '  1. Copy %s/master.key to an offline place NOW (separate from backups).\n' "$CONF_DIR"
	fi
	if [ "$caddy" -eq 1 ]; then
		printf '  2. TLS: Caddy requests the certificate for %s (DNS and ports 80/443 must reach\n     this host; journalctl -u caddy). Port 8443 must be open for the agents.\n' "$public_host"
	elif [ "$behind_proxy" -eq 1 ]; then
		printf '  2. TLS: point your reverse proxy at 127.0.0.1:8080 (docs/INSTALL.md 5.1); open 8443.\n'
	elif [ -z "$tls_cert" ] && [ "$installed" -eq 0 ]; then
		printf '  2. TLS: the panel uses its internal CA (tests only). Production: rerun with --caddy\n     or see docs/INSTALL.md 5. Open 8080 and 8443.\n'
	else
		printf '  2. Open ports 8080 (UI) and 8443 (agents) in the firewall.\n'
	fi
	printf '  3. Log in, then Server -> "Server hinzufügen": the UI shows the one-line agent\n     install command for each server (docs/INSTALL-AGENT.md).\n'
	if [ "$compose" -eq 1 ]; then
		printf '  Update: sudo bash %s/install-panel.sh --compose --compose-dir %s\n' "$compose_dir" "$compose_dir"
	else
		printf '  Update: sudo zenitdeck-panel-install   (same checks, backup, migration)\n'
	fi
}

# ================================================================== Docker Compose
if [ "$compose" -eq 1 ]; then
	install -d -m 0755 "$compose_dir"
	install_file 0644 "$work/deploy/compose/compose.yaml" "$compose_dir/compose.yaml"
	install_file 0755 "$work/deploy/compose/setup.sh" "$compose_dir/setup.sh"
	install_file 0755 "$work/deploy/install/install-panel.sh" "$compose_dir/install-panel.sh"
	write_pin "$compose_dir"
	setup_args=(--version "$version")
	if [ "$installed" -eq 0 ]; then
		setup_args+=(--public-url "$public_url")
		[ "$behind_proxy" -eq 1 ] && setup_args+=(--behind-proxy)
	fi
	if [ "$have_image" -eq 1 ]; then
		image_ref=$(head -n 1 "$work/$image_asset")
		[[ $image_ref =~ ^[a-z0-9.-]+(/[a-z0-9._-]+)+@sha256:[0-9a-f]{64}$ ]] || die "unexpected image reference in $image_asset"
		setup_args+=(--image "$image_ref")
	fi
	if [ "$installed" -eq 1 ] && [ "$skip_backup" -eq 0 ] && [ "$no_start" -eq 0 ] &&
		(cd "$compose_dir" && docker compose ps --status running --services 2>/dev/null | grep -qx db); then
		install -d -m 0700 "$compose_dir/backups"
		dump=$compose_dir/backups/zenitdeck-$(date -u +%Y%m%dT%H%M%SZ).dump
		say "backup before update: $dump"
		# pg_dump warns about TimescaleDB's circular catalog references; shown only on failure.
		if ! (umask 077 && cd "$compose_dir" &&
			docker compose exec -T db pg_dump -U "$DB_ROLE" -d "$DB_NAME" -Fc >"$dump.tmp" 2>"$work/pg_dump.log"); then
			cat "$work/pg_dump.log" >&2
			rm -f -- "$dump.tmp"
			die "backup failed; fix it or pass --skip-backup after taking a backup yourself"
		fi
		mv -f -- "$dump.tmp" "$dump"
		# Keep the newest 10 update backups.
		find "$compose_dir/backups" -maxdepth 1 -type f -name 'zenitdeck-*.dump' -printf '%f\n' | sort -r |
			tail -n +11 | while IFS= read -r old; do rm -f -- "$compose_dir/backups/$old"; done
	fi
	"$compose_dir/setup.sh" --quiet "${setup_args[@]}"
	[ "$caddy" -eq 1 ] && setup_caddy
	if [ "$no_start" -eq 1 ]; then
		say "prepared $compose_dir; not started (--no-start)"
		exit 0
	fi
	say "starting the containers (docker compose up -d)"
	if ! (cd "$compose_dir" && docker compose up -d --pull missing --wait); then
		(cd "$compose_dir" && docker compose ps) >&2 || true
		die "docker compose up failed. Private image on ghcr.io? docker login ghcr.io -u <github user> with a token that has read:packages (docs/INSTALL.md 8)"
	fi
	if [ "$have_agents" -eq 1 ]; then
		say "importing the signed agent release"
		install -m 0644 "$work/$agents_asset" "$compose_dir/import/$agents_asset"
		(cd "$compose_dir" && docker compose exec -T panel zenitdeck-panel releases import \
			--fingerprint "$fingerprint" "/import/$agents_asset")
	else
		warn "$agents_asset not available: import it later (docs/INSTALL-AGENT.md 3.3)"
	fi
	[ "$caddy" -eq 1 ] && open_firewall 80 443 8443
	if [ "$no_admin" -eq 0 ] && { [ "$installed" -eq 0 ] || [ -n "$admin_user" ] || [ -f "$compose_dir/.admin-pending" ]; }; then
		touch "$compose_dir/.admin-pending"
		exec_args=(exec)
		[ -n "${ZENITDECK_ADMIN_PASSWORD:-}" ] && exec_args+=(-T -e ZENITDECK_ADMIN_PASSWORD)
		if (cd "$compose_dir" && create_admin docker compose "${exec_args[@]}" panel zenitdeck-panel admin create); then
			rm -f -- "$compose_dir/.admin-pending"
		else
			warn "no administrator created: cd $compose_dir && docker compose exec panel zenitdeck-panel admin create --username <name> --role admin"
		fi
	fi
	summary "$compose_dir/panel.json"
	exit 0
fi

# ================================================================== systemd (VM)
nologin=$(command -v nologin || echo /usr/sbin/nologin)
getent group "$SVC_USER" >/dev/null || groupadd --system "$SVC_USER"
if ! getent passwd "$SVC_USER" >/dev/null; then
	useradd --system --gid "$SVC_USER" --home-dir "$STATE_DIR" --no-create-home --shell "$nologin" \
		--comment "ZenitDeck panel" "$SVC_USER"
	say "created system user $SVC_USER"
fi

if [ -n "$tls_cert" ]; then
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

db_url=${ZENITDECK_DATABASE_URL:-}
mig_url=${ZENITDECK_MIGRATION_DATABASE_URL:-} mig_new=0
# From here on the credentials given in the environment stay shell variables: they
# must not be inherited by the commands below, some of which run as the panel user
# (runuser ... releases import/healthcheck), whose /proc/<pid>/environ the panel
# could read. Each is passed on explicitly where it is needed.
export -n ZENITDECK_DATABASE_URL ZENITDECK_MIGRATION_DATABASE_URL ZENITDECK_ADMIN_PASSWORD 2>/dev/null || true
[ "$local_db" -eq 0 ] || setup_local_db

pg_major_warning() {
	# zenitdeck-panel-backup uses pg_dump, which refuses servers of a newer major
	# version (Debian 12 ships pg_dump 15, the panel needs PostgreSQL >= 16).
	local client pgdg
	pgdg=$(find /usr -maxdepth 1 -type d -name 'pgsql-[0-9]*' 2>/dev/null | sort -V | tail -n 1)
	# zenitdeck-panel-backup prefers the newest PGDG client the same way.
	if [ -n "$pgdg" ] && [ -x "$pgdg/bin/pg_dump" ]; then
		PATH="$pgdg/bin:$PATH"
	fi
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

update=0
[ "$installed" -eq 1 ] && [ -x "$BIN" ] && ! same_file "$work/$panel_asset" "$BIN" && update=1
if [ "$update" -eq 1 ] && [ "$skip_backup" -eq 0 ] && [ -x "$SBIN/zenitdeck-panel-backup" ] &&
	grep -Eq '^ZENITDECK_DATABASE_URL=.+' "$CONF_DIR/panel.env" 2>/dev/null; then
	say "backup before update"
	"$SBIN/zenitdeck-panel-backup" || die "backup failed; fix it or pass --skip-backup after taking a backup yourself"
fi

was_active=0
systemctl is-active --quiet zenitdeck-panel 2>/dev/null && was_active=1
if [ "$update" -eq 1 ]; then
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
install_file 0755 "$work/deploy/install/install-panel.sh" "$SBIN/zenitdeck-panel-install"
install -d -m 0755 "$UNIT_DIR"
for u in zenitdeck-panel.service zenitdeck-panel-backup.service zenitdeck-panel-backup.timer; do
	install_file 0644 "$work/deploy/systemd/$u" "$UNIT_DIR/$u"
done
if command -v restorecon >/dev/null 2>&1; then
	restorecon -F "$BIN" "$SBIN"/zenitdeck-panel* "$UNIT_DIR"/zenitdeck-panel* >/dev/null 2>&1 || true
fi
systemctl daemon-reload

if [ ! -f "$CONF_DIR/panel.json" ]; then
	say "generating configuration in $CONF_DIR"
	init_args=(--config "$CONF_DIR/panel.json" init --public-url "$public_url" --group "$SVC_USER" --user "$SVC_USER" --releases-dir "$RELEASES_DIR")
	[ "$behind_proxy" -eq 1 ] && init_args+=(--behind-proxy)
	[ -n "$tls_cert" ] && init_args+=(--tls-cert "$tls_cert" --tls-key "$tls_key")
	# init reads ZENITDECK_DATABASE_URL from the environment (not from argv, also not
	# from the argv of an "env VAR=..." wrapper) and writes it to panel.env.
	# migrate.env is written below (set_migration_env).
	(
		unset ZENITDECK_MIGRATION_DATABASE_URL
		export ZENITDECK_DATABASE_URL="$db_url"
		exec "$BIN" "${init_args[@]}"
	) >/dev/null
	say "created $CONF_DIR/panel.json, panel.env and master.key"
	[ "$no_admin" -eq 1 ] || touch "$admin_pending"
fi
if [ -n "$db_url" ] && ! grep -Eq '^ZENITDECK_DATABASE_URL=.+' "$CONF_DIR/panel.env" 2>/dev/null; then
	set_env_url
fi
# Separate migration role: new passwords of --with-local-db, or a
# ZENITDECK_MIGRATION_DATABASE_URL given for an installation without migrate.env.
if [ -n "$mig_url" ] && { [ "$mig_new" -eq 1 ] || [ ! -f "$CONF_DIR/migrate.env" ]; }; then
	set_migration_env
fi
write_pin "$CONF_DIR"

if [ "$have_agents" -eq 1 ]; then
	say "importing the signed agent release"
	# Copy only the release tarball into a dedicated directory for the panel user,
	# keeping $work itself 0700 root:root (auth.hdr and other files stay unreachable).
	import_dir=$(mktemp -d /tmp/zenitdeck-import.XXXXXXXX)
	chown root:"$SVC_USER" "$import_dir"
	chmod 0750 "$import_dir"
	install -m 0640 -o root -g "$SVC_USER" "$work/$agents_asset" "$import_dir/$agents_asset"
	runuser -u "$SVC_USER" -- "$BIN" --config "$CONF_DIR/panel.json" releases import \
		--fingerprint "$fingerprint" "$import_dir/$agents_asset"
	rm -rf -- "$import_dir"
	import_dir=""
else
	warn "$agents_asset not available: import it later with zenitdeck-panelctl releases import (install.sh answers 503 until then)"
fi
[ "$caddy" -eq 1 ] && setup_caddy

# ------------------------------------------------------------------ start
if [ "$no_start" -eq 1 ]; then
	say "installed; not started (--no-start)"
	exit 0
fi
if ! grep -Eq '^ZENITDECK_DATABASE_URL=.+' "$CONF_DIR/panel.env" 2>/dev/null; then
	say "installed, but no database is configured. Either"
	printf '  - rerun with --with-local-db (PostgreSQL + TimescaleDB on this VM), or\n'
	printf '  - set ZENITDECK_DATABASE_URL in %s (docs/INSTALL.md 3) and rerun this script.\n' "$CONF_DIR/panel.env"
	exit 0
fi

say "applying database migrations"
if ! "$SBIN/zenitdeck-panelctl" migrate; then
	die "migration failed; the service was not started. Restore the backup before starting $BIN.previous again (docs/INSTALL.md 11)"
fi
systemctl enable --now zenitdeck-panel.service zenitdeck-panel-backup.timer >/dev/null 2>&1
systemctl restart zenitdeck-panel.service
say "waiting for the panel to become healthy"
healthy=0
for _ in $(seq 1 30); do
	if runuser -u "$SVC_USER" -- "$BIN" --config "$CONF_DIR/panel.json" healthcheck --timeout 3s >/dev/null 2>&1; then
		healthy=1
		break
	fi
	sleep 2
done
if [ "$healthy" -eq 0 ]; then
	journalctl -u zenitdeck-panel -n 30 --no-pager >&2 || true
	die "the panel did not become healthy within 60 s (journalctl -u zenitdeck-panel)"
fi
say "panel is healthy"
(umask 077 && "$SBIN/zenitdeck-panelctl" check >"$work/check.log" 2>&1) || {
	cat "$work/check.log" >&2
	warn "the preflight reported problems (see above)"
}
if [ "$caddy" -eq 1 ]; then
	open_firewall 80 443 8443
elif [ "$installed" -eq 0 ] && [ "$behind_proxy" -eq 0 ]; then
	open_firewall 8080 8443
elif [ "$installed" -eq 0 ]; then
	open_firewall 8443
fi

if [ "$no_admin" -eq 0 ] && { [ -f "$admin_pending" ] || [ -n "$admin_user" ]; }; then
	if create_admin "$SBIN/zenitdeck-panelctl" admin create; then
		rm -f -- "$admin_pending"
	else
		warn "no administrator created yet: sudo zenitdeck-panelctl admin create --username <name> --role admin"
	fi
fi
summary
