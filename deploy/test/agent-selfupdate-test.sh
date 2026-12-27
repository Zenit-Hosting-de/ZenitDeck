#!/usr/bin/env bash
# agent-selfupdate-test.sh - end-to-end test of the agent self-update (agent_update
# action, docs/INSTALL-AGENT.md 5.1) on real systemd hosts (deploy/test/systemd-host.Dockerfile).
#
#  1. builds three agent releases signed with the development key (.dev/release-key):
#     OLD and NEW (real agents, dev public key embedded) and BROKEN (a signed program
#     that reports its version but exits immediately on "run"), plus the panel, the CLI
#     and the release signer;
#  2. runs PostgreSQL/TimescaleDB and the panel in containers on a private Docker
#     network (panel name panel.zdtest, test CA), creates an administrator with TOTP,
#     logs in (api-smoke.sh) and creates an operator API token for the CLI;
#  3. per IMAGE (sequentially): installs and enrolls agent OLD (agent-install-test.sh),
#     lowers self_update.confirm_timeout_seconds to the minimum (60 s), then
#       - "zenitdeck servers agent-update NAME --version NEW --wait" must succeed: the agent
#         restarts on NEW, reconnects ONLINE, confirms (state file and rollback timer gone);
#       - an update to BROKEN must fail and roll back automatically: the rollback timer
#         restores NEW, the agent reconnects ONLINE with NEW and reports the rollback;
#       - the same broken update with a reboot inside the confirmation window must still
#         roll back (persistent rollback timer);
#       - "install.sh --upgrade" during a pending update cancels it (no late rollback);
#       - "install.sh --uninstall" removes zenitdeck-agent.bak and the rollback units.
#
# Usage (from the repository root, needs Docker; not part of `make test`):
#   deploy/test/agent-selfupdate-test.sh [IMAGE...]     (default: zd-host-debian12 zd-host-rocky9)
#   make test-agent-selfupdate [SELFUPDATE_IMAGES="zd-host-debian12 ..."]
# Environment: KEEP=1 keeps containers, network and work directory for debugging;
# ZD_PANEL_PORT (default: a free port) is published on 127.0.0.1 for the API calls.
# No host network is used; the hosts only talk to the panel container.
set -euo pipefail

cd "$(dirname "$0")/../.."
root=$PWD
here=$root/deploy/test
images=("$@")
[ ${#images[@]} -gt 0 ] || images=(zd-host-debian12 zd-host-rocky9)

key=${RELEASE_KEY:-.dev/release-key/release.key}
pub=${RELEASE_PUB:-.dev/release-key/release.pub}
[ -f "$key" ] && [ -f "$pub" ] || { echo "no development release key in .dev/release-key (make release-dir creates it)" >&2; exit 2; }

arch=$(go env GOARCH)
stamp=$(date +%s)
v_old=v0.97.0-sutest.$stamp
v_new=v0.97.1-sutest.$stamp
v_broken=v0.97.2-sutest-broken.$stamp
id=zd-su-$$
net=$id-net
db=$id-db
panel=$id-panel
host=panel.zdtest
port=${ZD_PANEL_PORT:-$(python3 -I -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')}
agent_port=$((port + 1))
hosts=()

work=$(mktemp -d)
chmod 755 "$work"
cleanup() {
	local rc=$?
	if [ -n "${KEEP:-}" ]; then
		echo "KEEP=1: containers ${hosts[*]:-} $panel $db, network $net and $work are kept" >&2
		return "$rc"
	fi
	docker rm -f ${hosts[@]+"${hosts[@]}"} "$panel" "$db" >/dev/null 2>&1 || true
	docker network rm "$net" >/dev/null 2>&1 || true
	rm -rf -- "$work" || true
	return "$rc"
}
trap cleanup EXIT

log() { echo "== $*"; }
fail() {
	echo "FAIL: $*" >&2
	exit 1
}

# ------------------------------------------------------------------ build
# The agents get the development public key embedded through a build overlay, so the
# tracked agent/internal/release/release.pub is never swapped (other builds may run).
log "building panel, CLI, release signer and agents $v_old, $v_new"
dist=$work/dist
mkdir -p "$dist"
printf '{"Replace":{"%s":"%s"}}\n' "$root/agent/internal/release/release.pub" "$root/$pub" >"$work/overlay.json"
make -s build-release-sign DIST_DIR="$dist" >/dev/null
(cd panel && CGO_ENABLED=0 go build -trimpath -o "$dist/zenitdeck-panel" ./cmd/zenitdeck-panel)
make -s build-cli DIST_DIR="$dist" >/dev/null
releases=$work/releases
for v in "$v_old" "$v_new"; do
	make -s build-agent VERSION="$v" AGENT_PLATFORMS="linux/$arch" DIST_DIR="$dist/$v" \
		GO_BUILD_FLAGS="-trimpath -overlay=$work/overlay.json" >/dev/null
	deploy/release/assemble-agent-release.sh -o "$releases" -v "$v" -s "$dist/zenitdeck-release-sign" \
		-k "$key" -p "$pub" "$dist/$v/zenitdeck-agent-linux-$arch" >/dev/null
done
# BROKEN: correctly signed and reports the requested version (the agent checks
# "<staged> version" before installing), but cannot run the agent.
mkdir -p "$dist/$v_broken"
cat >"$dist/$v_broken/zenitdeck-agent-linux-$arch" <<EOF
#!/bin/sh
# Deliberately broken agent release (agent-selfupdate-test.sh).
if [ "\${1:-}" = version ]; then
	echo "zenitdeck-agent $v_broken (commit broken)"
	exit 0
fi
echo "zenitdeck-agent: broken test release" >&2
exit 1
EOF
deploy/release/assemble-agent-release.sh -n -o "$releases" -v "$v_broken" -s "$dist/zenitdeck-release-sign" \
	-k "$key" -p "$pub" "$dist/$v_broken/zenitdeck-agent-linux-$arch" >/dev/null
chmod -R a+rX "$releases"
[ "$(cat "$releases/agent/latest")" = "$v_new" ] || fail "agent/latest is not $v_new"

# ------------------------------------------------------------------ panel
log "test CA and panel certificate for $host"
pki=$work/pki
mkdir -p "$pki"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 -subj "/CN=ZenitDeck self-update test CA" \
	-keyout "$pki/ca.key" -out "$pki/ca.pem" 2>/dev/null
openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=$host" \
	-keyout "$pki/panel.key" -out "$pki/panel.csr" 2>/dev/null
printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\n' "$host" >"$pki/ext.cnf"
openssl x509 -req -in "$pki/panel.csr" -CA "$pki/ca.pem" -CAkey "$pki/ca.key" -CAcreateserial -days 2 \
	-extfile "$pki/ext.cnf" -out "$pki/panel.pem" 2>/dev/null
chmod 644 "$pki"/*

# The panel container mounts $work/zd: binaries, TLS files and the CLI config.
zd=$work/zd
mkdir -p "$zd"
cp "$dist/zenitdeck-panel" "$dist/zenitdeck" "$pki/panel.pem" "$pki/panel.key" "$pki/ca.pem" "$zd/"
printf '{"panel_url":"https://%s:%s","ca_file":"/zd/ca.pem","timeout":"60s"}\n' "$host" "$port" >"$zd/cli.json"
chmod 600 "$zd/cli.json"

log "network $net, database, panel on 127.0.0.1:$port"
docker network create "$net" >/dev/null
dbpw=$(openssl rand -hex 16)
POSTGRES_PASSWORD="$dbpw" docker run -d --name "$db" --network "$net" --network-alias db -e POSTGRES_PASSWORD -e POSTGRES_DB=zenitdeck \
	timescale/timescaledb:2.17.2-pg16 >/dev/null
for _ in $(seq 1 60); do
	docker exec "$db" pg_isready -U postgres -d zenitdeck -h 127.0.0.1 >/dev/null 2>&1 && break
	sleep 1
done
master=$("$dist/zenitdeck-panel" gen-master-key)
ZENITDECK_DATABASE_URL="postgres://postgres:$dbpw@db:5432/zenitdeck?sslmode=disable" \
	ZENITDECK_MASTER_KEY="$master" \
	docker run -d --name "$panel" --network "$net" --network-alias "$host" -p "127.0.0.1:$port:$port" \
	-v "$zd:/zd:ro" -v "$releases:/releases:ro" \
	-e ZENITDECK_DATABASE_URL \
	-e ZENITDECK_MASTER_KEY \
	-e ZENITDECK_PUBLIC_URL="https://$host:$port" -e ZENITDECK_HTTP_LISTEN=":$port" \
	-e ZENITDECK_TLS_CERT_FILE=/zd/panel.pem -e ZENITDECK_TLS_KEY_FILE=/zd/panel.key \
	-e ZENITDECK_AGENT_LISTEN=":$agent_port" -e ZENITDECK_AGENT_ENDPOINT="$host:$agent_port" \
	-e ZENITDECK_AGENT_HOSTNAMES="$host" -e ZENITDECK_RELEASES_DIR=/releases \
	-e ZENITDECK_TELEMETRY_LISTEN=off -e ZENITDECK_LOG_FORMAT=text \
	gcr.io/distroless/static-debian12:nonroot /zd/zenitdeck-panel serve >/dev/null

export ZD_URL=https://$host:$port ZD_CACERT=$pki/ca.pem ZD_RESOLVE=$host:$port:127.0.0.1
export NO_PROXY=${NO_PROXY:+$NO_PROXY,}$host no_proxy=${no_proxy:+$no_proxy,}$host
for _ in $(seq 1 90); do
	curl --proto '=https' --proto-redir '=https' --tlsv1.2 -fsS --cacert "$ZD_CACERT" --resolve "$ZD_RESOLVE" "$ZD_URL/healthz" >/dev/null 2>&1 && break
	sleep 1
done
curl --proto '=https' --proto-redir '=https' --tlsv1.2 -fsS --cacert "$ZD_CACERT" --resolve "$ZD_RESOLVE" "$ZD_URL/healthz" >/dev/null ||
	{ docker logs --tail 50 "$panel" >&2; fail "panel did not become healthy"; }

ZD_PASSWORD="Su-Test-$(openssl rand -hex 12)"
export ZD_USER=selfupdate-admin ZD_PASSWORD
created=$(ZENITDECK_ADMIN_PASSWORD="$ZD_PASSWORD" docker exec -e ZENITDECK_ADMIN_PASSWORD "$panel" /zd/zenitdeck-panel admin create \
	--username "$ZD_USER" --role admin)
ZD_TOTP_SECRET=$(printf '%s\n' "$created" | awk '$1 == "secret:" { print $2 }')
export ZD_TOTP_SECRET
jar=$work/api.jar
api() { "$here/api-smoke.sh" "$@"; }
api login "$jar" >/dev/null
json() { python3 -I -c 'import json,sys; d=json.load(sys.stdin); print(eval(sys.argv[1], {}, {"d": d}))' "$1"; }
token=$(api rpc APITokenService/CreateToken '{"name":"selfupdate-test","role":"ROLE_OPERATOR"}' "$jar" | json 'd["secret"]')

# zenitdeck CLI inside the panel container (resolves the panel name on the network).
cli() {
	ZENITDECK_TOKEN="$token" docker exec -u 0 -e ZENITDECK_TOKEN -e ZENITDECK_CONFIG=/zd/cli.json "$panel" /zd/zenitdeck "$@"
}
cli whoami >/dev/null

# server_field NAME KEY prints a field of the server (servers get -o json).
server_field() { cli servers get "$1" -o json | json "d.get(\"server\", d).get(\"$2\", \"\")"; }

# wait_agent NAME VERSION SECONDS: ONLINE with VERSION.
wait_agent() {
	local name=$1 want=$2 secs=$3 st="" ver="" i
	for ((i = 0; i < secs; i += 2)); do
		st=$(server_field "$name" status 2>/dev/null || true)
		ver=$(server_field "$name" agent_version 2>/dev/null || true)
		[ "$st" = SERVER_STATUS_ONLINE ] && [ "$ver" = "$want" ] && return 0
		sleep 2
	done
	echo "[$name] status ${st:-?}, agent version ${ver:-?} (want ONLINE $want)" >&2
	return 1
}

host_version() { docker exec "$1" /usr/local/bin/zenitdeck-agent version | awk '{ print $2 }'; }

# journal_has HOST PATTERN JOURNALCTL-ARGS...: the selected journal
# contains PATTERN. Read first, then grep: grep -q in a pipe would SIGPIPE journalctl (pipefail).
journal_has() {
	local out
	out=$(docker exec "$1" journalctl --no-pager -o cat "${@:3}")
	grep -q -- "$2" <<<"$out"
}

# no_rollback_units HOST: no self-update rollback unit (files or loaded timers) left.
no_rollback_units() {
	[ -z "$(docker exec "$1" sh -c 'ls /etc/systemd/system/zenitdeck-agent-rollback-* 2>/dev/null
		systemctl list-units --all --plain --no-legend "zenitdeck-agent-rollback-*.timer"')" ]
}

diagnose() {
	local name=$1
	docker exec "$name" systemctl status zenitdeck-agent --no-pager >&2 || true
	docker exec "$name" sh -c 'systemctl list-units --all --no-pager "zenitdeck-agent-rollback-*"; ls -la /usr/local/bin /var/lib/zenitdeck' >&2 || true
	docker exec "$name" journalctl --no-pager -n 60 >&2 || true
	docker logs --tail 40 "$panel" >&2 || true
}

# ------------------------------------------------------------------ hosts
for image in "${images[@]}"; do
	name=su-${image#zd-host-}
	hosts+=("$name")
	log "[$name] install agent $v_old ($image)"
	ZD_SERVER_NAME=$name ZD_AGENT_VERSION=$v_old "$here/agent-install-test.sh" "$image" "$name" "$jar" --network "$net"
	[ "$(host_version "$name")" = "$v_old" ] || fail "[$name] installed agent is not $v_old"
	# Shortest allowed confirmation window, so the rollback test takes ~1 minute.
	docker exec "$name" sed -i -E 's/"confirm_timeout_seconds": *[0-9]+/"confirm_timeout_seconds": 60/' /etc/zenitdeck/agent.json
	docker exec "$name" grep -q '"confirm_timeout_seconds": 60' /etc/zenitdeck/agent.json ||
		fail "[$name] agent.json has no self_update.confirm_timeout_seconds"
	docker exec "$name" systemctl restart zenitdeck-agent
	wait_agent "$name" "$v_old" 60 || { diagnose "$name"; fail "[$name] agent $v_old not ONLINE after restart"; }

	log "[$name] self-update $v_old -> $v_new (CLI)"
	t0=$(date +%s)
	if ! cli servers agent-update "$name" --version "$v_new" --wait; then
		diagnose "$name"
		fail "[$name] agent update to $v_new failed"
	fi
	wait_agent "$name" "$v_new" 60 || { diagnose "$name"; fail "[$name] not ONLINE with $v_new"; }
	[ "$(host_version "$name")" = "$v_new" ] || fail "[$name] binary is not $v_new"
	[ "$(docker exec "$name" /usr/local/bin/zenitdeck-agent.bak version | awk '{ print $2 }')" = "$v_old" ] ||
		fail "[$name] zenitdeck-agent.bak is not the previous version"
	docker exec "$name" test ! -e /var/lib/zenitdeck/self-update.json || fail "[$name] update not confirmed (state file left)"
	if [ -n "$(docker exec "$name" systemctl list-timers --all --no-legend 'zenitdeck-agent-rollback-*')" ]; then
		diagnose "$name"
		fail "[$name] rollback timer still armed after confirmation"
	fi
	journal_has "$name" 'self-update confirmed' -u zenitdeck-agent || fail "[$name] no confirmation in the journal"
	echo "[$name] updated to $v_new and confirmed in $(($(date +%s) - t0))s"

	log "[$name] self-update $v_new -> $v_broken must roll back"
	t0=$(date +%s)
	set +e
	out=$(cli servers agent-update "$name" --version "$v_broken" --wait 2>&1)
	rc=$?
	set -e
	printf '%s\n' "$out"
	[ "$rc" -ne 0 ] || { diagnose "$name"; fail "[$name] update to the broken release reported success"; }
	grep -q 'rolled back' <<<"$out" || { diagnose "$name"; fail "[$name] job did not report the rollback"; }
	wait_agent "$name" "$v_new" 120 || { diagnose "$name"; fail "[$name] not back ONLINE with $v_new"; }
	[ "$(host_version "$name")" = "$v_new" ] || fail "[$name] binary was not restored to $v_new"
	docker exec "$name" test ! -e /var/lib/zenitdeck/self-update.json || fail "[$name] state file left after rollback"
	docker exec "$name" test ! -e /var/lib/zenitdeck/self-update.json.rollback || fail "[$name] claimed state file left"
	journal_has "$name" 'broken test release' -u zenitdeck-agent || fail "[$name] broken release never started"
	journal_has "$name" 'self-update rolled back' -u 'zenitdeck-agent-rollback-*' ||
		fail "[$name] rollback unit did not log the rollback"
	# The restored agent reports the outcome once connected (outcome file removed).
	for _ in $(seq 1 30); do
		docker exec "$name" test -e /var/lib/zenitdeck/self-update-outcome.json || break
		sleep 2
	done
	docker exec "$name" test ! -e /var/lib/zenitdeck/self-update-outcome.json || fail "[$name] rollback outcome not reported"
	echo "[$name] broken release rolled back to $v_new in $(($(date +%s) - t0))s"

	# A reboot inside the confirmation window must not lose the rollback: transient
	# units are gone after a reboot and the broken binary cannot re-arm anything.
	log "[$name] self-update $v_new -> $v_broken, reboot before the deadline: must still roll back"
	t0=$(date +%s)
	since=$(docker exec "$name" date '+%Y-%m-%d %H:%M:%S')
	job=$(cli servers agent-update "$name" --version "$v_broken" -o json | json 'd["targets"][0].get("job_id", "")')
	[ -n "$job" ] || fail "[$name] no job for the reboot test"
	for _ in $(seq 1 30); do
		journal_has "$name" 'broken test release' -u zenitdeck-agent --since "$since" && break
		sleep 1
	done
	journal_has "$name" 'broken test release' -u zenitdeck-agent --since "$since" ||
		{ diagnose "$name"; fail "[$name] broken release not started"; }
	docker restart -t 10 "$name" >/dev/null
	echo "[$name] rebooted $(($(date +%s) - t0))s after the update"
	wait_agent "$name" "$v_new" 180 || { diagnose "$name"; fail "[$name] not back ONLINE with $v_new after the reboot"; }
	if ZENITDECK_TOKEN="$token" timeout 420 docker exec -u 0 -e ZENITDECK_TOKEN -e ZENITDECK_CONFIG=/zd/cli.json "$panel" \
		/zd/zenitdeck jobs watch "$job" >"$work/job.log" 2>&1; then
		cat "$work/job.log"
		fail "[$name] update to the broken release reported success (reboot)"
	fi
	tail -n 1 "$work/job.log"
	grep -q 'rolled back' "$work/job.log" || fail "[$name] job did not report the rollback (reboot)"
	[ "$(host_version "$name")" = "$v_new" ] || fail "[$name] binary was not restored to $v_new after the reboot"
	docker exec "$name" test ! -e /var/lib/zenitdeck/self-update.json || fail "[$name] state file left after rollback (reboot)"
	echo "[$name] rolled back across a reboot in $(($(date +%s) - t0))s"
	no_rollback_units "$name" || { diagnose "$name"; fail "[$name] rollback units left after the rollback (reboot)"; }

	# install.sh --upgrade takes over from a pending self-update: the rollback timer
	# must not put the previous binary back over the one install.sh installed.
	log "[$name] pending self-update to $v_broken, then install.sh --upgrade --version $v_old"
	t0=$(date +%s)
	job=$(cli servers agent-update "$name" --version "$v_broken" -o json | json 'd["targets"][0].get("job_id", "")')
	[ -n "$job" ] || fail "[$name] no job for the install.sh test"
	for _ in $(seq 1 30); do
		docker exec "$name" test -e /var/lib/zenitdeck/self-update.json && break
		sleep 1
	done
	docker exec "$name" test -e /var/lib/zenitdeck/self-update.json ||
		{ diagnose "$name"; fail "[$name] no pending self-update before install.sh --upgrade"; }
	docker exec "$name" bash /root/install.sh --upgrade --version "$v_old"
	no_rollback_units "$name" || { diagnose "$name"; fail "[$name] install.sh left the rollback timer"; }
	docker exec "$name" test ! -e /var/lib/zenitdeck/self-update.json || fail "[$name] install.sh left the update state"
	sleep $((75 - ($(date +%s) - t0) > 0 ? 75 - ($(date +%s) - t0) : 0)) # past the 60 s rollback deadline
	wait_agent "$name" "$v_old" 60 || { diagnose "$name"; fail "[$name] not ONLINE with $v_old after install.sh --upgrade"; }
	[ "$(host_version "$name")" = "$v_old" ] || fail "[$name] a late rollback replaced the binary installed by install.sh"

	log "[$name] install.sh --uninstall removes the self-update leftovers"
	docker exec "$name" bash /root/install.sh --uninstall
	docker exec "$name" test ! -e /usr/local/bin/zenitdeck-agent.bak || fail "[$name] zenitdeck-agent.bak left after uninstall"
	no_rollback_units "$name" || fail "[$name] rollback units left after uninstall"
	log "[$name] OK"
done
log "agent self-update test passed: ${images[*]}"
