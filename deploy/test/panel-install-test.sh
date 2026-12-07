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
trap 'rm -rf -- "$work"; [ -n "${KEEP:-}" ] || docker rm -f "$name" >/dev/null 2>&1 || true' EXIT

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
exec_env=(-e ZENITDECK_ADMIN_PASSWORD=Correct-Horse-Battery-9)
if [ -n "${HTTPS_PROXY:-${https_proxy:-}}" ]; then
	p=${HTTPS_PROXY:-${https_proxy:-}}
	run_args+=(--network host)
	exec_env+=(-e "https_proxy=$p" -e "HTTPS_PROXY=$p")
fi
docker rm -f "$name" >/dev/null 2>&1 || true
docker run "${run_args[@]}" "$image" >/dev/null
for _ in $(seq 1 60); do
	st=$(docker exec "$name" systemctl is-system-running 2>/dev/null || true)
	case "$st" in running | degraded) break ;; esac
	sleep 1
done
echo "[$image] systemd: $st"
if [ -n "${HTTPS_PROXY:-${https_proxy:-}}" ]; then
	# HTTPS-only egress proxies: switch the distribution mirrors to https.
	docker exec "$name" sh -c 'for f in /etc/apt/sources.list /etc/apt/sources.list.d/*; do
		[ -f "$f" ] && sed -i "s|http://|https://|g" "$f"; done; true'
fi

inst() { docker exec "${exec_env[@]}" "$name" bash /root/install-panel.sh --from-dir /assets "$@"; }

echo "[$image] first installation"
# No --admin-user: unattended runs with ZENITDECK_ADMIN_PASSWORD default to "admin".
inst --public-url https://deck.example.test --with-local-db --key-fingerprint "$fp" \
	--behind-proxy "$@"
docker exec "$name" systemctl is-active zenitdeck-panel
docker exec "$name" stat -c '%a %U:%G %n' /etc/zenitdeck/panel.env /etc/zenitdeck/master.key /etc/zenitdeck/release-key.fingerprint
docker exec "$name" grep -c '^ZENITDECK_DATABASE_URL=postgres://zenitdeck:' /etc/zenitdeck/panel.env
docker exec "$name" zenitdeck-panelctl check
docker exec "$name" test ! -e /etc/zenitdeck/.admin-pending

echo "[$image] second run (pinned key, no flags besides --from-dir): must be idempotent"
inst
docker exec "$name" systemctl is-active zenitdeck-panel

echo "[$image] wrong fingerprint must be refused"
if inst --key-fingerprint "sha256:$(printf '0%.0s' $(seq 1 64))" >/dev/null 2>&1; then
	echo "[$image] FAIL: wrong fingerprint accepted" >&2
	exit 1
fi
echo "[$image] OK"
