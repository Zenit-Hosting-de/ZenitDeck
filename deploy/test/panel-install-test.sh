#!/usr/bin/env bash
# panel-install-test.sh - run deploy/install/install-panel.sh in a systemd test container
# (deploy/test/systemd-host.Dockerfile) the way an operator would on a fresh VM:
# --with-local-db (PostgreSQL 16 + TimescaleDB from the vendor repositories), first
# administrator, then a second run (update path, idempotency). Test only (privileged
# container, needs network access to the vendor repositories).
#
# Usage (from the repository root, after "make dist"):
#   deploy/test/panel-install-test.sh IMAGE [ASSETS_DIR] [install-panel.sh args...]
#   e.g. deploy/test/panel-install-test.sh zd-host-debian12 dist/assets
#
# The deploy bundle in ASSETS_DIR is rebuilt from the working tree and SHA256SUMS is
# re-signed with the development key (.dev/release-key), so script changes are tested
# without a full "make dist". KEEP=1 keeps the container. With an HTTP proxy in the environment the container uses
# the host network and gets the proxy variables.
set -euo pipefail

image=${1:?image}
assets=${2:-dist/assets}
shift $(($# >= 2 ? 2 : 1))
name=zd-panel-install-test-${image//[^A-Za-z0-9]/-}
key=${RELEASE_KEY:-.dev/release-key/release.key}
pub=${RELEASE_PUB:-.dev/release-key/release.pub}
signer=${RELEASE_SIGN:-dist/zenitdeck-release-sign}

[ -f "$assets/SHA256SUMS" ] || { echo "no release assets in $assets (make dist)" >&2; exit 2; }
work=$(mktemp -d)
# KEEP=1 leaves the container running for debugging.
cleanup() {
	local rc=$?
	rm -rf -- "$work" || true
	[ -n "${KEEP:-}" ] || docker rm -f "$name" >/dev/null 2>&1 || true
	return "$rc"
}
trap cleanup EXIT

# Fresh copy with the current deploy bundle, re-signed with the development key.
mkdir -p "$work/assets"
cp -a "$assets"/. "$work/assets/"
bundle=$(cd "$work/assets" && ls zenitdeck-panel-deploy-*.tar.gz)
deploy/release/make-panel-deploy-bundle.sh "$work/assets/$bundle" >/dev/null
rm -f "$work/assets/SHA256SUMS" "$work/assets/SHA256SUMS.sig"
deploy/release/sign-release-assets.sh -d "$work/assets" -s "$signer" -p "$pub" -k "$key" >/dev/null
fp="sha256:$(openssl pkey -pubin -in "$pub" -outform DER | sha256sum | awk '{print $1}')"

run_args=(-d --name "$name" --hostname deck --privileged --cgroupns=private --tmpfs /run --tmpfs /run/lock
	-v "$work/assets:/assets:ro" -v "$PWD/deploy/install/install-panel.sh:/root/install-panel.sh:ro")
exec_env=(-e ZENITDECK_ADMIN_PASSWORD)
proxy_val=${HTTPS_PROXY:-${https_proxy:-}}
if [ -n "$proxy_val" ]; then
	run_args+=(--network host)
	exec_env+=(-e https_proxy -e HTTPS_PROXY)
fi
docker rm -f "$name" >/dev/null 2>&1 || true
docker run "${run_args[@]}" "$image" >/dev/null
for _ in $(seq 1 60); do
	st=$(docker exec "$name" systemctl is-system-running 2>/dev/null || true)
	case "$st" in running | degraded) break ;; esac
	sleep 1
done
echo "[$image] systemd: $st"
if [ -n "$proxy_val" ]; then
	# HTTPS-only egress proxies: switch the distribution mirrors to https.
	docker exec "$name" sh -c 'for f in /etc/apt/sources.list /etc/apt/sources.list.d/*; do
		[ -f "$f" ] && sed -i "s|http://|https://|g" "$f"; done; true'
fi

inst() {
	if [ -n "$proxy_val" ]; then
		ZENITDECK_ADMIN_PASSWORD=Correct-Horse-Battery-9 https_proxy="$proxy_val" HTTPS_PROXY="$proxy_val" \
			docker exec "${exec_env[@]}" "$name" bash /root/install-panel.sh --from-dir /assets "$@"
	else
		ZENITDECK_ADMIN_PASSWORD=Correct-Horse-Battery-9 \
			docker exec "${exec_env[@]}" "$name" bash /root/install-panel.sh --from-dir /assets "$@"
	fi
}

echo "[$image] first installation"
# No --admin-user: unattended runs with ZENITDECK_ADMIN_PASSWORD default to "admin".
inst --public-url https://deck.example.test --with-local-db --key-fingerprint "$fp" \
	--behind-proxy "$@" 2>&1 | tee "$work/install.log"
docker exec "$name" systemctl is-active zenitdeck-panel
docker exec "$name" stat -c '%a %U:%G %n' /etc/zenitdeck/panel.env /etc/zenitdeck/master.key /etc/zenitdeck/release-key.fingerprint \
	/etc/zenitdeck/migrate.env
# Separate database roles (docs/INSTALL.md 3.3): the service runs as zenitdeck_app (DML
# only), the owner zenitdeck is only in the root-only migrate.env.
docker exec "$name" grep -c '^ZENITDECK_DATABASE_URL=postgres://zenitdeck_app:' /etc/zenitdeck/panel.env
docker exec "$name" grep -c '^ZENITDECK_MIGRATION_DATABASE_URL=postgres://zenitdeck:' /etc/zenitdeck/migrate.env
[ "$(docker exec "$name" stat -c '%a %U:%G' /etc/zenitdeck/migrate.env)" = "600 root:root" ] || {
	echo "[$image] FAIL: migrate.env is not 0600 root:root" >&2
	exit 1
}
if docker exec "$name" grep -q MIGRATION /etc/zenitdeck/panel.env; then
	echo "[$image] FAIL: the owner URL is in panel.env" >&2
	exit 1
fi
docker exec "$name" zenitdeck-panelctl check | tee "$work/check.log"
grep -q 'database roles .*DML privileges only' "$work/check.log" || {
	echo "[$image] FAIL: check does not confirm the DML-only runtime role" >&2
	exit 1
}
# The runtime role must not change the schema; the owner owns every table.
if docker exec "$name" sh -c 'psql -X "$(sed -n "s/^ZENITDECK_DATABASE_URL=//p" /etc/zenitdeck/panel.env)" -c "CREATE TABLE evil (id int)"' 2>/dev/null; then
	echo "[$image] FAIL: the runtime role may create tables" >&2
	exit 1
fi
owners=$(docker exec "$name" runuser -u postgres -- psql -X -d zenitdeck -Atc \
	"SELECT string_agg(DISTINCT tableowner, ',') FROM pg_tables WHERE schemaname = 'public'")
[ "$owners" = zenitdeck ] || {
	echo "[$image] FAIL: table owners $owners" >&2
	exit 1
}
docker exec "$name" test ! -e /etc/zenitdeck/.admin-pending

# The schema owner's password must never be readable by the panel user (uid
# zenitdeck): not in files it can read, not in the service's environment, not in
# the environment or argv of any process while migrate/check/backup run, not in
# logs (docs/INSTALL.md 3.3).
echo "[$image] owner password must not be visible to the panel user"
docker exec "$name" sh -c 'umask 077; sed -n "s|^ZENITDECK_MIGRATION_DATABASE_URL=postgres://zenitdeck:\([^@]*\)@.*|\1|p" /etc/zenitdeck/migrate.env >/root/owner.pw'
[ "$(docker exec "$name" sh -c 'wc -c </root/owner.pw')" -gt 8 ] || {
	echo "[$image] FAIL: could not read the owner password from migrate.env" >&2
	exit 1
}
# Watcher as zenitdeck: scans /proc/<pid>/environ and cmdline of all processes while
# the commands that handle the owner URL run. The password arrives on stdin and
# stays in a shell variable (never in an argv the watcher itself could match).
docker exec "$name" rm -f /tmp/zd-watch.stop /tmp/zd-watch.log
docker exec -d "$name" sh -c 'runuser -u zenitdeck -- bash -c '"'"'
	IFS= read -r pw
	ra="--run""-as" # not literally in this script, which is in the cmdline of bash
	scans=0 seen=0
	while [ ! -e /tmp/zd-watch.stop ]; do
		for f in /proc/[0-9]*/environ /proc/[0-9]*/cmdline; do
			c=$({ tr "\0" "\n" <"$f"; } 2>/dev/null) || continue
			case $c in *"$pw"*) echo "LEAK $f: $(tr "\0" " " <"${f%/*}/cmdline" 2>/dev/null)" ;; esac
			case $f:$c in */cmdline:*"$ra"*) seen=$((seen + 1)) ;; esac
		done
		scans=$((scans + 1))
	done
	echo "scans=$scans seen_run_as=$seen"
'"'"' </root/owner.pw >/tmp/zd-watch.log 2>&1'
sleep 1
# Positive control: a process of zenitdeck with the password in its environment
# (marked by its unusual argv) must be reported, or the watcher proves nothing.
docker exec "$name" sh -c 'ZD_CONTROL=$(cat /root/owner.pw) runuser -u zenitdeck -- sleep 2.718'
for _ in 1 2 3; do
	docker exec "$name" zenitdeck-panelctl migrate >/dev/null
	docker exec "$name" zenitdeck-panelctl check >/dev/null
done
docker exec "$name" zenitdeck-panel-backup --dest /var/backups/zenitdeck-test >/dev/null
docker exec "$name" touch /tmp/zd-watch.stop
for _ in $(seq 1 20); do
	docker exec "$name" grep -q '^scans=' /tmp/zd-watch.log 2>/dev/null && break
	sleep 0.5
done
watch_log=$(docker exec "$name" cat /tmp/zd-watch.log)
echo "[$image] watcher: $(tail -n 1 <<<"$watch_log") (control leaks: $(grep -c '^LEAK' <<<"$watch_log"))"
# (here-strings, not printf | grep -q: with pipefail an early grep exit fails the pipe)
grep -q '^LEAK .*environ: sleep 2.718' <<<"$watch_log" || {
	printf '%s\n' "$watch_log" >&2
	echo "[$image] FAIL: the watcher missed its positive control" >&2
	exit 1
}
proc_leaks=$(grep '^LEAK' <<<"$watch_log" | grep -v 'sleep 2.718' || true)
if [ -n "$proc_leaks" ]; then
	printf '%s\n' "$proc_leaks" >&2
	echo "[$image] FAIL: the owner password was readable by the panel user in /proc" >&2
	exit 1
fi
grep -Eq '^scans=[0-9]+ seen_run_as=[1-9]' <<<"$watch_log" ||
	echo "[$image] warning: the watcher did not observe a migrate/check process (race); /proc check inconclusive" >&2
# Files readable by zenitdeck (pattern on stdin, "-f -": zenitdeck cannot reopen
# /dev/stdin, a root-only file). Positive control as root: migrate.env matches.
scan_dirs="/etc /var/lib/zenitdeck /var/backups /run /tmp /var/tmp /var/log /usr/local /opt /srv"
root_hits=$(docker exec "$name" sh -c "grep -rlsF -D skip -f - $scan_dirs </root/owner.pw || true")
grep -qx /etc/zenitdeck/migrate.env <<<"$root_hits" || {
	echo "[$image] FAIL: the file scan does not find migrate.env as root (scan broken)" >&2
	exit 1
}
leaks=$(docker exec "$name" sh -c "runuser -u zenitdeck -- grep -rlsF -D skip -f - $scan_dirs </root/owner.pw || true")
if [ -n "$leaks" ]; then
	echo "[$image] FAIL: files readable by zenitdeck contain the owner password:" >&2
	printf '  %s\n' "$leaks" >&2
	exit 1
fi
# The service's environment (as root) and its unit properties.
if docker exec "$name" sh -c 'pid=$(systemctl show -p MainPID --value zenitdeck-panel);
	{ tr "\0" "\n" </proc/$pid/environ; systemctl show zenitdeck-panel; } | grep -qF -f /root/owner.pw'; then
	echo "[$image] FAIL: the panel service environment contains the owner password" >&2
	exit 1
fi
# Output of the installation.
if grep -qF -f <(docker exec "$name" cat /root/owner.pw) "$work/install.log"; then
	echo "[$image] FAIL: the installer output contains the owner password" >&2
	exit 1
fi
# Logs (journal, including the transient migrate/check units).
if docker exec "$name" sh -c 'journalctl --no-pager -o cat | grep -qF -f /root/owner.pw'; then
	echo "[$image] FAIL: the journal contains the owner password" >&2
	exit 1
fi
docker exec "$name" rm -f /root/owner.pw /tmp/zd-watch.log /tmp/zd-watch.stop

echo "[$image] second run (pinned key, no flags besides --from-dir): must be idempotent"
inst
docker exec "$name" systemctl is-active zenitdeck-panel

echo "[$image] wrong fingerprint must be refused"
if inst --key-fingerprint "sha256:$(printf '0%.0s' $(seq 1 64))" >/dev/null 2>&1; then
	echo "[$image] FAIL: wrong fingerprint accepted" >&2
	exit 1
fi
echo "[$image] OK"
