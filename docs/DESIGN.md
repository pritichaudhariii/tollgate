# Design

## The problem

A team's first LLM feature calls a provider's API directly. By the third feature the
same problems have appeared in three codebases: the provider has an outage and
everything that depends on it goes down; one job uses the whole account's quota and
the others get throttled; nobody can say which team spent what; a retry storm or a
bug doubles the bill before anyone notices.

Each of these is a property of the path between callers and providers, not of any
one caller. tollgate puts that path in one place.

## Goals and non-goals

Goals

- One endpoint, OpenAI-compatible, so adopting it is a base-URL change.
- Protections whose value can be measured, each with a switch and an experiment.
- Honest accounting: what was billed, to whom, to the token.
- Small enough to read in an afternoon and operate as one binary.

Non-goals

- A distributed system. State is in one process; see Limits.
- Prompt management, evaluation, guardrails or a UI.
- Translating between provider APIs. Providers must speak the chat completions
  format, which most now do directly or through a compatibility endpoint.

## The order of the gates

```
authenticate → request rate → cache → token rate → budget → provider → settle
```

The order is a set of decisions.

**The cache comes before the token and budget gates.** A cached answer consumes no
provider tokens and costs nothing, so it should not be refused for lack of either. A
team that has exhausted its budget can still be served answers it already paid for.

**The cache comes after the request-rate gate.** That limit protects the gateway
itself. A caller in a tight loop is a problem whether or not the answers are cached.

**Authentication comes first and does the least.** The key is hashed and looked up in
a map. Only hashes are compared, so the time taken says nothing about how much of a
guessed key was right, and the configuration file contains nothing that can be used
to make a request.

## Reserve, then settle

The central difficulty of metering LLM traffic is that a request's cost is unknown
when it has to be admitted. The prompt can be estimated; the completion cannot.

Both the token limit and the budget therefore work in two steps.

1. **Reserve** the worst case: estimated prompt tokens plus `max_tokens`, at the
   highest price among the model's targets.
2. **Settle** when the response arrives: replace the reservation with the provider's
   reported usage and the price of the provider that actually served it.

For the **budget** the reservation is what makes the cap real. The alternative,
checking the balance on arrival and adding the cost on completion, leaves a window as
long as the request. Every request that arrives inside it sees the same balance. The
experiment shows the result: 200 simultaneous requests against $1.00 spend $5.01.
With reservation, in-flight requests count against the cap, and the overshoot is
bounded by the error in the estimate of one prompt, not by the number of requests in
flight.

For the **token limit** the bucket can be overdrawn at settlement. If a request
turns out larger than its reservation the difference is charged afterwards, pushing
the balance below zero, and the requests that follow wait for it to refill. If it
turns out smaller, the difference is returned at once. A caller that sets a sensible
`max_tokens` is therefore not penalised for the worst case for longer than its own
request takes.

A request whose reservation exceeds the whole bucket is refused with a message that
says so and no `Retry-After`, because waiting will not help.

### Money

Costs are `int64` nano-dollars. A price of one dollar per million tokens is exactly
1,000 nano-dollars per token, so pricing is integer multiplication and the ledger
never accumulates rounding error. An `int64` holds about nine billion dollars at
that resolution.

### The ledger

Every settled request is appended to a JSON-lines file and the file is replayed at
startup into the current budget period. A restart therefore does not forget what
was spent, which matters because the usual way to "fix" a gateway that is refusing
requests is to restart it.

The file is flushed per record and synced to disk on shutdown. A crash can lose the
last few records to the page cache. That is a deliberate choice of latency over a
guarantee the budget does not need: losing a record under-counts spend by one
request, and the alternative is a disk sync on every request.

## Failover

A model name maps to an ordered list of targets. Targets are tried in order; the list
may be walked more than once, with backoff between passes.

What matters is which failures move to the next target.

| Provider says | Meaning | Action |
|---|---|---|
| timeout, connection error | it may be down | next target |
| 500, 502, 503, 504 | it is failing | next target |
| 429 | it is saturated for us | next target |
| 400, 401, 403, 404, 422 | the request is wrong | return it to the caller unchanged |

A 400 is final because a second provider would be asked the same malformed question.
It is also passed through byte for byte, because the provider's message ("context
length exceeded") is what the caller needs to see.

**The timeout covers headers, and the body unless it is a stream.** A stream that has
started may legitimately run for minutes; a provider that accepts a connection and
never sends headers is the failure the timeout exists for.

**A stream cannot fail over once it has started.** The caller has already received
part of an answer and a different provider would write a different one.

### The circuit breaker

Failover alone handles an outage correctly and slowly: every request tries the dead
provider first and waits out its timeout. The breaker opens after a run of
consecutive failures and skips that provider without waiting. After a cooldown it
lets one request through as a probe; success closes it and failure reopens it.

Two details:

- **One probe at a time.** A half-open breaker that let every waiting request through
  would send a burst at a provider that is just recovering.
- **A cancelled request is not a verdict.** If the caller hangs up during a probe,
  the breaker is told to forget it, and the next request probes instead. Counting it
  as a failure would keep a healthy provider out of rotation because callers are
  impatient.

When every target's circuit is open the gateway fails fast with 503 and says why.

## The cache

**Only requests with `temperature: 0` are cached.** A sampled response is one draw
from a distribution. Caching it would hand every later caller the same draw, which
changes the behaviour of the application in a way nobody asked for. A missing
temperature is treated as sampled, since that is the providers' default.

**The key is a hash of the canonical request**, with JSON keys sorted, so the same
request written in a different key order hits. The key includes the team unless the
cache scope is set to global: one team's prompts may contain data another team
should not be able to probe for by guessing questions.

**Coalescing.** An LRU with expiry does nothing for requests that arrive together:
each looks, finds nothing, and calls the provider. The gateway keeps a table of
calls in flight by cache key. The first request makes the call; the others wait for
it and share the result. Waiters are charged nothing and their reservations are
returned.

The shared call runs detached from the request that started it. If it inherited that
caller's cancellation, one impatient client would fail everyone waiting on the same
answer.

## Streaming

The gateway relays server-sent events line by line and flushes at event boundaries,
so the caller sees tokens as the provider produces them. It reads each event as it
passes to find the usage chunk, and asks the provider to send one
(`stream_options.include_usage`). If none arrives, the completion is counted from
the text that came through.

**When the caller disconnects, the provider request is cancelled.** The request
context is the caller's, so the cancellation propagates without extra code; the
switch that disables this exists only to measure it. Tokens generated before the
cancellation lands are still billed by the provider and are recorded as such, with
status 499.

## Time

Limits, breakers, cache expiry and budget periods read the time through one
interface. Tests supply a clock they advance themselves, so "the limit refills after
thirty seconds" is an assertion and not a thirty-second test. Provider timeouts use
real timers, since they are about real sockets.

## Why no dependencies

The pieces a gateway needs (a token bucket, an LRU, a call-coalescing group, a
Prometheus text encoder) are each small. Writing them keeps the supply chain to the
Go toolchain, makes the binary static with no effort, and means every line on the
request path is in this repository to be read. JSON was chosen over YAML for the
configuration for the same reason.

## The experiments

Each protection has a feature switch. An experiment builds two or three gateways
that differ only in that switch, puts the same load through each over real sockets,
and reads the outcome from the mock provider's counters and the gateway's ledger.

The mock provider is what makes the experiments mean something. It can accept a
connection and never answer; answer 503 or 429; enforce an account-wide token quota
that locks out every caller once exceeded; and keep count of the tokens it
generates, including for streams whose caller has gone.

Counts that depend on scheduling differ slightly between runs. The gate checks
conclusions with margins (the breaker sends at most a third as many requests to a
dead provider; coalescing makes exactly one call per distinct question), not exact
numbers.

## Limits

- **One process.** Two replicas each enforce the full limit and the full budget.
  Shared state needs a store with an atomic reserve operation; the interfaces are
  drawn so that it can replace the in-memory ones.
- **Token estimates.** Four characters per token is wrong by a varying amount per
  model and language. It affects reservations only. A real tokenizer per provider
  would tighten the budget's overshoot bound.
- **No fairness between callers within a team.** A team shares one bucket.
- **Failover is by priority.** There is no weighted or latency-aware balancing.
- **The ledger grows without bound.** It needs rotation in a long-running
  deployment.
- **One API.** Chat completions only.

## Extending

- *A new protection*: add it to the request path with a switch in `Features`, and an
  experiment that runs the same load both ways.
- *Shared state*: implement the bucket's `Take`/`Adjust` and the ledger's
  `Reserve`/`Commit`/`Release` against a shared store.
- *Another API*: the gates are independent of the endpoint; a new handler needs its
  own token estimate and usage parser.
