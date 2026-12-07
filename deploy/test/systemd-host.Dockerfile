# Test-only image: a minimal Linux "server" with systemd as PID 1, used by
# deploy/test/agent-install-test.sh (and manual install-panel.sh runs) to exercise the
# panel-served install.sh like on a VM. Never use it for production.
#
#   mkdir -p ctx/extra-ca && docker build -f deploy/test/systemd-host.Dockerfile \
#       --build-arg BASE=mirror.gcr.io/library/debian:12 -t zd-host-debian12 ctx
ARG BASE=mirror.gcr.io/library/debian:12
FROM ${BASE}
# Optional extra trust anchors for package downloads in a TLS-intercepting build
# environment (put *.crt files into extra-ca/ of the build context; empty otherwise).
COPY extra-ca/ /tmp/extra-ca/
RUN set -eu; \
    if ls /tmp/extra-ca/*.crt >/dev/null 2>&1; then \
      if [ -d /etc/pki/ca-trust/source/anchors ]; then cp /tmp/extra-ca/*.crt /etc/pki/ca-trust/source/anchors/ && update-ca-trust; fi; \
      if [ -d /etc/ca-certificates/trust-source/anchors ]; then cp /tmp/extra-ca/*.crt /etc/ca-certificates/trust-source/anchors/ && update-ca-trust; fi; \
    fi; \
    if command -v apt-get >/dev/null 2>&1; then \
      export DEBIAN_FRONTEND=noninteractive; \
      apt-get update; \
      apt-get install -y --no-install-recommends systemd systemd-sysv dbus curl ca-certificates openssl iproute2 procps postgresql-client; \
      if ls /tmp/extra-ca/*.crt >/dev/null 2>&1; then cp /tmp/extra-ca/*.crt /usr/local/share/ca-certificates/ && update-ca-certificates; fi; \
      rm -rf /var/lib/apt/lists/*; \
    elif command -v dnf >/dev/null 2>&1; then \
      dnf install -y --setopt=install_weak_deps=False systemd openssl procps-ng iproute util-linux shadow-utils postgresql; \
      dnf clean all; \
    elif command -v pacman >/dev/null 2>&1; then \
      pacman -Syu --noconfirm --needed systemd openssl curl ca-certificates iproute2 procps-ng postgresql-libs postgresql; \
      pacman -Scc --noconfirm; \
    fi; \
    for u in systemd-logind.service getty.target console-getty.service systemd-firstboot.service; do \
      systemctl mask "$u" >/dev/null 2>&1 || true; \
    done
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
