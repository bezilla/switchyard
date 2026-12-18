# Routing to a real model

The default demo is simulated, deliberately. This part is not.

An opt-in compose profile starts [Ollama](https://ollama.com) alongside the
stack and puts a real model in the routing table as the **primary** provider,
with the three simulated ones behind it as its failover path. No account, no
key, no spend, no network egress past the model download.

```sh
make up-ollama      # the stack, plus a local model on :11434
make ask            # one real request, answered by that model
make break-ollama   # stop it for real; watch the circuit open and traffic move
make heal-ollama    # start it again; watch the same admit ramp close it
```

`make up-ollama` is `docker compose --profile ollama up` with one variable set —
the profile decides which services exist, not what the gateway's environment
says, so the gateway still has to be told where its upstream is:

```sh
SWITCHYARD_UPSTREAMS=@/etc/switchyard/upstreams/ollama.json   docker compose --profile ollama up --build -d
```

## It is not an Ollama adapter

The adapter is generic: one OpenAI-compatible client, pointed at a base URL.
Ollama is its first consumer and gets no special case in the code. vLLM, LocalAI,
llama.cpp's server or any hosted endpoint that speaks
`POST {base}/chat/completions` and `GET {base}/models` works by copying
[`deploy/upstreams/ollama.json`](../deploy/upstreams/ollama.json) and changing
`base_url` and `model`:

```json
[{ "name": "vllm", "base_url": "http://vllm:8000/v1", "model": "...", "priority": 5,
   "max_concurrent": 2, "start_timeout": "60s" }]
```

Give it a price as well, or its cost is reported as unknown. Prices go in the
[pricing file](cost-controls.md#pricing), not here.

An `api_key_env` field names an environment variable to read a bearer token
from. There is deliberately nowhere to put the key itself.

## The same guarantees, or it would be decoration

A real provider is a `provider.Provider` like any other, so it gets the same
router, the same breaker and the same failure taxonomy. That claim is checked
rather than asserted: `TestRealProviderTripsTheBreakerExactlyAsASimulatedOneDoes`
runs one scenario twice — once against a simulated 503, once against a live HTTP
server that returns 200 and then never sends a token — and requires the two
observed sequences of routing outcomes to be *equal*.

![Grafana circuit breaker state panel across a real outage: apex, bargain and local hold solid green for the whole window while the ollama row turns red when its container is stopped, flickers yellow through two recovery attempts that reopen, and returns to green after the container comes back](images/breaker-real-provider.png)

*The `Circuit breaker state` panel across one break and recovery of the **real**
provider, under the opt-in profile. Three simulated providers hold green; the
fourth row is a model in a container that was stopped at 00:32:31 and started
again at 00:33:48. Red is open, yellow is recovering — the flickers are the ramp
starting, failing its ratio check and backing off. Same panel, same colors, same
semantics as the simulated three, with no dashboard change: the router does not
know which of its providers do network I/O.*

The same cycle from the command line:

```
ask                        X-Switchyard-Provider: ollama    failovers: 0    "Red"
docker compose stop ollama
ask (identical request)    X-Switchyard-Provider: apex      failovers: 1
admin/state                ollama  open        admit=0     probe=unavailable
docker compose start ollama
  t+20s                    ollama  recovering  admit=0.84
  t+40s                    ollama  closed      admit=1
```

That ramp is the geometric ladder in [the demo walkthrough](demo.md#the-result) — 0.05 multiplied by
1.6 per interval — caught partway up, on a provider that is actually a model on
a machine rather than a simulation of one. Availability across the whole run,
deliberate outage included, was 99.98% — that is the **opt-in real-provider
path**, not the simulated demo. One request was lost, and it was a stream
that was mid-completion when the container was killed under it, which is the one
kind of loss the failover boundary cannot cover.

Three things are worth knowing about how the adapter earns that:

- **`Start` does not return until the first token arrives.** An upstream that
  accepts the connection, returns 200 and then thinks for forty seconds is the
  most common way real inference degrades, and it is indistinguishable from a
  healthy one until the first token. Waiting for that token inside `Start` is
  what keeps the failure reroutable — and it costs nothing, because the token is
  buffered and handed back on the first `Next`.
- **A real 429 does not open a circuit.** Same rule as the simulated case: a
  provider shedding load is working correctly.
- **`max_concurrent` matters more than anything else here.** One model on one
  machine serves one or two requests at a time. Over the cap the gateway refuses
  with a capacity error, which fails over instantly and does *not* count against
  health. With the default 10 req/s of synthetic load and a cap of 2, most
  requests are capacity-refused by `ollama` and served by `apex` — a constant
  background of failovers that is the taxonomy working, not an incident.

## What to expect on a laptop, honestly

The profile defaults to `qwen2.5:0.5b`, about 400 MB, because it is small enough
to demo without turning the page into a progress bar. It is a 0.5-billion
parameter model: it answers, and it is frequently wrong about what it answered.
That is fine here — the claim being demonstrated is *where the request went*, not
whether the completion is any good. Anything past about 3B parameters works and
is not worth watching.

Measured on an 8-core M1 laptop, both paths:

| | host `ollama serve` (Metal) | container (CPU only) |
|---|---|---|
| one short answer through the gateway | **0.63 s** | **1.4 s** |
| generation rate | ~12 ms/token | ~300 ms/token |
| model load, cold | ~10 s | ~22 s |

Three things about the container path are worth knowing before you run it:

- **The `ollama/ollama` image is about 7 GB.** It carries GPU runtimes for
  hardware you may not have. That is a real cost for an optional demo, and it is
  most of why this profile is opt-in rather than on.
- **Docker Desktop on macOS has no GPU passthrough.** `ollama ps` inside the
  container reports `100% CPU`. It works and it is roughly 25× slower per token
  than the same model on the host. On Linux the container is the fast path.
- **The model is loaded at startup, not on the first request.** The one-shot
  `ollama-pull` service pulls the weights *and* loads them into memory before the
  gateway starts, and `OLLAMA_KEEP_ALIVE` stops them being evicted while idle.
  Without that the first real request pays for a cold load: measured at over two
  minutes, which blew the 60 s start budget and was correctly recorded as a
  timeout and failed over. A true report of a model that was not ready, and a
  terrible first impression. `make up-ollama` takes about 50 seconds instead.

**Give it a request budget that fits.** `SWITCHYARD_REQUEST_TIMEOUT` bounds one
synthetic request end to end and defaults to 30 seconds, which is generous for
the simulated providers and far too short for a real model on a CPU — a
250-token answer at 300 ms per token runs past a minute. A budget under that
abandons long completions just short of success and measures the deadline
instead of the provider. `make up-ollama` sets it to 180s.

**Expect most traffic to fail over, and expect that to be correct.** With the
default 10 req/s of synthetic load and two slots, the real model is busy almost
all the time: completions run to 256 tokens, which is tens of seconds of one
slot. Everything else is capacity-refused and served by `apex` in microseconds,
availability holds at 100%, and `ollama`'s circuit stays closed throughout —
a full box is not a broken box.

That sentence was written before the breaker-classification fix and was not true
when written: measured then, availability was 99.661% and the circuit was being
pushed open by callers that had given up, not by anything the provider did.
Measured again on the current build, over 150 seconds of the same steady state:
100.000%, zero stream errors, zero trips. To watch the real model answer *your* request
rather than a synthetic one, quiet the load first:

```sh
curl -sS -X POST localhost:8080/admin/traffic   -H 'content-type: application/json' -d '{"rps":0}'
make ask
make normal-traffic
```

**On macOS, prefer the host path.** It skips the 7 GB image entirely, uses Metal,
and needs no profile — the model server just is not a compose service:

```sh
OLLAMA_HOST=0.0.0.0 ollama serve &        # on the host
ollama pull qwen2.5:0.5b
SWITCHYARD_UPSTREAMS=@/etc/switchyard/upstreams/ollama-host.json   docker compose up --build -d
```

[`deploy/upstreams/ollama-host.json`](../deploy/upstreams/ollama-host.json) is the
same upstream pointed at `host.docker.internal`.

## Why the default is still simulated

Reproducible failure injection is what makes the failover claim checkable. You
cannot reproducibly break someone else's service, and there is no
`admin/inject` for a real provider — `make break-ollama` stops the container,
because that is the only honest way to break something that is actually running.
The simulated three are never removed and never downgraded.
