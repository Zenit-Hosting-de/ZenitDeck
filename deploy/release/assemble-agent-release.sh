#!/usr/bin/env bash
# Assembles a signed agent release in the directory layout the panel serves from its
# releases_dir (panel.json) and that install.sh / agent self-update expect:
#
#   <releases>/release.pub
#   <releases>/agent/latest                       text file: the newest version
#   <releases>/agent/<version>/zenitdeck-agent-linux-<arch>
#   <releases>/agent/<version>/zenitdeck-agent-linux-<arch>.sig
#   <releases>/agent/<version>/SHA256SUMS
#   <releases>/agent/<version>/SHA256SUMS.sig
#
# Used by `make release-dir` (dev key) and .github/workflows/release.yml (release key).
#
# Usage:
#   assemble-agent-release.sh -o <releases-dir> -v <version> -s <release-sign-binary> \
#       [-k <private-key-file>] -p <public-key-file> [-n] <agent-binary>...
#   -k  private key file (base64 seed from `zenitdeck-release-sign keygen`); without
#       -k the signer reads the key from $ZENITDECK_RELEASE_KEY (CI secret)
#   -p  PEM public key; signatures are verified against it and it is published
#   -n  do not update agent/latest
set -euo pipefail

usage() { sed -n '2,20p' "$0" >&2; exit 2; }

out="" version="" signer="" key="" pub="" update_latest=1
while getopts "o:v:s:k:p:n" opt; do
	case "$opt" in
	o) out=$OPTARG ;;
	v) version=$OPTARG ;;
	s) signer=$OPTARG ;;
	k) key=$OPTARG ;;
	p) pub=$OPTARG ;;
	n) update_latest=0 ;;
	*) usage ;;
	esac
done
shift $((OPTIND - 1))
[[ -n $out && -n $version && -n $signer && -n $pub && $# -gt 0 ]] || usage

# Versions end up in URLs and paths: allow only a conservative character set.
if [[ ! $version =~ ^v?[0-9A-Za-z][0-9A-Za-z.+_-]*$ ]]; then
	echo "invalid version: $version" >&2
	exit 1
fi

dir="$out/agent/$version"
mkdir -p "$dir"
find "$dir" -mindepth 1 -maxdepth 1 -type f -delete

names=()
for bin in "$@"; do
	name=$(basename "$bin")
	[[ $name =~ ^zenitdeck-agent-[a-z0-9]+-[a-z0-9]+$ ]] || { echo "unexpected artifact name: $name" >&2; exit 1; }
	install -m 0755 "$bin" "$dir/$name"
	names+=("$name")
done

(
	cd "$dir"
	sha256sum "${names[@]}" >SHA256SUMS
)

files=()
for name in "${names[@]}" SHA256SUMS; do files+=("$dir/$name"); done
# Writes <file>.sig next to every file.
if [[ -n $key ]]; then
	"$signer" sign -key-file "$key" "${files[@]}"
else
	"$signer" sign "${files[@]}" # key from $ZENITDECK_RELEASE_KEY
fi
# Fail early if the -p public key does not belong to the signing key (-k or
# $ZENITDECK_RELEASE_KEY); release.yml derives it from the RELEASE_SIGNING_KEY secret.
"$signer" verify -public "$pub" "${files[@]}"

install -m 0644 "$pub" "$out/release.pub"
if [[ $update_latest == 1 ]]; then
	echo "$version" >"$out/agent/latest"
fi
echo "agent release $version assembled in $dir"
