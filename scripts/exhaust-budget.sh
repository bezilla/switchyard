#!/usr/bin/env bash
#
# Spend one key's budget by hand: the same request over and over, as the demo
# key plan-review, until the gateway says no.
#
# It goes to /v1/chat/completions because that is the endpoint an existing
# client would be pointed at, and the refusal is the one that client would see.

set -uo pipefail

GATEWAY="${GATEWAY:-http://localhost:8080}"
# Published in deploy/accounts/demo.json. Not a secret.
KEY="${KEY:-switchyard-demo-key-plan-review}"
MAX="${MAX:-20}"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

for i in $(seq 1 "$MAX"); do
	status="$(curl -sS -o "$tmp/body" -D "$tmp/headers" -w '%{http_code}' \
		-X POST "$GATEWAY/v1/chat/completions" \
		-H "Authorization: Bearer $KEY" -H 'content-type: application/json' \
		-d '{"messages":[{"role":"user","content":"Summarize this plan: one database is replaced."}],"max_tokens":200}')" ||
		{ echo "exhaust-budget: could not reach $GATEWAY" >&2; exit 1; }

	if [ "$status" = "429" ]; then
		printf '%2d  %s\n\n' "$i" "$status"
		grep -iE '^(retry-after|x-should-retry):' "$tmp/headers" | tr -d '\r'
		python3 -m json.tool "$tmp/body" 2>/dev/null || cat "$tmp/body"
		exit 0
	fi
	[ "$status" = "200" ] || { echo "exhaust-budget: unexpected status $status" >&2; cat "$tmp/body" >&2; exit 1; }

	cost="$(python3 -c 'import json,sys; s=json.load(open(sys.argv[1]))["switchyard"]; c=s["estimated_cost_usd"]; print(s["model"], "unpriced" if c is None else "$%.4f" % c)' "$tmp/body")"
	warning="$(grep -i '^x-switchyard-budget-warning:' "$tmp/headers" | tr -d '\r')"
	printf '%2d  %s  %s  %s\n' "$i" "$status" "$cost" "$warning"
done

echo "exhaust-budget: still served after $MAX requests; is this key budgeted?" >&2
exit 1
