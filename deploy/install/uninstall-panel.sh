#!/usr/bin/env bash
# uninstall-panel.sh - remove a ZenitDeck panel installed with install-panel.sh
# (installed as /usr/local/sbin/zenitdeck-panel-uninstall).
#
# Before uninstalling: remove or re-home the agents (Server löschen im Panel widerruft
# ihre Zertifikate; on each server see docs/INSTALL.md, Deinstallation) and take a
# final backup (zenitdeck-panel-backup) plus a copy of the master key if the data
# might ever be needed again.
#
# Usage (as root):
#   zenitdeck-panel-uninstall            stop and remove service, units, binaries;
#                                        keep configuration, key, releases, user
#                                        and this uninstaller
#   zenitdeck-panel-uninstall --purge --yes
#                                        additionally delete /etc/zenitdeck (INCLUDING
#                                        THE MASTER KEY), the releases directory, the
#                                        backups in /var/backups/zenitdeck and the
#                                        zenitdeck user
#
# The database is never dropped (also not one created with install-panel.sh
# --with-local-db); the script prints the SQL to do it manually.
set -euo pipefail

purge=0 yes=0
die() {
	printf 'error: %s\n' "$*" >&2
	exit 1
}
while [ "$#" -gt 0 ]; do
	case "$1" in
	--purge) purge=1; shift ;;
	--yes) yes=1; shift ;;
	-h | --help) sed -n '2,21p' "$0"; exit 0 ;;
	*) die "unknown option $1" ;;
	esac
done
[ "$(id -u)" -eq 0 ] || die "must run as root"
[ "$purge" -eq 0 ] || [ "$yes" -eq 1 ] || die "--purge deletes the master key and all local data; confirm with --yes"

say() { printf '==> %s\n' "$*"; }
remove() {
	local p
	for p in "$@"; do
		if [ -e "$p" ] || [ -L "$p" ]; then
			rm -rf -- "$p"
			say "removed $p"
		fi
	done
}

if command -v systemctl >/dev/null 2>&1; then
	systemctl disable --now zenitdeck-panel-backup.timer zenitdeck-panel.service >/dev/null 2>&1 || true
	systemctl stop zenitdeck-panel-backup.service >/dev/null 2>&1 || true
fi
remove /etc/systemd/system/zenitdeck-panel.service /etc/systemd/system/zenitdeck-panel.service.d \
	/etc/systemd/system/zenitdeck-panel-backup.service /etc/systemd/system/zenitdeck-panel-backup.timer
command -v systemctl >/dev/null 2>&1 && systemctl daemon-reload
remove /usr/local/bin/zenitdeck-panel /usr/local/bin/zenitdeck-panel.previous \
	/usr/local/sbin/zenitdeck-panelctl /usr/local/sbin/zenitdeck-panel-backup /usr/local/sbin/zenitdeck-panel-restore \
	/usr/local/sbin/zenitdeck-panel-install

if [ "$purge" -eq 1 ]; then
	remove /etc/zenitdeck/panel.json /etc/zenitdeck/panel.env /etc/zenitdeck/migrate.env /etc/zenitdeck/master.key /etc/zenitdeck/tls \
		/etc/zenitdeck/release-key.fingerprint /etc/zenitdeck/.admin-pending
	# /etc/zenitdeck and /var/lib/zenitdeck are shared with a node agent on the same
	# host (agent.json, identity): only remove them when nothing else is left.
	rmdir /etc/zenitdeck 2>/dev/null || true
	remove /var/lib/zenitdeck/releases /var/backups/zenitdeck
	rmdir /var/lib/zenitdeck 2>/dev/null || true
	if getent passwd zenitdeck >/dev/null; then
		userdel zenitdeck && say "removed user zenitdeck"
	fi
	if getent group zenitdeck >/dev/null; then
		groupdel zenitdeck 2>/dev/null && say "removed group zenitdeck" || true
	fi
	remove /usr/local/sbin/zenitdeck-panel-uninstall
else
	# The uninstaller itself stays so that "zenitdeck-panel-uninstall --purge --yes"
	# can follow later; --purge removes it.
	say "kept /etc/zenitdeck, /var/lib/zenitdeck/releases, /var/backups/zenitdeck, user zenitdeck and /usr/local/sbin/zenitdeck-panel-uninstall (--purge removes them)"
fi

cat <<'EOF'
==> panel removed. The database was NOT touched. To delete it (irreversible), as superuser:
      DROP DATABASE zenitdeck;
      DROP ROLE IF EXISTS zenitdeck_app;   -- runtime role of newer --with-local-db installations
      DROP ROLE zenitdeck;
EOF
