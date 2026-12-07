# Test fixtures

Recorded with LANG=C in containers on 2026-12-07 (unchanged output):

- apt/debian12-list.txt, apt/debian12-sim.txt: debian:12, `apt list --upgradable`, `apt-get -s dist-upgrade`
- apt/ubuntu2404-*.txt: ubuntu:24.04, same commands
- dnf/rocky9-check-update.txt, dnf/rocky9-updateinfo.txt: rockylinux:9 (dnf 4.14), `dnf -q check-update`, `dnf -q updateinfo list --security`
- dnf/fedora43-dnf5-updateinfo.txt: fedora:43 (dnf5 5.2.18), `dnf -q updateinfo list --security --all` (table format)
- dnf/needs-restarting-ok.txt: fedora:43 `dnf -q needs-restarting -r`
- pacman/qu.txt: archlinux, `pacman -Qu --dbpath <copy>`

Hand-written from the formats above (cases the live systems did not show):

- apt/debian12-mixed-*.txt: non-security updates, foreign arch, new kernel package
- dnf/fedora43-dnf5-check-update.txt (wrapped long name), dnf/fedora43-dnf5-updateinfo-avail.txt,
  dnf/rocky9-dnf4-check-update-obsoletes.txt, dnf/needs-restarting-required.txt, dnf/rpm-qa.txt
- pacman/arch-audit-u.json: format of `arch-audit -u --json`
