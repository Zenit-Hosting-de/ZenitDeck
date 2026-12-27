#!/usr/bin/env bash
# api-smoke.sh - log in to a freshly installed panel through the public Connect
# JSON API like the browser does (same Origin, session cookie, mandatory TOTP)
# and optionally create an enrollment token or list servers. Test only.
#
# Usage:
#   ZD_URL=https://panel.zdtest:8080 ZD_CACERT=ca.pem ZD_USER=alice \
#   ZD_PASSWORD=... ZD_TOTP_SECRET=BASE32 [ZD_RESOLVE=panel.zdtest:8080:127.0.0.1] \
#   api-smoke.sh login|enroll-token|servers|cross-origin [JAR]
#   api-smoke.sh rpc Service/Method JSON [JAR]   any Connect call with the session
set -euo pipefail
umask 077

: "${ZD_URL:?}" "${ZD_CACERT:?}"
cmd=${1:?command}
if [ "$cmd" = rpc ]; then
	method=${2:?Service/Method} body=${3:?JSON}
	shift 2
fi
jar=${2:-${TMPDIR:-/tmp}/zd-api.jar}
curl_args=(-sS --fail-with-body --proto '=https' --proto-redir '=https' --tlsv1.2 --cacert "$ZD_CACERT" -b "$jar" -c "$jar"
	-H 'Content-Type: application/json' -H "Origin: $ZD_URL" -H 'Sec-Fetch-Site: same-origin')
[ -n "${ZD_RESOLVE:-}" ] && curl_args+=(--resolve "$ZD_RESOLVE")

rpc() { # rpc Service/Method JSON
	printf '%s' "$2" | curl "${curl_args[@]}" -X POST --data-binary @- "$ZD_URL/zenitdeck.api.v1.$1"
}
totp() {
	ZD_TOTP_ARG="$1" python3 -I -c 'import base64,hmac,hashlib,os,struct,time
s=os.environ["ZD_TOTP_ARG"]
k=base64.b32decode(s.upper()+"="*(-len(s)%8))
m=hmac.new(k,struct.pack(">Q",int(time.time())//30),hashlib.sha1).digest()
o=m[-1]&15
print("%06d"%((struct.unpack(">I",m[o:o+4])[0]&0x7fffffff)%1000000))'
}

case "$cmd" in
login)
	: "${ZD_USER:?}" "${ZD_PASSWORD:?}" "${ZD_TOTP_SECRET:?}"
	rm -f -- "$jar"
	body=$(python3 -I -c 'import json,os,sys; print(json.dumps({"username":sys.argv[1],"password":os.environ["ZD_PASSWORD"]}))' "$ZD_USER")
	echo "Login: $(rpc AuthService/Login "$body")"
	echo "VerifyTotp: $(rpc AuthService/VerifyTotp "{\"code\":\"$(totp "$ZD_TOTP_SECRET")\"}")"
	echo "Me: $(rpc AuthService/Me '{}')"
	;;
enroll-token)
	rpc ServerService/CreateEnrollToken "{\"name\":\"${ZD_SERVER_NAME:-}\",\"ttlSeconds\":3600}"
	;;
servers)
	rpc ServerService/ListServers '{}'
	;;
rpc)
	rpc "$method" "$body"
	;;
cross-origin)
	# Must be rejected with 403 (SameOrigin middleware).
	cross_args=(-sS -o /dev/null -w '%{http_code}' --proto '=https' --proto-redir '=https' --tlsv1.2
		--cacert "$ZD_CACERT" -b "$jar" -H 'Content-Type: application/json' -H 'Origin: https://evil.example')
	[ -n "${ZD_RESOLVE:-}" ] && cross_args+=(--resolve "$ZD_RESOLVE")
	code=$(curl "${cross_args[@]}" -X POST --data-binary '{}' "$ZD_URL/zenitdeck.api.v1.AuthService/Me")
	echo "cross-origin POST: HTTP $code"
	[ "$code" = 403 ]
	;;
*) echo "unknown command $cmd" >&2; exit 2 ;;
esac
