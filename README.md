# tollgate

[![CI](https://github.com/pritichaudhariii/tollgate/actions/workflows/ci.yml/badge.svg)](https://github.com/pritichaudhariii/tollgate/actions/workflows/ci.yml)

**A gateway that sits between your services and LLM providers.** One OpenAI-compatible
endpoint in front of any number of providers, with the things every team ends up
building around a model API: failover with circuit breakers, rate limits counted in
tokens, budgets that hold under concurrency, a response cache that collapses
duplicate requests, and a ledger of what every team spent.

It is written in Go with the standard library only: no dependencies, one static
binary, about 0.07 ms added to a request.

Each protection has a switch, and an experiment that runs the same load with the
switch off and on. The numbers below come from those runs, and CI fails if any of
them stops being true.

![Architecture](docs/architecture.svg)

## Results

![What each protection is worth](docs/results.svg)

Every experiment runs the real gateway over real HTTP against a mock provider that
can hang, throttle, run out of quota and bill for tokens nobody read. Timing-dependent
counts move a little between runs. Full tables: [docs/RESULTS.md](docs/RESULTS.md).

| Situation | Without the protection | With it |
|---|---|---|
| A provider stops answering for a third of the run | 300 of 900 requests fail | 0 fail; mean latency 33 ms against 107 ms with failover alone |
| A batch job with 2,000-token prompts shares a provider with an app | 9% of the app's requests succeed under a request-rate limit | 100% under a token-rate limit |
| 200 requests arrive together against a $1.00 budget | $5.01 spent | $0.98 spent |
| 60 questions, each asked 10 times at once, then 10 more | 600 provider calls with a cache | 60 with a cache and coalescing |
| 100 callers leave a 400-token stream after 50 tokens | 40,000 tokens generated and billed | 9,740 |

### What the numbers say

1. **Failover keeps every request and a circuit breaker keeps them fast.** With one
   provider, all 300 requests sent during the outage fail. Failover saves all of them,
   and each one first waits out the dead provider's 250 ms timeout. With a breaker,
   30 requests reach the dead provider instead of 300 and mean latency falls from
   107 ms to 33 ms.
2. **Limiting requests does not limit load.** A request-rate limit lets the batch
   team send 60 requests a second, which is three times the provider's token quota at
   2,000 tokens each. The provider throttles the whole account and 91% of the
   interactive app's requests fail. A limit on tokens costs the batch job about 40% of
   its throughput and the app loses nothing.
3. **Checking a balance is not enforcing a budget.** Every request that arrives while
   others are in flight sees the same balance, so 200 simultaneous requests all pass a
   $1.00 check and spend $5.01. Reserving each request's worst-case cost before
   sending it admits exactly the 39 that fit.
4. **A cache does not stop a stampede.** Ten identical requests arriving together
   all miss, because none has finished when the others look: 600 provider calls for
   60 distinct questions. Coalescing them into one call in flight brings that to 60
   and the bill from $2.35 to $0.24.
5. **A proxy that keeps reading pays for answers nobody wants.** Providers bill for
   tokens they generate. Cancelling the provider request when the caller disconnects
   cuts generated tokens from 40,000 to 9,740 for 5,000 actually read. The remainder
   is what was already in flight when the cancellation landed.
6. **All of it costs 0.07 ms.** Median latency against an instant provider is 0.04 ms
   direct and 0.11 ms through the gateway with every feature on and the ledger written
   to disk.

## Quick start

Needs Go 1.27 or Docker. No API key: a mock provider is included.

```bash
git clone https://github.com/pritichaudhariii/tollgate && cd tollgate
make run          # the mock provider on :9101 and the gateway on :8080
```

or `docker compose up --build`. Then, in another terminal:

```bash
curl -si localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer tg_demo_search" \
  -d '{"model":"fast","temperature":0,"max_tokens":20,"messages":[{"role":"user","content":"Say hello to the on-call engineer."}]}'
```

```console
HTTP/1.1 200 OK
X-Tollgate-Cache: miss
X-Tollgate-Cost-Usd: 0.000013950
X-Tollgate-Provider: mock
X-Tollgate-Request-Id: tg-cb71eee70bf89a5f
```

Send it again and the answer comes from the cache at no cost:

```console
X-Tollgate-Cache: hit
X-Tollgate-Cost-Usd: 0.000000000
```

```bash
curl -s localhost:8080/v1/usage -H "Authorization: Bearer tg_demo_admin"   # spend per team
curl -s localhost:8080/metrics                                             # Prometheus metrics
go run ./cmd/experiments -check                                            # rerun the results above
```

Any OpenAI client works by pointing its base URL at the gateway:

```python
client = OpenAI(base_url="http://localhost:8080/v1", api_key="tg_demo_search")
```

## Configuration

One JSON file. Callers use a model name; the gateway decides which provider serves it.

```json
{
  "providers": {
    "openai": {"base_url": "https://api.openai.com/v1", "api_key": "${OPENAI_API_KEY}",
               "timeout_ms": 60000, "breaker": {"failures": 5, "cooldown_ms": 15000}},
    "gemini": {"base_url": "https://generativelanguage.googleapis.com/v1beta/openai",
               "api_key": "${GEMINI_API_KEY}"}
  },
  "models": {
    "fast": {
      "max_passes": 2, "backoff_ms": 200,
      "targets": [
        {"provider": "openai", "model": "gpt-4o-mini", "input_usd_per_mtok": 0.15, "output_usd_per_mtok": 0.60},
        {"provider": "gemini", "model": "gemini-2.0-flash", "input_usd_per_mtok": 0.10, "output_usd_per_mtok": 0.40}
      ]
    }
  },
  "teams": {
    "search": {
      "key_sha256": ["<output of: tollgate new-key>"],
      "models": ["fast"],
      "requests_per_min": 600, "tokens_per_min": 400000,
      "budget_usd": 50.00, "budget_window": "day"
    }
  },
  "cache": {"enabled": true, "ttl_seconds": 600, "scope": "team"}
}
```

- Provider keys come from the environment, and a missing variable is an error at
  startup, not an empty header at request time.
- Callers' keys are stored as SHA-256 hashes. `tollgate new-key` prints a key and
  its hash; the gateway never holds the key itself.
- `tollgate check -config FILE` validates a file and reports every problem in it.
- Prices are examples. Put in the prices you are charged.

Complete files are in [examples/](examples).

## What it does on each request

```
authenticate → request rate → cache → token rate → budget → provider (failover, breaker) → settle
```

- **Request rate, then cache, then tokens and budget.** A cached answer spends no
  tokens and no money, so the cache sits before those gates. It sits after the
  request-rate gate, because a caller hammering the gateway is a problem either way.
- **Reserve, then settle.** A request's size is unknown until the answer arrives.
  The gateway reserves the worst case (estimated prompt plus `max_tokens`) against the
  token limit and the budget, then replaces the reservation with the provider's own
  count.
- **Failover only when another provider could help.** A timeout, a 5xx or a 429 moves
  to the next provider. A 400 is returned as it is: the next provider would say the
  same.
- **Only deterministic requests are cached.** A request must set `temperature` to 0.
  Caching a sampled answer would turn one random draw into everyone's answer.
- **Streams are relayed as they arrive** and billed from the provider's usage chunk,
  or from the text that came through if there is none.

| Endpoint | |
|---|---|
| `POST /v1/chat/completions` | OpenAI-compatible, streaming included |
| `GET /v1/models` | the models this caller's team may use |
| `GET /v1/usage` | spend, tokens and cache savings per team (admin key) |
| `GET /metrics` | Prometheus: requests, tokens, cost, cache, attempts, open circuits, latency |
| `GET /healthz` | liveness |

## How it is built

```
cmd/tollgate       the gateway: serve, check, new-key, hash-key
cmd/mockllm        a provider that can hang, throttle and run out of quota
cmd/experiments    the measurements above, and the gate that keeps them true
internal/gateway   the request path, failover and streaming
internal/limit     token bucket that can be overdrawn and settled later
internal/budget    reservation ledger in integer nano-dollars, replayed at startup
internal/breaker   closed / open / half-open, one probe at a time
internal/cache     LRU with expiry, and the group that coalesces requests
internal/openai    the parts of the wire format the gateway reads
internal/metrics   Prometheus text exposition
internal/config    loading, defaults, validation
```

- **Standard library only.** `go.mod` has no `require` block. The Prometheus
  exporter, the LRU, the request coalescing and the token bucket are each under 200
  lines and tested.
- **Money is integers.** Costs are nano-dollars in `int64`, so a ledger of a
  million requests sums to the cent.
- **Time is injected.** Limits, breakers, cache expiry and budget windows are tested
  on a clock the test moves; no test sleeps to wait for a limit to refill.
- **Tested with the race detector.** 41 tests, 87% statement coverage,
  `go vet`, `staticcheck` and `gofmt` in CI, plus a build of the container image.
- **A release gate.** CI reruns all six experiments and fails if a conclusion in
  this README no longer holds.

Design decisions and their trade-offs are in [docs/DESIGN.md](docs/DESIGN.md).

## Limits

- Limits and budgets live in one process. Running several replicas needs shared
  state (Redis or similar) behind the same interfaces, and then the reservation has
  to be atomic there.
- The prompt size is estimated at four characters per token until the provider
  reports it. Reservations can be off by that error; settled costs are not.
- Chat completions only. Embeddings, images and the Responses API are not proxied.
- A stream that has started cannot fail over: the caller already has part of an
  answer.
- The cache matches exact requests. There is no semantic matching, on purpose: a
  near-match that returns the wrong answer is worse than a miss.
- The experiments use a mock provider. They measure the gateway's behaviour, not
  any real provider's.

## License

MIT
