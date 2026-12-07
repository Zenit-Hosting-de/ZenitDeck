#!/usr/bin/env bash
# Writes one SHA256SUMS over all release assets in a directory and signs it
# (raw Ed25519, SHA256SUMS.sig) with the release key, so operators can verify
# every downloaded asset (panel, CLI, agent, releases tarball, image reference)
# against release.pub (docs/RELEASES.md, docs/INSTALL-AGENT.md):
#
#   openssl pkeyutl -verify -pubin -inkey release.pub -rawin -in SHA256SUMS -sigfile SHA256SUMS.sig
#   sha256sum -c --ignore-missing SHA256SUMS
#
# Usage:
#   sign-release-assets.sh -d <assets-dir> -s <release-sign-binary> -p <public-key-file> [-k <private-key-file>]
#   -k  private key file (base64 seed); without -k the signer reads $ZENITDECK_RELEASE_KEY (CI secret)
#
# Existing *.sig files, SHA256SUMS* and release.pub are not listed. The agent
# release keeps its own agent/<version>/SHA256SUMS used by install.sh.
set -euo pipefail

usage() {
	sed -n '2,16p' "$0" >&2
	exit 2
}

dir="" signer="" pub="" key=""
while getopts "d:s:p:k:" opt; do
	case "$opt" in
	d) dir=$OPTARG ;;
	s) signer=$OPTARG ;;
	p) pub=$OPTARG ;;
	k) key=$OPTARG ;;
	*) usage ;;
	esac
done
shift $((OPTIND - 1))
[[ -n $dir && -n $signer && -n $pub && $# -eq 0 ]] || usage
[[ -d $dir ]] || {
	echo "not a directory: $dir" >&2
	exit 1
}

names=()
while IFS= read -r -d '' f; do
	name=${f##*/}
	case "$name" in
	SHA256SUMS | SHA256SUMS.* | *.sig | release.pub) continue ;;
	esac
	names+=("$name")
done < <(find "$dir" -mindepth 1 -maxdepth 1 -type f -print0 | sort -z)
[[ ${#names[@]} -gt 0 ]] || {
	echo "no assets in $dir" >&2
	exit 1
}

(
	cd "$dir"
	sha256sum -- "${names[@]}" >SHA256SUMS
)

if [[ -n $key ]]; then
	"$signer" sign -key-file "$key" "$dir/SHA256SUMS"
else
	"$signer" sign "$dir/SHA256SUMS"
fi
"$signer" verify -public "$pub" "$dir/SHA256SUMS"
echo "signed SHA256SUMS over ${#names[@]} assets in $dir"
