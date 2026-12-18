# Running the demo

The long version of the [quickstart](../README.md#quickstart): what each step should
show, what the numbers are, and the HTTP surface underneath.

## The result

`apex` — the fastest and most expensive of three simulated providers — taken
down hard, mid-traffic, with a load generator running:

| | |
|---|---|
| **Failovers** | 290 |
| **Requests dropped** | 0 |
| **Availability held** | 100% |
| **Error budget burned** | 0.00× |

One run of `make e2e`, which asserts these from parsed Prometheus metrics rather
than from log output. Arrival times are random, so the failover count moves by a
few either way between runs; the zero and the 100% do not.

These are the **deterministic simulated demo** — three simulated providers, the
default 10 req/s, the default 30-second request budget — and nothing on the
opt-in real-provider path changes them. They were re-established by running
`make e2e` again on the current build, after the breaker-classification fix
described in
[DESIGN.md](../DESIGN.md#the-caller-giving-up-is-not-a-failure-kind-either): 0
requests dropped and 100% availability across both the break and the heal
window, with apex's rate falling to 2% of its steady state. The failover count
moves between runs, as above; those three do not. Every availability figure
elsewhere in this repository names which of the two paths it came from, because they
are not interchangeable.

The provider comes back on a ramp, not a cliff. Admitted traffic climbs:

```
0.05  →  0.08  →  0.13  →  0.20  →  0.33  →  0.52  →  0.84  →  closed
```

Roughly six seconds of partial traffic before full. A textbook circuit breaker
admits one probe and then closes completely, handing a just-restarted provider
one hundred percent of the load it was failing under. That step is what causes
the second outage. The ramp is the whole point.

## What it looks like

![Grafana mid-failover: the apex traffic band collapses to zero while bargain rises to meet the same total, availability holds at 100% and apex's circuit breaker shows red](images/failover.png)

Apex (green) goes to zero at 10:34:20. Bargain (yellow) rises to meet the same
total — the blue line across the top, which does not dip. Availability stays at
100.000%, the error budget burns at 0.00×, and apex's circuit turns red while
the other two stay green. The red-and-yellow flicker on apex is the breaker
trying recovery on its cooldown and correctly giving up, because apex is still
broken.

Nothing in that image is a mock. It is Grafana reading Prometheus, scraping the
gateway's own OpenTelemetry metrics.

![Grafana breaker admit ratio during recovery: apex drops from 100% to zero when the breaker trips, makes two short failed recovery attempts reaching about 5% and 13% before reopening, then climbs through the middle to 100% and closes](images/grafana-recovery.png)

*The other half of the incident: the `Breaker admit ratio` panel across one break
and recovery of `apex`, synthetic traffic at 10 req/s. The two small humps near
21:18:00 and 21:18:15 are recovery attempts that reopened — the ramp starting,
failing its ratio check and backing off — and the final climb is the one that
survived to closed. Prometheus scrapes every 5s and a full ramp finishes in about
6.3s, so a dashboard can only ever resolve a point or two inside it; the exact
ladder is in the state diagram below, read from the code.*

## Break it, heal it

```sh
make up
```

Builds and starts the stack detached, then prints where everything is. About ten
seconds to a serving gateway; the dashboard has a line to draw at roughly twenty
and looks like a graph by forty. (`docker compose up` works too, but it holds the
terminal, and every step below wants a prompt.)

Open <http://localhost:3000>. No login — the dashboard is the home page and
traffic is already flowing. Give it thirty seconds to fill in, then run these in
order:

> Ports 3000 and 8080 are the two most contended on a developer machine. If
> either is taken, set `GRAFANA_PORT`, `SWITCHYARD_PORT` or `PROMETHEUS_PORT`
> and the make targets will follow:
> `SWITCHYARD_PORT=8090 make up` then `make state SWITCHYARD_PORT=8090`.

```sh
make break-apex     # apex starts returning 503s
```

Watch the traffic panel: the apex band collapses, bargain rises to meet the same
total, the total does not dip. Availability holds. The **estimated spend rate**
panel *drops*, because bargain is a twelfth the price — the incident is cheaper
than the steady state. Time to first token gets worse, from ~90 ms to ~520 ms.
That is what the availability cost.

```sh
make heal-apex      # apex answers again
```

Watch **breaker admit ratio** climb through the middle before closing. That is
the ramp above, live.

`heal-apex` also switches on `-probe-early-recovery`, which lets two passing
health probes cut short a cooldown that has backed off to tens of seconds. It is
**off by default** — a probe is cheap and shallow where a real request is
neither, so a dependency can pass probes while failing traffic. The demo turns it
on so the heal happens on the timescale of someone watching;
[DESIGN.md](../DESIGN.md) has the argument for why you might not want it.

## The loop: watch one request change hands

The dashboard shows failover in aggregate, which is how you watch a fleet and
not how you understand a single request. This walks one request at a time.

![Terminal recording: one request returns the header X-Switchyard-Provider apex, then make break-apex injects a 503 into apex, then the identical request returns X-Switchyard-Provider bargain with X-Switchyard-Failovers 1](images/demo-loop.gif)

*A real recording, unedited: the same request before and after `make break-apex`.
`ask` is one `POST /v1/chat` printing only the `X-Switchyard-*` response headers.
Nothing changes on the client between the two calls — the provider does.*

```sh
make demo
```

It asks, reads which provider answered, breaks **that** provider, and asks
again with the same prompt — so the interesting part is not a claim in a README,
it is two headers that disagree.

By hand, it is three curls. Ask once, and read the headers:

```sh
curl -sS -D - -o /dev/null -X POST localhost:8080/v1/chat \
  -H 'content-type: application/json' \
  -d '{"prompt":"hello","max_tokens":24}' | grep -i '^x-switchyard'
```

```
X-Switchyard-Failovers: 0
X-Switchyard-Policy: failover
X-Switchyard-Provider: apex
```

`apex` answered on the first try. Now break exactly that provider:

```sh
curl -sS -X POST localhost:8080/admin/inject \
  -H 'content-type: application/json' \
  -d '{"provider":"apex","mode":"error","rate":1}'
```

```json
{"injection": {"mode": "error", "rate": 1}, "provider": "apex"}
```

Send the **identical** request again — same prompt, same flags, nothing changed
on the client:

```sh
curl -sS -D - -o /dev/null -X POST localhost:8080/v1/chat \
  -H 'content-type: application/json' \
  -d '{"prompt":"hello","max_tokens":24}' | grep -i '^x-switchyard'
```

```
X-Switchyard-Failovers: 1
X-Switchyard-Policy: failover
X-Switchyard-Provider: bargain
```

Still HTTP 200. A different provider, and a failover count that went up. The
caller never saw the 503, because the response header is written only after some
provider has accepted the request — until the first byte goes out, the gateway is
still free to change its mind. That ordering is the whole trick, and it is also
why mid-stream failover is a genuinely harder problem: see [ROADMAP.md](../ROADMAP.md).

The end of the stream carries the same decision, for a client that would rather
parse the body than the headers:

```sh
curl -sS -N -X POST localhost:8080/v1/chat \
  -H 'content-type: application/json' \
  -d '{"prompt":"hello","max_tokens":24}' | tail -1
```

```
data: {"completion_tokens":24,"estimated_cost_usd":0.0000305,"failovers":1,
       "model":"bargain-mini","policy":"failover","prompt_tokens":2,"provider":"bargain","ttft_ms":834}
```

`make reset` puts everything back.

## The rest of the controls

```sh
make ratelimit-bargain   # a healthy provider shedding load; its breaker stays closed
make slow-apex           # 12x slower and still passing health checks
make spike-traffic       # 45 rps: find the edge of the failover capacity
make policy-cost         # route cheapest-first instead of primary-first
make state               # current routing and health state, as JSON
make ask                 # send one request and watch tokens stream
make exhaust-budget      # spend one key's budget: served, warned, refused
make reset               # everything back to healthy
make down
```

`make spike-traffic` combined with `make break-apex` is the honest one:
availability *falls*. Failover cannot conjure capacity the surviving providers
never had. The default load sits under that line deliberately — see
[DESIGN.md](../DESIGN.md).

## Without the stack

```sh
go run ./cmd/switchyard      # gateway on :8080, traffic flowing
```

Responses stream as server-sent events, and the headers name the decision:

```
X-Switchyard-Provider: apex
X-Switchyard-Policy: failover
X-Switchyard-Failovers: 0
```

The make targets above are thin wrappers over this HTTP surface:

| endpoint | what it does |
|---|---|
| `POST /v1/chat` | streams a completion; response headers name the provider chosen |
| `POST /v1/chat/completions` | the OpenAI-compatible shape, non-streaming; same routing, same headers |
| `GET /v1/models` | the routable providers, in the shape a client library expects |
| `GET /metrics` | Prometheus exposition |
| `GET /admin/state` | routing, breaker and health state as JSON |
| `POST /admin/inject` | `{"provider":"apex","mode":"error\|ratelimit\|slow\|healthy","rate":1}` |
| `POST /admin/policy` | `{"policy":"failover\|cost"}` |
| `POST /admin/traffic` | `{"rps":45}` |
| `POST /admin/recovery` | `{"probe_early_recovery":true}` |
| `GET /healthz`, `GET /readyz` | process liveness; whether any provider can serve |

None of these are authenticated by default. Gateway keys can be required on the
`/v1` endpoints ([cost controls](cost-controls.md#keys-and-teams)); the admin
endpoints never are, which is reason enough not to expose this anywhere public.

## The OpenAI-compatible endpoint

```sh
curl -sS localhost:8080/v1/chat/completions   -H 'content-type: application/json'   -d '{"model":"default","messages":[{"role":"user","content":"hello"}],"max_tokens":60}'
```

The response is the shape a client library expects, plus the routing decision in
both the headers and the body:

```json
{ "object": "chat.completion",
  "choices": [{ "index": 0, "message": {"role": "assistant", "content": "..."},
                "finish_reason": "stop" }],
  "usage": {"prompt_tokens": 52, "completion_tokens": 60, "total_tokens": 112},
  "switchyard": {"provider": "ollama", "policy": "failover", "failovers": 0,
                 "model": "qwen2.5:0.5b", "estimated_cost_usd": 0} }
```

**It does not stream, and it says so.** A request carrying `"stream": true` is
refused with a 400 that names `POST /v1/chat` — which does stream — rather than
quietly returning one object at the end. The danger of a half-compatible
endpoint is not the missing half, it is a caller that asks for something, appears
to be given it, and finds out later: a client that wanted tokens as they were
made and got a single blob has been misled about latency, about memory, and
about what the gateway's failover guarantee covered on its behalf. Streaming here
is a [v0.3 item](../ROADMAP.md) that waits on the same question v0.3 has to answer.

## How it works

Three simulated providers, each making a different tradeoff, because a gateway
choosing between equivalent upstreams is not making a decision worth watching:

| provider | first token | price / Mtok | how it fails |
|---|---|---|---|
| `apex` | ~90 ms | $3 in / $15 out | rarely, and then completely |
| `bargain` | ~520 ms | $0.25 in / $1.25 out | 429s past 14 req/s |
| `local` | ~210 ms | free | refuses once its 6 slots are full |

Three ideas do the work:

**Failover happens before the first token.** Every way a provider can refuse is
surfaced from `Start`, before a stream exists. Until the first byte reaches the
client the gateway can silently try someone else; after that it cannot, and no
architecture changes that without abandoning streaming.

**A 429 is not ill health.** A rate-limited provider is working correctly and
shedding load. If 429s tripped its breaker, the breaker would keep traffic away,
the 429s would stop, and nothing would ever say it was safe to come back. Rate
limits and capacity refusals trigger failover without counting against health.

![Circuit breaker state machine: Closed trips to Open at a failure ratio of 0.5 over at least 8 requests; Open admits nothing and serves a cooldown that doubles per failed recovery up to 60s; Recovering admits a growing fraction from 0.05 multiplied by 1.6 every 900ms through 0.08, 0.13, 0.20, 0.33, 0.52 and 0.84 before closing; unavailable and timeout count against health while rate limited and capacity do not](images/breaker-state-machine.svg)

*The three states, the admit ladder as the code computes it, and which failure
classes are allowed to open a circuit. See [DESIGN.md](../DESIGN.md#recovery-is-gradual).*

**Health probes break the breaker's circularity.** A breaker that learns only
from traffic cannot notice that a provider it is avoiding has recovered — it
stopped sending the traffic that would tell it. Probes run out of band, on every
provider, whether or not it is carrying load.
