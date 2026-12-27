#!/bin/sh
# Verifies downloaded ZenitDeck release assets (panel binary, CLI, agent
# releases tarball, ...) before they are installed (docs/INSTALL-AGENT.md):
#
#   1. release.pub must have the expected fingerprint (from an independent
#      source, e.g. the release page or internal documentation),
#   2. SHA256SUMS.sig must be a valid Ed25519 signature of SHA256SUMS,
#   3. every given file must match its SHA256SUMS entry.
#
# Usage:
#   verify-release.sh -f sha256:<hex> [-d <dir>] <file>...
#   -f  expected fingerprint of release.pub (sha256 over the DER encoding,
#       the value install.sh --show-key prints)
#   -d  directory with release.pub, SHA256SUMS, SHA256SUMS.sig and the files
#       (default: current directory)
#
# Requires openssl >= 3.0, sha256sum and awk. Changes nothing; exit code 0
# only if everything verifies.
set -eu

usage() {
	sed -n '2,20p' "$0" >&2
	exit 2
}

die() {
	echo "verify-release: error: $*" >&2
	exit 1
}

expected="" dir="."
while getopts "f:d:" opt; do
	case "$opt" in
	f) expected=$OPTARG ;;
	d) dir=$OPTARG ;;
	*) usage ;;
	esac
done
shift $((OPTIND - 1))
if [ -z "$expected" ] || [ $# -eq 0 ]; then
	usage
fi

case "$expected" in
sha256:*) ;;
*) die "fingerprint must look like sha256:<64 hex>" ;;
esac
expected=$(printf '%s' "$expected" | tr 'A-F' 'a-f')
hex=${expected#sha256:}
[ "${#hex}" -eq 64 ] || die "fingerprint must look like sha256:<64 hex>"
case "$hex" in
*[!0-9a-f]*) die "fingerprint must look like sha256:<64 hex>" ;;
esac

for cmd in openssl sha256sum awk; do
	command -v "$cmd" >/dev/null 2>&1 || die "required command not found: $cmd"
done
case "$(openssl version 2>/dev/null || true)" in
"OpenSSL 0."* | "OpenSSL 1."* | LibreSSL*) die "OpenSSL >= 3.0 is required to verify Ed25519 signatures" ;;
esac

for f in release.pub SHA256SUMS SHA256SUMS.sig; do
	[ -f "$dir/$f" ] || die "$dir/$f missing"
done

actual="sha256:$(openssl pkey -pubin -in "$dir/release.pub" -outform DER | sha256sum | awk '{ print $1 }')"
[ "$actual" = "$expected" ] || die "release.pub has fingerprint $actual, expected $expected"
echo "release key: $actual"

openssl pkeyutl -verify -pubin -inkey "$dir/release.pub" -rawin \
	-in "$dir/SHA256SUMS" -sigfile "$dir/SHA256SUMS.sig" >/dev/null ||
	die "signature of SHA256SUMS is invalid"
echo "SHA256SUMS signature: ok"

status=0
for f in "$@"; do
	name=${f##*/}
	want=$(awk -v n="$name" '$2 == n || $2 == "*" n { print $1; exit }' "$dir/SHA256SUMS")
	if [ -z "$want" ]; then
		echo "$name: not listed in SHA256SUMS" >&2
		status=1
		continue
	fi
	path=$f
	[ -f "$path" ] || path="$dir/$name"
	[ -f "$path" ] || {
		echo "$name: file not found" >&2
		status=1
		continue
	}
	got=$(sha256sum -- "$path" | awk '{ print $1 }')
	if [ "$got" = "$want" ]; then
		echo "$name: ok"
	else
		echo "$name: CHECKSUM MISMATCH" >&2
		status=1
	fi
done
exit "$status"
