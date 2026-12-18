# Roadmap

What switchyard does not do, and what would have to be decided before it could.

This is a list of open questions, not a schedule. Items are here because the
design question is interesting and unanswered; an item leaves this file when it
is built or when it is ruled out for a reason worth writing down.

---

## v0.3 — streaming failover

**The headline, and the hard version of the problem switchyard already solves.**

Failover works today because of a single ordering rule: the response header is
written only after some provider has accepted the request. Until the first byte
reaches the client, the gateway is free to try someone else, and the caller
cannot tell the difference. Every failure mode the demo shows — 503s, 429s,
capacity refusals — is surfaced from `Start`, before a stream exists.

That guarantee ends at the first token. A provider that dies forty tokens into a
two-hundred-token completion has already had its status line, its headers and
part of its body delivered on the gateway's behalf. There is no transparent
retry available: the client is holding a response that is both successful and
incomplete, and HTTP has no way to take it back.

So the question is not *how* to fail over mid-stream. It is **what a caller
should be handed when the gateway cannot.** Three candidate answers, none of them
free:

**Buffer and replay.** Hold the emitted tokens, and on a mid-stream failure
re-run the prompt against a second provider, discard the prefix it regenerates,
and splice the remainder onto what the client already has. Preserves the
illusion of one response. Costs a second full generation, and the splice is a
lie in a way the others are not: two models do not continue each other's text,
so the seam is a place where the response changes its mind. Also gives up the
latency that streaming exists to buy, if the buffer is held rather than forwarded.

**In-band error event.** Keep streaming, and when the upstream dies, emit a
terminal `error` event in the SSE stream and stop — which is what `POST /v1/chat`
already does. Honest and cheap: the client is told, in the response it is already
reading, that the response is incomplete. Costs compatibility, because every
caller must now handle a stream that ends badly after starting well, and the
naive client that concatenates `chunk` events silently gets a truncated answer.

**Fail the stream.** Drop the connection and let the transport signal the
failure. Requires nothing of the protocol and nothing of the client library
beyond what it already handles. Loses the distinction between "the provider
died" and "the network did", which is exactly the distinction a gateway exists
to know.

The choice is a policy question, not an implementation one, and it probably
resolves to "per-route configuration, with a default that does not surprise
anyone". Naming it is the current state of the work.

---

## v0.3 — streaming on the OpenAI-compatible endpoint

`POST /v1/chat/completions` ships non-streaming and refuses `"stream": true`
with a 400 rather than answering it in one piece. That is a deliberate refusal,
not an oversight: a caller that asks for streaming and silently receives a single
object has been misled about latency, about memory, and about which guarantees
applied to its request.

Implementing it is not the hard part — it is the same server-sent event loop
`POST /v1/chat` already runs, in OpenAI's chunk envelope. What it waits on is the
question above: once tokens are out, a provider that dies mid-completion cannot
be rerouted, and the OpenAI wire format has no vocabulary for "this response is
complete and also truncated". Whatever v0.3 decides a caller should be handed on
a mid-stream failure, this endpoint has to hand them the same thing in a shape
their client library will not silently discard. Shipping the loop before that is
settled would mean choosing the answer by accident.

---

## Known gaps

Not scheduled, and non-trivial for reasons worth stating.

**Retries.** Switchyard fails over between providers but never retries the same one.
Adding retry-on-timeout means deciding what a timeout actually proves: a request
that timed out may still be running upstream and may still complete, so a retry
risks paying for the same completion twice and — for the provider — serving it
twice. The gateway cannot tell an abandoned request from a slow one, which makes
"retry after N seconds" a billing decision wearing a reliability costume.

**Idempotency.** The honest fix for the above is an idempotency key, so a
retried request is recognized upstream as the same request rather than a new
one. That needs per-provider support: the key has to be accepted, stored and
honored by whoever is being retried, with an agreed retention window. The
simulated adapters have no such mechanism and inventing one for them would prove
nothing, because the hard part is not the gateway's side of the contract — it is
that real providers implement it inconsistently, or not at all.

**Budgets that survive a restart and span replicas.** Spending is kept in memory, so
a restart forgets it and three replicas each allow the full limit. Fixing that
means a shared store, and then deciding what happens when the store is down.
Refusing every request turns a billing feature into an outage; allowing them means
the limit is gone exactly when nobody is watching. The half-answer, reading the
period's spend back from Prometheus at startup, covers restarts and not replicas,
and makes the gateway depend on the thing that monitors it.

---

## Not planned

The [Scope](README.md#scope) section of the README lists what switchyard deliberately
excludes — no custom frontend, no per-vendor provider adapters, no LLM analysis
layer, no Kubernetes mode. Those are decisions rather than gaps, and nothing
above changes them.

Two of them moved. "No auth" is now optional gateway keys on the inference
endpoints, because spend cannot be attributed to nobody. What stays excluded is
everything past that: users, roles, key issuing, and any protection for the admin
endpoints, which exist to break things and belong on a private network. And "No real provider adapters" is now one *generic*
OpenAI-compatible adapter and an opt-in profile pointing it at a model on your
own machine. What stays excluded is a per-vendor adapter for each hosted API,
and the simulated providers stay the default: reproducible failure injection is
what makes the failover claim checkable, and nobody can reproducibly break
somebody else's service.
