#!/usr/bin/env bash
# setup.sh - prepare the Docker Compose deployment of the ZenitDeck panel in this
# directory. Idempotent: existing secrets and panel.json are never overwritten,
# so it is safe to run again; --version/--image update .env and an existing
# ZENITDECK_MIGRATION_DATABASE_URL is moved from panel.env into migrate.env.
#
# Simplest way (downloads and verifies the release, runs this script, starts the
# containers, imports the agent release and creates the first administrator):
#   sudo bash install-panel.sh --compose --public-url https://deck.example.org
#
# Usage (as root, in deploy/compose or a copy of it):
#   ./setup.sh --version v1.4.2 --public-url https://deck.example.org \
#       [--behind-proxy | --tls] [--agent-endpoint host:8443] [--image REF@sha256:...]
#   ./setup.sh --version v1.5.0          update the image version in .env
#
#   --behind-proxy  a TLS terminating reverse proxy on this host forwards to
#                   127.0.0.1:8080; the panel speaks plain HTTP to it
#   --tls           the panel serves ./tls/fullchain.pem + ./tls/privkey.pem itself
#   (neither)       the panel serves a certificate of its internal CA (browsers and
#                   curl do not trust it; see docs/INSTALL.md, TLS)
#   --image REF     pin the panel image by digest (zenitdeck-panel-image.txt of the
#                   release, e.g. ghcr.io/zenit-hosting-de/zenitdeck-panel@sha256:...)
#
# Private image on ghcr.io: docker login ghcr.io -u <github user> once, with a
# classic token that has read:packages (docs/INSTALL.md 8).
#
# Generated:
#   secrets/master_key   key encryption key (0400, uid 65532 = panel container user)
#   secrets/db_password  password of the database owner zenitdeck (0400, uid 70 =
#                        postgres in the db image)
#   secrets/db_app_password  password of the panel's runtime role zenitdeck_app (0400,
#                        uid 70; DML privileges only, docs/INSTALL.md 3.3)
#   initdb/10-zenitdeck-app-role.sh  creates zenitdeck_app when the db volume is new
#   panel.env            ZENITDECK_DATABASE_URL (zenitdeck_app, DML only) (0600);
#                        setups from before the role split keep their single role
#   migrate.env          ZENITDECK_MIGRATION_DATABASE_URL (zenitdeck, schema owner)
#                        read only by the one-shot migrate service (0600)
#   panel.json           panel configuration (no secrets)
#   .env                 image version and published ports for compose
set -euo pipefail
umask 077

readonly PANEL_UID=65532 DB_UID=70
version="" public_url="" mode=internal agent_endpoint="" image="" quiet=0
subnet=${ZENITDECK_EDGE_SUBNET:-172.30.80.0/24}

die() {
	printf 'setup.sh: %s\n' "$*" >&2
	exit 1
}
say() { printf '==> %s\n' "$*"; }
while [ "$#" -gt 0 ]; do
	case "$1" in
	--version) [ "$#" -ge 2 ] || die "--version needs a value"; version=$2; shift 2 ;;
	--public-url) [ "$#" -ge 2 ] || die "--public-url needs a value"; public_url=${2%/}; shift 2 ;;
	--agent-endpoint) [ "$#" -ge 2 ] || die "--agent-endpoint needs a value"; agent_endpoint=$2; shift 2 ;;
	--image) [ "$#" -ge 2 ] || die "--image needs a value"; image=$2; shift 2 ;;
	--behind-proxy) mode=proxy; shift ;;
	--tls) mode=tls; shift ;;
	--quiet) quiet=1; shift ;; # no "next steps" (used by install-panel.sh --compose)
	-h | --help) awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0"; exit 0 ;;
	*) die "unknown option $1" ;;
	esac
done
[ "$(id -u)" -eq 0 ] || die "must run as root (the secrets are owned by the container users)"
cd "$(dirname "$0")"
[ -f compose.yaml ] || die "compose.yaml not found next to setup.sh"
command -v openssl >/dev/null 2>&1 || die "openssl is required"

[ -z "$version" ] || [[ $version =~ ^v?[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$ ]] || die "invalid version $version"
image_repo="" image_digest=""
if [ -n "$image" ]; then
	[[ $image =~ ^([a-z0-9.-]+(/[a-z0-9._-]+)+)@(sha256:[0-9a-f]{64})$ ]] ||
		die "--image must look like ghcr.io/owner/zenitdeck-panel@sha256:<64 hex>"
	image_repo=${BASH_REMATCH[1]} image_digest=${BASH_REMATCH[3]}
	[ -n "$version" ] || die "--image needs --version"
fi
if [ ! -e panel.json ]; then
	[[ $public_url =~ ^https://([A-Za-z0-9.-]+)(:[0-9]{1,5})?$ ]] ||
		die "--public-url must look like https://deck.example.org (https, no path)"
	host=${BASH_REMATCH[1]}
	[ -n "$agent_endpoint" ] || agent_endpoint="$host:8443"
	[[ $agent_endpoint =~ ^([A-Za-z0-9.-]+):[0-9]{1,5}$ ]] || die "--agent-endpoint must be host:port"
	agent_host=${BASH_REMATCH[1]}
fi

install -d -m 0700 secrets
install -d -m 0755 tls import

new_secret() { # new_secret FILE UID CONTENT-COMMAND...
	local file=$1 uid=$2
	shift 2
	if [ -e "$file" ]; then
		say "kept $file"
		return 0
	fi
	"$@" >"$file.tmp"
	chown "$uid:$uid" "$file.tmp"
	chmod 0400 "$file.tmp"
	mv -- "$file.tmp" "$file"
	say "created $file"
}
new_secret secrets/master_key "$PANEL_UID" openssl rand -base64 32
fresh_db=0
[ -e secrets/db_password ] || fresh_db=1
new_secret secrets/db_password "$DB_UID" openssl rand -hex 32
# Always present: compose.yaml mounts it into the db container.
new_secret secrets/db_app_password "$DB_UID" openssl rand -hex 32

# Runs once, when the db volume is initialized (docker-entrypoint-initdb.d): the
# runtime role of the panel. Its table privileges are granted by the panel after
# every migration (as the owner zenitdeck, ZENITDECK_MIGRATION_DATABASE_URL).
install -d -m 0755 initdb
cat >initdb/10-zenitdeck-app-role.sh.tmp <<'EOF'
#!/bin/sh
# Generated by setup.sh (ZenitDeck). Creates the panel's runtime role zenitdeck_app
# (DML privileges only, granted by the panel after each migration). The password is
# read by psql itself and never appears on a command line.
set -eu
if [ -s /run/secrets/db_app_password ]; then
	psql -v ON_ERROR_STOP=1 --no-psqlrc --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" <<'SQL'
\set app_pw `cat /run/secrets/db_app_password`
CREATE ROLE zenitdeck_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION PASSWORD :'app_pw';
REVOKE ALL ON DATABASE zenitdeck FROM PUBLIC;
GRANT CONNECT ON DATABASE zenitdeck TO zenitdeck_app;
SQL
fi
EOF
chmod 0755 initdb/10-zenitdeck-app-role.sh.tmp
mv -- initdb/10-zenitdeck-app-role.sh.tmp initdb/10-zenitdeck-app-role.sh

write_migrate_env() { # write_migrate_env LINE-OR-EMPTY
	{
		printf '# Generated by setup.sh. Mode 0600; read only by the migrate service (env_file).\n'
		if [ -n "$1" ]; then
			printf '%s\n' "$1"
		else
			printf '# Legacy single-role database: migrations run with ZENITDECK_DATABASE_URL from panel.env.\n'
		fi
	} >migrate.env.tmp
	chmod 0600 migrate.env.tmp
	mv -- migrate.env.tmp migrate.env
	say "created migrate.env"
}

if [ -e panel.env ]; then
	if mig_line=$(grep -E '^[[:space:]]*ZENITDECK_MIGRATION_DATABASE_URL=' panel.env | tail -n 1) && [ -n "$mig_line" ]; then
		mig_line=${mig_line#"${mig_line%%[![:space:]]*}"}
		if [ ! -e migrate.env ]; then
			write_migrate_env "$mig_line"
		fi
		if grep -Eq '^[[:space:]]*ZENITDECK_MIGRATION_DATABASE_URL=' migrate.env; then
			rc=0
			grep -Ev '^[[:space:]]*ZENITDECK_MIGRATION_DATABASE_URL=' panel.env >panel.env.tmp || rc=$?
			[ "$rc" -le 1 ] || { rm -f -- panel.env.tmp; die "failed to rewrite panel.env"; }
			chmod 0600 panel.env.tmp
			mv -- panel.env.tmp panel.env
			say "moved ZENITDECK_MIGRATION_DATABASE_URL from panel.env to migrate.env"
		else
			say "warning: panel.env still contains ZENITDECK_MIGRATION_DATABASE_URL and migrate.env does not; left panel.env unchanged"
		fi
	else
		say "kept panel.env"
		if [ -e migrate.env ]; then
			say "kept migrate.env"
		else
			write_migrate_env ""
		fi
	fi
else
	# Plain connection inside the internal compose network (never leaves this host).
	if [ "$fresh_db" -eq 1 ]; then
		# New database: the panel runs as zenitdeck_app (created by initdb/), the
		# owner zenitdeck only applies migrations in the one-shot migrate service
		# (migrate.env, docs/INSTALL.md 3.3).
		printf '# Generated by setup.sh. Mode 0600; read by docker compose (env_file).\nZENITDECK_DATABASE_URL=postgres://zenitdeck_app:%s@db:5432/zenitdeck?sslmode=disable\n' \
			"$(cat secrets/db_app_password)" >panel.env.tmp
		chmod 0600 panel.env.tmp
		mv -- panel.env.tmp panel.env
		say "created panel.env"
		if [ -e migrate.env ]; then
			say "kept migrate.env"
		else
			write_migrate_env "ZENITDECK_MIGRATION_DATABASE_URL=postgres://zenitdeck:$(cat secrets/db_password)@db:5432/zenitdeck?sslmode=disable"
		fi
	else
		# Existing database (created before the role split): one role, as before.
		printf '# Generated by setup.sh. Mode 0600; read by docker compose (env_file).\nZENITDECK_DATABASE_URL=postgres://zenitdeck:%s@db:5432/zenitdeck?sslmode=disable\n' \
			"$(cat secrets/db_password)" >panel.env.tmp
		chmod 0600 panel.env.tmp
		mv -- panel.env.tmp panel.env
		say "created panel.env"
		if [ -e migrate.env ]; then
			say "kept migrate.env"
		else
			write_migrate_env ""
		fi
	fi
fi

if [ -e panel.json ]; then
	say "kept panel.json"
else
	case "$mode" in
	proxy) http="\"listen\": \":8080\", \"insecure\": true, \"trusted_proxies\": [\"$subnet\"]" ;;
	tls) http='"listen": ":8080", "tls_cert_file": "/etc/zenitdeck/tls/fullchain.pem", "tls_key_file": "/etc/zenitdeck/tls/privkey.pem"' ;;
	*) http='"listen": ":8080"' ;;
	esac
	cat >panel.json.tmp <<EOF
{
  "public_url": "$public_url",
  "http": { $http },
  "agent": {
    "listen": ":8443",
    "endpoint": "$agent_endpoint",
    "hostnames": ["$agent_host"]
  },
  "releases_dir": "/var/lib/zenitdeck/releases",
  "agent_version": "latest",
  "log": { "level": "info", "format": "json" }
}
EOF
	# No secrets, but only the panel (uid $PANEL_UID) needs to read it.
	chown "$PANEL_UID:$PANEL_UID" panel.json.tmp
	chmod 0640 panel.json.tmp
	mv -- panel.json.tmp panel.json
	say "created panel.json"
fi

# Image tag, optionally pinned by digest: compose uses ${ZENITDECK_IMAGE}:${ZENITDECK_VERSION}.
image_version=$version
[ -z "$image_digest" ] || image_version="$version@$image_digest"
if [ -e .env ]; then
	if [ -n "$version" ]; then
		# Update only the image lines; everything else in .env stays as it is.
		# Replace the lines in place (append if missing); ZENITDECK_IMAGE only with --image.
		awk -v ver="$image_version" -v img="$image_repo" '
			/^ZENITDECK_VERSION=/ { print "ZENITDECK_VERSION=" ver; v = 1; next }
			/^ZENITDECK_IMAGE=/ && img != "" { print "ZENITDECK_IMAGE=" img; i = 1; next }
			{ print }
			END { if (!v) print "ZENITDECK_VERSION=" ver; if (img != "" && !i) print "ZENITDECK_IMAGE=" img }' .env >.env.tmp
		chmod 0644 .env.tmp
		if [ "$(sha256sum <.env.tmp)" = "$(sha256sum <.env)" ]; then
			rm -f -- .env.tmp
			say "kept .env"
		else
			mv -- .env.tmp .env
			say "updated .env (ZENITDECK_VERSION=$image_version)"
		fi
	else
		say "kept .env (./setup.sh --version <tag> or ZENITDECK_VERSION there updates the image)"
	fi
else
	[ -n "$version" ] || die "--version is required for the first run"
	http_publish=8080
	[ "$mode" = proxy ] && http_publish=127.0.0.1:8080
	{
		printf 'ZENITDECK_VERSION=%s\n' "$image_version"
		[ -z "$image_repo" ] || printf 'ZENITDECK_IMAGE=%s\n' "$image_repo"
		printf 'ZENITDECK_HTTP_PUBLISH=%s\nZENITDECK_AGENT_PUBLISH=8443\nZENITDECK_EDGE_SUBNET=%s\n' \
			"$http_publish" "$subnet"
	} >.env.tmp
	chmod 0644 .env.tmp
	mv -- .env.tmp .env
	say "created .env"
fi

if [ "$mode" = tls ] && { [ ! -f tls/fullchain.pem ] || [ ! -f tls/privkey.pem ]; }; then
	say "put tls/fullchain.pem and tls/privkey.pem in place (privkey.pem: chown $PANEL_UID, mode 0400)"
fi
[ "$quiet" -eq 0 ] || exit 0
cat <<EOF

Next steps (docs/INSTALL.md, Docker Compose):
  1. Back up secrets/master_key separately from database backups.
  2. docker compose up -d && docker compose ps
     (private image: docker login ghcr.io first, see docs/INSTALL.md 8)
  3. Download zenitdeck-agent-releases-<version>.tar.gz into ./import and run
     docker compose run --rm --no-deps panel releases import --fingerprint sha256:<key> /import/<file>
  4. docker compose exec panel zenitdeck-panel admin create --username <name> --role admin
EOF
