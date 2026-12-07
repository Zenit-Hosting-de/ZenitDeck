#!/usr/bin/env bash
# make-panel-deploy-bundle.sh - pack the panel deploy bundle
# (zenitdeck-panel-deploy-<version>.tar.gz): systemd units, install/backup/restore/
# uninstall helpers and the Docker Compose setup. install-panel.sh expects exactly
# these systemd/, install/ and compose/ paths inside the bundle (docs/INSTALL.md).
# Used by the release workflow, "make panel-deploy-bundle" and deploy/test.
#
# Usage (from the repository root):
#   deploy/release/make-panel-deploy-bundle.sh OUT_FILE
set -euo pipefail

[ "$#" -eq 1 ] || {
	echo "usage: $0 OUT_FILE" >&2
	exit 2
}
out=$1
root=$(cd "$(dirname "$0")/../.." && pwd)

files=(
	systemd/zenitdeck-panel.service
	systemd/zenitdeck-panel-backup.service
	systemd/zenitdeck-panel-backup.timer
	install/install-panel.sh
	install/uninstall-panel.sh
	install/verify-release.sh
	install/zenitdeck-panelctl
	install/zenitdeck-panel-backup
	install/zenitdeck-panel-restore
	compose/compose.yaml
	compose/setup.sh
)
for f in "${files[@]}"; do
	[ -f "$root/deploy/$f" ] || {
		echo "missing deploy/$f" >&2
		exit 1
	}
done
mkdir -p -- "$(dirname -- "$out")"
# Fixed owner, mode-independent of the checkout's umask, deterministic order.
tar --owner=0 --group=0 --numeric-owner --sort=name --mode='u+rwX,go+rX,go-w' \
	-C "$root/deploy" -czf "$out.tmp" "${files[@]}"
mv -f -- "$out.tmp" "$out"
echo "wrote $out"
