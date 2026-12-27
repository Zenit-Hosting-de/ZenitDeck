#!/usr/bin/env bash
# agent-install-test.sh - start a systemd container (deploy/test/systemd-host.Dockerfile),
# trust the panel's test CA, fetch the panel-served install.sh, check the release key,
# install and enroll the agent with a fresh token and wait until the panel reports the
# server ONLINE. Test only (privileged container).
#
# Usage:
#   ZD_URL=https://panel.zdtest:8080 ZD_CACERT=ca.pem ZD_RESOLVE=panel.zdtest:8080:127.0.0.1 \
#   [ZD_AGENT_VERSION=v1.2.3] agent-install-test.sh IMAGE NAME JAR [docker run args...]
# ZD_AGENT_VERSION installs that release instead of the panel's agent_version (--version).
# (with an HTTP proxy in the environment, add the panel name to NO_PROXY)
set -euo pipefail

image=${1:?image} name=${2:?name} jar=${3:?cookie jar}
shift 3
here=$(cd "$(dirname "$0")" && pwd)
api() { "$here/api-smoke.sh" "$@"; }
json() { python3 -I -c 'import json,sys; d=json.load(sys.stdin); print(eval(sys.argv[1], {}, {"d": d}))' "$1"; }

docker rm -f "$name" >/dev/null 2>&1 || true
docker run -d --name "$name" --hostname "$name" --privileged --cgroupns=private \
	--tmpfs /run --tmpfs /run/lock "$@" "$image" >/dev/null
for _ in $(seq 1 60); do
	st=$(docker exec "$name" systemctl is-system-running 2>/dev/null || true)
	case "$st" in running | degraded) break ;; esac
	sleep 1
done
echo "[$name] systemd: $st"

resp=$(ZD_SERVER_NAME=$name api enroll-token "$jar")
token=$(printf '%s' "$resp" | json 'd["token"]')
ca=$(printf '%s' "$resp" | json 'd["installCommand"].split("--ca ")[1].split()[0]')
key=$(printf '%s' "$resp" | json 'd["releaseKeyFingerprint"]')

docker cp "$ZD_CACERT" "$name:/tmp/zenitdeck-test-ca.crt"
docker exec "$name" sh -c 'if [ -d /etc/pki/ca-trust/source/anchors ]; then
	cp /tmp/zenitdeck-test-ca.crt /etc/pki/ca-trust/source/anchors/ && update-ca-trust
elif [ -d /etc/ca-certificates/trust-source/anchors ]; then
	cp /tmp/zenitdeck-test-ca.crt /etc/ca-certificates/trust-source/anchors/ && update-ca-trust
else
	cp /tmp/zenitdeck-test-ca.crt /usr/local/share/ca-certificates/ && update-ca-certificates >/dev/null
fi'
docker exec "$name" curl --proto '=https' --proto-redir '=https' --tlsv1.2 -fsSL -o /root/install.sh "$ZD_URL/install.sh"
got=$(docker exec "$name" bash /root/install.sh --show-key)
[ "$got" = "$key" ] || { echo "[$name] release key mismatch: $got != $key" >&2; exit 1; }
install_args=(--ca "$ca")
[ -n "${ZD_AGENT_VERSION:-}" ] && install_args+=(--version "$ZD_AGENT_VERSION")
ZENITDECK_ENROLL_TOKEN="$token" docker exec -e ZENITDECK_ENROLL_TOKEN "$name" bash /root/install.sh "${install_args[@]}"

for _ in $(seq 1 30); do
	status=$(api servers "$jar" | python3 -I -c 'import json,sys
for s in json.load(sys.stdin).get("servers", []):
    if s.get("name") == sys.argv[1]: print(s.get("status"))' "$name")
	[ "$status" = SERVER_STATUS_ONLINE ] && { echo "[$name] ONLINE"; exit 0; }
	sleep 2
done
docker exec "$name" journalctl -u zenitdeck-agent --no-pager -n 30 >&2 || true
echo "[$name] not ONLINE (status: ${status:-none})" >&2
exit 1
