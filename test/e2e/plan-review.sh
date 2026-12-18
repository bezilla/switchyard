#!/usr/bin/env bash
#
# The plan-review action against real gateways on this machine. It needs Go and
# python3: no Docker, no account, no pull request. Every comment is a dry run.
#
# One gateway has a stub standing in for a real model. The other has only the
# simulated providers, which is what the first looks like when its real
# providers are down. Set SHOW=1 to print the whole first comment.

set -euo pipefail

PORT="${PORT:-18180}" # and the two after it
SHOW="${SHOW:-}"
root="$(cd "$(dirname "$0")/../.." && pwd)"
tmp="$(mktemp -d)"
pids=()
stop() {
	[ "${#pids[@]}" -eq 0 ] || { kill "${pids[@]}" && wait "${pids[@]}"; } 2>/dev/null || true
	rm -rf "$tmp"
}
trap stop EXIT

die() { printf '\ne2e: %s\n' "$1" >&2; exit 1; }

wait_for() {
	for _ in $(seq 1 100); do
		curl -sf -o /dev/null "$1" && return 0
		sleep 0.1
	done
	die "nothing answered at $1"
}

# Throwaway keys, for gateways that stop with this script.
good="$(openssl rand -hex 32)"
broke="$(openssl rand -hex 32)"
sha() { printf %s "$1" | shasum -a 256 | cut -d' ' -f1; }

# One max_tokens of 600 at this price is over the second key's budget of a
# hundredth of a cent, so its first request spends it.
cat >"$tmp/accounts.json" <<JSON
{ "require_key": true,
  "keys": [
    { "name": "ci", "team": "platform", "sha256": "$(sha "$good")" },
    { "name": "broke", "team": "platform", "sha256": "$(sha "$broke")" } ],
  "budgets": [ { "key": "broke", "limit_usd": 0.0001, "period": "24h", "action": "reject" } ] }
JSON
cat >"$tmp/upstreams.json" <<JSON
[ { "name": "stub", "base_url": "http://127.0.0.1:$PORT/v1", "model": "stub-model", "priority": 1 } ]
JSON
cat >"$tmp/pricing.json" <<JSON
[ { "provider": "stub", "model": "stub-model", "prompt_usd_per_mtok": 1, "completion_usd_per_mtok": 4 } ]
JSON

cd "$root"
go build -o "$tmp/switchyard" ./cmd/switchyard
go build -o "$tmp/plan-review" ./actions/plan-review

python3 test/e2e/stub-upstream.py "$PORT" &
pids+=($!)
wait_for "http://127.0.0.1:$PORT/v1/models"

"$tmp/switchyard" -addr "127.0.0.1:$((PORT + 1))" -rps 0 -accounts "@$tmp/accounts.json" \
	-upstreams "@$tmp/upstreams.json" -pricing "@$tmp/pricing.json" >"$tmp/real.log" 2>&1 &
pids+=($!)
"$tmp/switchyard" -addr "127.0.0.1:$((PORT + 2))" -rps 0 -accounts "@$tmp/accounts.json" >"$tmp/simulated.log" 2>&1 &
pids+=($!)
wait_for "http://127.0.0.1:$((PORT + 1))/metrics"
wait_for "http://127.0.0.1:$((PORT + 2))/metrics"

# review TITLE PORT KEY -- a dry run over the fixture stack.
review() {
	printf '\n=== %s ===\n' "$1"
	env -u GITHUB_STEP_SUMMARY -u GITHUB_ACTIONS \
		PLAN_REVIEW_DRY_RUN=true PLAN_REVIEW_COMMENT_FILE="$tmp/comment.md" PLAN_REVIEW_NAME=staging \
		PLAN_REVIEW_PLANS=actions/plan-review/testdata/stack \
		PLAN_REVIEW_ENDPOINT="http://127.0.0.1:$2" PLAN_REVIEW_API_KEY="$3" "$tmp/plan-review"
	grep -q '^\*\*To check: 2 destroyed' "$tmp/comment.md" || die 'the comment does not lead with the findings'
	! grep -q 'FAKE-' "$tmp/comment.md" || die 'the comment has a value from the plan that it must not'
}

# without WHY -- there are findings, no explanation, and the reason given.
without() {
	grep '^None this time' "$tmp/comment.md" || die 'the comment does not say why there is no explanation'
	grep -q "$1" "$tmp/comment.md" || die "expected the reason to mention: $1"
}

review 'a model answers' "$((PORT + 1))" "$good"
grep -q '^> The orders database' "$tmp/comment.md" || die 'the explanation is missing'
# shellcheck disable=SC2016 # literal backticks
grep -qF '(`stub-model` on `stub`)' "$tmp/comment.md" || die 'the comment does not say who wrote the explanation'
grep 'Not covered' "$tmp/comment.md" || die 'the finding the stub leaves out is not called out'
[ -z "$SHOW" ] || { printf '\n'; cat "$tmp/comment.md"; }

review 'only simulated providers are up' "$((PORT + 2))" "$good"
without 'simulated provider'

review 'the key is wrong' "$((PORT + 1))" "$good-wrong"
without '401'

review 'the budget is spent' "$((PORT + 1))" "$broke" >/dev/null
review 'the budget is spent' "$((PORT + 1))" "$broke"
without 'used up (429)'

printf '\nplan-review: ok\n'
