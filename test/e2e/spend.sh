#!/usr/bin/env bash
#
# Cost controls against a running stack: spend is attributed, one key's budget
# goes from served to warned to refused, and every query on the AI spend
# dashboard finds data. failover.sh runs this before it stops the stack, so CI
# pays for starting one stack rather than two.

set -uo pipefail

GATEWAY="${GATEWAY:-http://localhost:8080}"
PROM="${PROM:-http://localhost:9090}"
here="$(cd "$(dirname "$0")" && pwd)"
DASHBOARD="$here/../../deploy/grafana/dashboards/ai-spend.json"

die() { printf '\ne2e: %s\n' "$1" >&2; exit 1; }

# value QUERY -- the first sample of an instant query, or nothing.
value() {
	curl -sf --get "$PROM/api/v1/query" --data-urlencode "query=$1" |
		python3 -c 'import json,sys; r=json.load(sys.stdin)["data"]["result"]; print(r[0]["value"][1] if r else "")'
}

# The gateway's own counter, because Prometheus is up to a scrape behind.
rejections() {
	curl -sf "$GATEWAY/metrics" |
		awk '/^switchyard_budget_rejections_total\{.*name="plan-review"/ { print int($NF) }'
}
failed_requests() {
	curl -sf "$GATEWAY/metrics" |
		awk '/^switchyard_requests_total\{.*outcome="(no_provider|stream_error)"/ { n += $NF } END { print n + 0 }'
}

printf '\n=== spending one budget ===\n'
before="$(rejections)"
failed_before="$(failed_requests)"
[ -n "$before" ] || die 'the gateway has no plan-review budget; is it running with the demo accounts?'
out="$(GATEWAY="$GATEWAY" bash "$here/../../scripts/exhaust-budget.sh")" || die 'the budget was never enforced'
printf '%s\n' "$out"
# The budget resets on the clock, so a run that straddles the boundary starts
# over. It still has to end in a refusal, and to have warned before it.
[[ "$out" == *X-Switchyard-Budget-Warning* ]] || die 'the budget refused a request without warning about it first'
[[ "$out" == *insufficient_quota* ]] || die 'the refusal is not the error an OpenAI client looks for'
after="$(rejections)"
[ "$after" -gt "$before" ] || die "the rejection counter did not move: $before, then $after"
printf 'rejections: %s, then %s\n' "$before" "$after"
printf 'failed requests over the same time: %s\n' "$(( $(failed_requests) - failed_before ))"

# Two scrapes, so the counters above have a rate in Prometheus.
sleep 12

printf '\n=== spend, through prometheus ===\n'
teams="$(value 'count(sum by (team) (switchyard_cost_usd_total) > 0)')"
models="$(value 'count(sum by (model) (switchyard_tokens_total) > 0)')"
unpriced="$(value 'sum(switchyard_unpriced_requests_total)')"
printf '  teams that spent money: %s\n  models that used tokens: %s\n  unpriced requests: %s\n' "$teams" "$models" "$unpriced"
[ "${teams:-0}" -ge 4 ] || die "expected platform and the three loadgen callers to have spent something"
[ "${models:-0}" -ge 2 ] || die "expected at least two models with traffic"
[ "$unpriced" = "0" ] || die "every model in the demo has a price, and $unpriced requests went unpriced"

printf '\n=== every panel on the AI spend dashboard ===\n'
python3 - "$DASHBOARD" "$PROM" <<'PY' || die 'a panel on the AI spend dashboard has no data'
import json, sys, urllib.parse, urllib.request
dashboard, prom = sys.argv[1:]
empty = 0
for panel in json.load(open(dashboard))["panels"]:
    for target in panel.get("targets", []):
        # What Grafana substitutes at a 5s scrape interval and the default range.
        q = target["expr"].replace("$__rate_interval", "20s").replace("$__range", "15m")
        url = prom + "/api/v1/query?" + urllib.parse.urlencode({"query": q})
        result = json.load(urllib.request.urlopen(url))["data"]["result"]
        empty += not result
        top = max((float(r["value"][1]) for r in result), default=float("nan"))
        print(f'  {"ok   " if result else "EMPTY"} {panel["title"]:<34} {len(result)} series, highest {top:.4g}')
sys.exit(1 if empty else 0)
PY
