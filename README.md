# Switchyard

[![CI](https://github.com/bezilla/switchyard/actions/workflows/ci.yml/badge.svg)](https://github.com/bezilla/switchyard/actions/workflows/ci.yml)

An AI provider gateway in Go: policy routing, failover, circuit breaking, and
Grafana dashboards that show all three working.

![Grafana mid-failover: the apex traffic band collapses to zero while bargain rises to meet the same total, availability holds at 100% and apex's circuit breaker shows red](docs/images/failover.png)

*The primary provider, `apex`, is taken down mid-traffic. `bargain` picks up the
load, availability holds, and the breaker opens. This is Grafana reading the
gateway's own metrics.*

The default providers are **simulated**, so a failure can be injected on demand
and repeated. An opt-in profile puts a real model, running locally, behind the
same router.

In one run of `make e2e`, with `apex` down under load: 290 failovers, 0 requests
dropped, 100% availability. The test asserts on Prometheus metrics and runs in CI.

## Quickstart

Needs Docker with Compose.

```sh
make up            # gateway, Prometheus, Grafana; traffic starts on its own
make break-apex    # apex returns 503s; traffic moves to bargain
make heal-apex     # apex comes back on a ramp
make down
```

Open <http://localhost:3000> (no login) and give it thirty seconds to fill in.
If a port is taken, set `GRAFANA_PORT`, `SWITCHYARD_PORT` or `PROMETHEUS_PORT`.

`make demo` follows a single request from one provider to another. The
[demo walkthrough](docs/demo.md) covers every control and endpoint.

## Architecture

![Routing architecture: a client sends one POST to the gateway, which orders candidates by policy, asks each breaker whether to admit, and calls Start; apex refuses with unavailable, bargain accepts, and only then are the response headers written naming bargain and one failover](docs/images/routing-architecture.svg)

- **Routing.** Policy orders the candidates: primary-first or cheapest-first.
- **Failover.** A provider can refuse at any point before the first token, and the
  gateway tries the next one. Once bytes reach the client, it no longer can.
- **Circuit breaking.** Errors and timeouts open the circuit. A 429 fails over
  without counting against health, because a provider shedding load is working.
- **Recovery.** A healed provider gets 5% of its traffic, then climbs to 100% over
  about six seconds instead of taking the full load at once.
- **Telemetry.** OpenTelemetry metrics and spans. Dashboards are provisioned from
  [checked-in JSON](deploy/grafana/dashboards/switchyard.json).

| path | what is there |
|---|---|
| `internal/router` | candidate ordering, failover, health probes |
| `internal/breaker` | the circuit breaker and its recovery ramp |
| `internal/provider` | simulated providers and the OpenAI-compatible adapter |
| `internal/accounts` | gateway keys, teams and budgets |
| `internal/server` | the HTTP API |
| `actions/plan-review` | the plan review GitHub Action |
| `test/e2e` | breaks a provider and asserts on the metrics |

[DESIGN.md](DESIGN.md) has the decisions and the alternatives that lost.

## A real model

```sh
make up-ollama     # adds a local model as the primary provider
make break-ollama  # stops its container; traffic fails over
```

No account or API key, but the Ollama image is about 7 GB. The adapter works with
any OpenAI-compatible endpoint. See [docs/real-model.md](docs/real-model.md).

## Cost controls

Every request is priced by provider and model, and counted against a team. Budgets
warn, or refuse the request before a provider is called.

```sh
make exhaust-budget   # one demo key: served, then warned, then refused
```

The [AI spend dashboard](http://localhost:3000/d/switchyard-ai-spend) shows where the
money went. [docs/cost-controls.md](docs/cost-controls.md) covers pricing, gateway
keys, and what a budget does not guarantee.

## Plan review

[`actions/plan-review`](actions/plan-review/README.md) is a GitHub Action that uses
the gateway. It comments on a pull request with what an OpenTofu or Terraform plan
destroys, opens up or grants. Fixed rules find those; the model only explains them.

```sh
make plan-review      # fixture plans, a local gateway, a stub for the model
```

## Scope

This demonstrates routing behavior. It is not a production gateway.

- **Keys are optional, and only on the `/v1` endpoints.** Nothing protects the admin
  endpoints that break things. Keep it off public networks.
- **Simulated latency, failures and prices are plausible, not measured.** Cost
  panels are right about direction and wrong about dollars.
- **No mid-stream failover, retry budgets or multi-tenancy.**
- **10 req/s is a demo load**, not a throughput claim.
- **No custom frontend, vendor SDKs or Kubernetes mode.**

[ROADMAP.md](ROADMAP.md) covers what comes next.

## Development

```sh
make init      # once per clone: installs the pre-push gate
make check     # vet, lint, race tests, identity
make e2e       # full stack, injected failure, assertions from metrics
```

Issues are welcome; outside pull requests are not merged here.
[CONTRIBUTING.md](CONTRIBUTING.md) explains why.

## License

[MIT](LICENSE)
