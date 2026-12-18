# Cost controls

What each request cost, who it was for, and what happens when they run out.

Two optional JSON files configure it. The **pricing** file says what a model
costs. The **accounts** file names the callers and sets their budgets. Either one
can be inline JSON or `@path`, through a flag or an environment variable:

| flag | environment | without it |
|---|---|---|
| `-pricing` | `SWITCHYARD_PRICING` | the built-in table: the simulated providers, and Ollama as free |
| `-accounts` | `SWITCHYARD_ACCOUNTS` | no keys and no budgets; everybody is anonymous |

Both are read once, at startup. An unknown field is an error, and any key
starting with `//` is a comment.

## Try it

```sh
make up
make exhaust-budget
```

`make exhaust-budget` sends one request after another as the demo key
`plan-review`, which may spend a cent every five minutes:

```
 1  200  apex-large $0.0030
 2  200  apex-large $0.0030
 3  200  apex-large $0.0030  X-Switchyard-Budget-Warning: key plan-review has spent $0.0061 of its $0.0100 budget ...
 4  200  apex-large $0.0030  X-Switchyard-Budget-Warning: key plan-review has spent $0.0091 of its $0.0100 budget ...
 5  429
```

Open <http://localhost:3000/d/switchyard-ai-spend>. The load generator is already
spending as three callers: `loadgen-checkout` is warned after about a minute and a
half, `loadgen-batch` is refused after a little over one, and `loadgen-search`
stays inside its budget. `make break-apex` makes the spend rate fall, because the
fallback costs a twelfth as much.

While `loadgen-batch` is being refused, the total on the main dashboard is about
10% lower. That is a budget working, not requests being lost, and availability
does not move. To run the demo with no keys or budgets, use
`SWITCHYARD_ACCOUNTS= make up`.

## Pricing

```json
[
  { "provider": "hosted", "model": "example-model",
    "prompt_usd_per_mtok": 1.00, "completion_usd_per_mtok": 4.00,
    "source": "https://example.com/pricing", "as_of": "2000-01-01" }
]
```

- `provider` is the upstream's `name` and `model` is its configured `model`. A
  `model` of `*` covers every model on that provider; an exact entry wins.
- Prices are US dollars per million tokens. Both are required. Write `0` for free.
- `source` and `as_of` are for whoever has to decide if a price is stale. The
  gateway ignores them.

Your file is layered over the
[built-in table](../internal/provider/pricing.json), and yours wins where both
price the same model. It is the only place prices live: cost routing, metrics,
responses and budgets all read it, and an upstream that still sets `rates` is
refused with a message pointing here.

With compose, put the file in `deploy/pricing/` (there is a
[template](../deploy/pricing/example.json)) and set
`SWITCHYARD_PRICING=@/etc/switchyard/pricing/<file>`.

The repository ships no real vendor's prices. They change, and a stale one looks
exactly like a current one.

### A model with no price

It is **unpriced**, which is never reported as $0:

- a warning in the log at startup
- `switchyard_unpriced_requests_total`, and a panel that turns red
- `"estimated_cost_usd": null` in the response
- no cost series at all, though its tokens are still counted
- last choice under `policy: cost`

Budgets cannot count it. With `require_key` on and a budget that rejects, somebody
is relying on that limit, so the gateway refuses to start until the model has a
price.

## Keys and teams

```json
{
  "require_key": true,
  "keys": [
    { "name": "plan-review", "team": "platform", "sha256": "<64 hex characters>" },
    { "name": "checkout-api", "team": "checkout", "key_env": "CHECKOUT_GATEWAY_KEY" }
  ]
}
```

Make a key and its hash:

```sh
key=$(openssl rand -hex 32)
printf %s "$key" | shasum -a 256
```

Callers send `Authorization: Bearer <key>`, which is what OpenAI client libraries
do with their `api_key`.

The raw key has nowhere to go in the file: it is a SHA-256 hash, or the name of an
environment variable. The hash is fast and unsalted, which is fine for a long
random key and useless for a password, so generate keys rather than choosing
them. The gateway hashes what it is sent, compares digests in constant time and
drops the original. The key is never logged, returned, used as a label, or sent
upstream; an upstream gets only its own `api_key_env` credential.

| the request has | `require_key: false` (default) | `require_key: true` |
|---|---|---|
| a configured key | attributed to its name and team | the same |
| no key, or a scheme other than `Bearer` | attributed to `anonymous` | 401 |
| a key that is not configured | attributed to `unknown` | 401 |

The default keeps a plain `curl` working, and clients that send a placeholder
because their library insists on one. **It also means a caller can avoid a budget
by leaving the key out.** Turn `require_key` on to enforce anything.

`require_key` covers `/v1/chat`, `/v1/chat/completions` and `/v1/models`. It does
not cover `/admin/*` or `/metrics`, which stay open and show team names and spend.
Keep the gateway on a private network either way.

## Budgets

```json
"budgets": [
  { "team": "checkout", "limit_usd": 500, "period": "month", "action": "warn" },
  { "key": "plan-review", "limit_usd": 5, "period": "24h", "action": "reject", "warn_at": 0.8 }
]
```

- **`key` or `team`**, one of them. A team budget covers all of its keys together.
  A request has to fit every budget that applies to it. `anonymous`, `unknown` and
  `loadgen` can have budgets too.
- **`period`** is a duration of at least a minute, or `month`. Periods follow the
  UTC clock: `24h` starts at midnight, `168h` on Monday, `month` on the 1st.
- **`action`** is `warn` or `reject`.
- **`warn_at`** is the fraction of the limit at which warnings start. The default
  is `1`.

**A warning** is an `X-Switchyard-Budget-Warning` header on a normal response, one
per budget. **A rejection** happens before any provider is called:

```
HTTP/1.1 429 Too Many Requests
Retry-After: 235
X-Should-Retry: false

{"error": {"message": "budget exceeded: key plan-review has spent $0.0122 of its $0.0100 budget for this period (5m), which resets at 2030-01-01T12:15:00Z",
           "type": "insufficient_quota", "code": "insufficient_quota"}}
```

`insufficient_quota` is what OpenAI's own API returns when an account is out of
money. `X-Should-Retry` is there because the official clients otherwise retry a
429. `POST /v1/chat` returns the same status and headers with its own body shape,
`{"error": "...", "code": "insufficient_quota"}`.

Every warning and rejection is counted. The log gets one line per budget per
period for each.

**Rejections do not count against availability.** They are not in
`switchyard_requests_total`, which is what the SLO is computed from.

### What a budget does and does not guarantee

**Requests in flight.** The cost of a request is known only when it finishes. So
the gateway holds the most it could cost, which is `max_tokens` at the dearest
price in the routing table, until it does. A request is admitted while spent plus
held is under the limit. The limit can be passed by the one request that crosses
it, and not by a burst. A refusal caused only by held money says so and comes with
`Retry-After: 1`. The price of this is that a large `max_tokens` holds a lot: send
the cap you need.

**Streams that fail or are abandoned** are charged for the tokens generated before
they stopped. If the upstream had not reported usage yet, the count is an
estimate. Attempts a provider refused or timed out on are not charged, even if
the provider bills for them.

**A request that spans two periods** is charged to the one it finishes in.

**A restart forgets.** Spending is kept in memory, so restarting gives every budget
a fresh start. Prometheus keeps the history. For `month` budgets on a gateway that
is redeployed often, treat the limit as a guard against runaways, not as
accounting.

**Replicas do not share.** Each one enforces the limit alone, so three replicas can
spend three times as much. Divide the limit by the replica count.

**Prices are estimates.** Cached-input discounts, batch rates and reasoning tokens
billed but not reported are not modeled. The invoice is the truth.

## The load generator

Its traffic is never attributed to a real key or team. By default it is `loadgen`.
A `synthetic` list splits it up for demos:

```json
"synthetic": [ { "name": "checkout", "share": 5 }, { "name": "batch", "share": 1 } ]
```

These appear as `loadgen-checkout` and `loadgen-batch`, and no key or team can be
given a name starting with `loadgen-`.

In front of a real provider, synthetic traffic costs real money. Set
`SWITCHYARD_RPS=0` and none is ever sent.

## Metrics

| metric | labels |
|---|---|
| `switchyard_cost_usd_total` | `provider`, `model`, `team`, `key_name` |
| `switchyard_tokens_total` | the same, and `kind`: `prompt` or `completion` |
| `switchyard_unpriced_requests_total` | `provider`, `model` |
| `switchyard_budget_limit_usd` | `scope`, `name`, `period` |
| `switchyard_budget_spent_usd` | `scope`, `name`, `period` |
| `switchyard_budget_reserved_usd` | `scope`, `name`, `period` |
| `switchyard_budget_warnings_total` | `scope`, `name`, `period` |
| `switchyard_budget_rejections_total` | `scope`, `name`, `period` |
| `switchyard_auth_rejections_total` | `reason`: `missing` or `unknown` |

`switchyard_cost_usd_total` and `switchyard_tokens_total` are older than this
feature and gained `model`, `team` and `key_name`. A query that aggregates, such as
`sum by (provider) (...)`, is unaffected. One that selects the bare metric now
gets more series.

`model` is the model that answered, not the one the caller asked for. No label
holds anything a caller can choose, so the number of series is bounded by the
config: at most (keys + synthetic callers + 3) × models, twice that for tokens.

`GET /admin/state` has the budgets under `budgets`, and each provider's price under
`rates`.
