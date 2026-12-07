#!/usr/bin/env bash
# make-release-assets.sh - assemble a release asset directory like the release
# workflow does (panel, CLI, agent binaries, agent releases tarball, panel deploy
# bundle, combined signed SHA256SUMS), signed with the local dev key. Test only.
#
# Usage (from the repository root, after "make build-panel-release build-cli-release release-dir"):
#   deploy/test/make-release-assets.sh VERSION OUT_DIR
set -euo pipefail

[ "$#" -eq 2 ] || { echo "usage: $0 VERSION OUT_DIR" >&2; exit 2; }
version=$1 out=$2
dist=${DIST_DIR:-dist}
key=${RELEASE_KEY:-.dev/release-key/release.key}
pub=${RELEASE_PUB:-.dev/release-key/release.pub}

rm -rf -- "$out"
mkdir -p -- "$out"
cp "$dist"/zenitdeck-panel-linux-* "$dist"/zenitdeck-cli-* "$out"/
cp "$dist/releases/agent/$version"/zenitdeck-agent-linux-* "$out"/
cp "$pub" "$out/release.pub"
tar --owner=0 --group=0 --numeric-owner -C "$dist/releases" -czf "$out/zenitdeck-agent-releases-$version.tar.gz" .
deploy/release/make-panel-deploy-bundle.sh "$out/zenitdeck-panel-deploy-$version.tar.gz"
deploy/release/sign-release-assets.sh -d "$out" -s "$dist/zenitdeck-release-sign" -p "$pub" -k "$key"
printf 'fingerprint: sha256:%s\n' "$(openssl pkey -pubin -in "$pub" -outform DER | sha256sum | awk '{print $1}')"
