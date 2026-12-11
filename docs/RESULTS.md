# Results

Produced by `go run ./cmd/experiments`. Each experiment runs the real gateway over real HTTP against
the mock provider, with one protection switched off and then on. Timing-dependent numbers move a
little between runs; `-check` fails the build if a conclusion stops holding.

![What each protection is worth](results.svg)

## 1. A provider outage

900 requests from 30 concurrent callers. The primary provider accepts connections and stops answering
for the middle third of the run. Provider timeout 250 ms; the breaker opens after 5 failures and
probes again every 500 ms.

| Strategy | Succeeded | Mean latency | p50 | p99 | Requests sent to the dead provider |
|---|---|---|---|---|---|
| one provider, no gateway | 600/900 (66.7%) | 98 ms | 22 ms | 254 ms | 300 |
| gateway: failover | 900/900 (100.0%) | 107 ms | 24 ms | 278 ms | 300 |
| gateway: failover and circuit breaker | 900/900 (100.0%) | 33 ms | 22 ms | 277 ms | 30 |

## 2. A noisy neighbour

An interactive app sends 40 small requests a second for 3 seconds. A batch job on another team sends
prompts of about 2,000 tokens as fast as it is allowed to. They share a provider that serves 40,000
tokens a second in total. Only the batch team's limit changes.

| Limit on the batch team | App requests succeeded | Batch requests succeeded | Requests the provider throttled |
|---|---|---|---|
| none | 3/120 (2.5%) | 78 | 10087 |
| requests per second | 11/120 (9.2%) | 78 | 270 |
| tokens per second | 120/120 (100.0%) | 48 | 0 |

## 3. A budget under concurrency

200 requests arrive at the same moment against a $1.00 daily budget. Each costs about $0.025, so the
budget covers 39 of them.

| Enforcement | Admitted | Spent | Over budget |
|---|---|---|---|
| check the balance, then spend | 200 | $5.01 | $4.01 |
| reserve the worst case, then settle | 39 | $0.98 | $0.00 |

## 4. A burst of identical requests

60 distinct questions at temperature 0. Each is asked 10 times at the same moment, and later 10 times
more: 1200 requests in all.

| Configuration | Provider calls | Spent | Saved |
|---|---|---|---|
| no cache | 1200 | $4.71 | $0.00 |
| cache | 600 | $2.35 | $2.35 |
| cache and request coalescing | 60 | $0.24 | $4.47 |

## 5. Callers that hang up

100 callers each start a streamed answer of 400 tokens and disconnect after reading 50.

| When the caller leaves | Tokens read | Tokens the provider generated | Billed |
|---|---|---|---|
| keep reading from the provider | 5000 | 40000 | $1.21 |
| cancel the provider request | 5000 | 9740 | $0.29 |

## 6. Overhead

3000 sequential requests to a provider that answers instantly, direct and through the gateway with every
feature on and the ledger written to disk. Loopback on a laptop; the order of magnitude is the point.

| Path | p50 | p99 |
|---|---|---|
| direct to the provider | 0.04 ms | 0.09 ms |
| through the gateway | 0.11 ms | 0.25 ms |

The gateway adds 0.07 ms at the median.
