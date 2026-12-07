# Test-only: the runtime stage of deploy/docker/panel.Dockerfile, but with a panel
# binary built beforehand (make build-panel-release). Used by the install tests
# where the full multi-stage build cannot download Go modules. Context: dist/,
# prepared with: mkdir -p dist/rootfs/var/lib/zenitdeck/releases dist/rootfs/etc/zenitdeck
#
#   docker build -f deploy/test/panel-prebuilt.Dockerfile -t zenitdeck-panel:test dist
FROM gcr.io/distroless/static-debian12:nonroot
ARG TARGETARCH=amd64
COPY zenitdeck-panel-linux-${TARGETARCH} /usr/local/bin/zenitdeck-panel
COPY --chown=65532:65532 rootfs/var/lib/zenitdeck /var/lib/zenitdeck
COPY rootfs/etc/zenitdeck /etc/zenitdeck
USER 65532:65532
EXPOSE 8080 8443
VOLUME ["/var/lib/zenitdeck"]
ENTRYPOINT ["/usr/local/bin/zenitdeck-panel"]
CMD ["serve"]
