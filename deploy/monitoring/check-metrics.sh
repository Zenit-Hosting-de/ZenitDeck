#!/usr/bin/env bash
# Prüft, dass jede in den Alarmregeln und im Grafana-Dashboard verwendete
# Metrik im Panel-Code wirklich definiert ist (docs/monitoring.md).
#
#   deploy/monitoring/check-metrics.sh
#
# Metriken des Panels entstehen als Namespace "zenitdeck" + Name
# (prometheus.*Opts{Namespace: ..., Name: "..."}, BuildFQName oder die
# telemetry-Helfer f.counterVec("...") oder namespace+"_name"), einige auch
# mit vollem Namen.
# Für jede Metrik wird deshalb nach dem Kurz- oder Vollnamen als
# Go-String-Literal in panel/internal gesucht. Histogramm-Suffixe
# (_bucket/_sum/_count) werden entfernt. up, go_* und process_* stammen von
# Prometheus bzw. den registrierten Go-/Process-Collectors.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../.." && pwd)"
src="$root/panel/internal"

files=("$here"/prometheus/rules/*.yml "$here"/grafana/dashboards/*.json)

names="$(grep -ohE '\b(zenitdeck_[a-z0-9_]+|go_[a-z0-9_]+|process_[a-z0-9_]+|up)\b' "${files[@]}" | sort -u)"

# Go-Quellen ohne Tests, einmal eingelesen.
code="$(find "$src" -name '*.go' ! -name '*_test.go' -print0 | xargs -0 cat)"

has_literal() { grep -qF "\"$1\"" <<<"$code"; }

missing=0
checked=0
while IFS= read -r name; do
	[ -n "$name" ] || continue
	checked=$((checked + 1))
	case "$name" in
	up) continue ;;
	go_* | process_*)
		if grep -qF 'collectors.NewGoCollector' <<<"$code" && grep -qF 'collectors.NewProcessCollector' <<<"$code"; then
			continue
		fi
		echo "FEHLT: $name (Go-/Process-Collector nicht registriert)" >&2
		missing=$((missing + 1))
		continue
		;;
	esac
	base="$name"
	for suffix in _bucket _sum _count; do
		case "$base" in
		*"$suffix")
			cand="${base%"$suffix"}"
			if has_literal "$cand" || has_literal "${cand#zenitdeck_}"; then base="$cand"; fi
			;;
		esac
	done
	short="${base#zenitdeck_}"
	if has_literal "$base" || has_literal "$short" || has_literal "_$short"; then continue; fi
	# Pool-Statistiken: BuildFQName(namespace, "db_pool", name).
	case "$short" in
	db_pool_*) if has_literal "${short#db_pool_}" && grep -qF '"db_pool"' <<<"$code"; then continue; fi ;;
	esac
	echo "FEHLT: $name" >&2
	missing=$((missing + 1))
done <<<"$names"

if [ "$missing" -gt 0 ]; then
	echo "$missing von $checked Metriknamen nicht im Code gefunden" >&2
	exit 1
fi
echo "OK: alle $checked Metriknamen im Code gefunden"
