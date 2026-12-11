package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pritichaudhariii/tollgate/internal/clock"
	"github.com/pritichaudhariii/tollgate/internal/config"
	"github.com/pritichaudhariii/tollgate/internal/limit"
	"github.com/pritichaudhariii/tollgate/internal/mock"
)

// Results is everything the experiments measure.
type Results struct {
	Outage   []OutageRow   `json:"outage"`
	Noisy    []NoisyRow    `json:"noisy_neighbour"`
	Budget   []BudgetRow   `json:"budget"`
	Cache    []CacheRow    `json:"cache"`
	Cancel   []CancelRow   `json:"cancel"`
	Overhead OverheadStats `json:"overhead"`
}

func target(provider string, in, out float64) config.Target {
	return config.Target{Provider: provider, Model: provider + "-model", InputUSDPerMTok: in, OutputUSDPerMTok: out}
}

// ---------------------------------------------------------------------------------
// 1. A provider stops answering for the middle third of the run.

// OutageRow is one way of calling a provider through an outage.
type OutageRow struct {
	Strategy           string  `json:"strategy"`
	Requests           int     `json:"requests"`
	Succeeded          int     `json:"succeeded"`
	MeanMS             float64 `json:"mean_ms"`
	P50MS              float64 `json:"p50_ms"`
	P99MS              float64 `json:"p99_ms"`
	SentToDeadProvider int64   `json:"sent_to_dead_provider"`
}

func outage() []OutageRow {
	const (
		jobs, workers  = 900, 30
		down, up       = 300, 600
		timeout        = 250 * time.Millisecond
		breakerFails   = 5
		breakerCooloff = 500
	)
	run := func(strategy string, direct, noBreaker bool) OutageRow {
		primary := &mock.Server{TTFB: 20 * time.Millisecond, FixedCompletion: 20}
		backup := &mock.Server{TTFB: 20 * time.Millisecond, FixedCompletion: 20}
		cfg := &config.Config{
			Providers: map[string]config.Provider{
				"primary": {TimeoutMS: int(timeout.Milliseconds()), Breaker: config.Breaker{Failures: breakerFails, CooldownMS: breakerCooloff}},
				"backup":  {TimeoutMS: int(timeout.Milliseconds()), Breaker: config.Breaker{Failures: breakerFails, CooldownMS: breakerCooloff}},
			},
			Models:   map[string]config.Model{"chat": {Targets: []config.Target{target("primary", 1, 2), target("backup", 1, 2)}}},
			Teams:    map[string]config.Team{"app": team("k", "chat")},
			Features: config.Features{NoBreaker: noBreaker},
		}
		b := newBed(cfg, map[string]*mock.Server{"primary": primary, "backup": backup})
		defer b.close()
		url, wait := b.url, 5*time.Second
		if direct {
			// No gateway: the caller talks to its one provider with the same timeout.
			alone := serve(primary)
			defer alone.Close()
			url, wait = alone.URL, timeout
		}
		var before, after int64
		samples := pool(workers, jobs, func(i int) sample {
			switch i {
			case down:
				before = primary.Requests.Load()
				primary.SetMode(mock.Hang)
			case up:
				after = primary.Requests.Load()
				primary.SetMode(mock.OK)
			}
			return post(url, "k", body("ping", "max_tokens", 20), wait)
		})
		return OutageRow{strategy, jobs, successes(samples), mean(samples), percentile(samples, 0.50), percentile(samples, 0.99), after - before}
	}
	return []OutageRow{
		run("one provider, no gateway", true, false),
		run("gateway: failover", false, true),
		run("gateway: failover and circuit breaker", false, false),
	}
}

// ---------------------------------------------------------------------------------
// 2. A batch job with very large prompts shares a provider with an interactive app.

// NoisyRow is one way of limiting the batch team.
type NoisyRow struct {
	Limit             string `json:"limit"`
	AppRequests       int    `json:"app_requests"`
	AppSucceeded      int    `json:"app_succeeded"`
	BatchSucceeded    int    `json:"batch_succeeded"`
	ProviderThrottled int64  `json:"provider_throttled"`
}

func noisyNeighbour() []NoisyRow {
	const (
		duration        = 3 * time.Second
		appPerSecond    = 40
		providerPerSec  = 40_000 // tokens the provider will serve per second, in total
		batchReqPerSec  = 60
		batchToksPerSec = 25_000
	)
	big := strings.Repeat("x", 8000) // about 2,000 tokens
	small := strings.Repeat("y", 200)
	run := func(label string, batch config.Team) NoisyRow {
		provider := &mock.Server{TTFB: 5 * time.Millisecond, FixedCompletion: 50,
			Capacity: limit.NewBucket(clock.Real{}, providerPerSec, time.Second)}
		batch.KeySHA256, batch.Models, batch.LimitWindowMS = []string{config.HashKey("batch")}, []string{"chat"}, 1000
		cfg := &config.Config{
			Providers: map[string]config.Provider{"primary": {TimeoutMS: 2000}},
			Models:    map[string]config.Model{"chat": {Targets: []config.Target{target("primary", 1, 2)}}},
			Teams:     map[string]config.Team{"app": team("app", "chat"), "batch": batch},
		}
		b := newBed(cfg, map[string]*mock.Server{"primary": provider})
		defer b.close()

		deadline := time.Now().Add(duration)
		var wg sync.WaitGroup
		var mu sync.Mutex
		var app []sample
		batchOK := 0
		for w := 0; w < 20; w++ { // the batch job: as fast as it is allowed to go
			wg.Add(1)
			go func() {
				defer wg.Done()
				for time.Now().Before(deadline) {
					s := post(b.url, "batch", body(big, "max_tokens", 100), 3*time.Second)
					mu.Lock()
					if s.ok {
						batchOK++
					}
					mu.Unlock()
					if !s.ok {
						time.Sleep(5 * time.Millisecond)
					}
				}
			}()
		}
		ticker := time.NewTicker(time.Second / appPerSecond)
		for time.Now().Before(deadline) { // the app: a steady trickle of small requests
			<-ticker.C
			wg.Add(1)
			go func() {
				defer wg.Done()
				s := post(b.url, "app", body(small, "max_tokens", 100), 3*time.Second)
				mu.Lock()
				app = append(app, s)
				mu.Unlock()
			}()
		}
		ticker.Stop()
		wg.Wait()
		return NoisyRow{label, len(app), successes(app), batchOK, provider.Throttled.Load()}
	}
	return []NoisyRow{
		run("none", config.Team{}),
		run("requests per second", config.Team{RequestsPerMin: batchReqPerSec}),
		run("tokens per second", config.Team{TokensPerMin: batchToksPerSec}),
	}
}

// ---------------------------------------------------------------------------------
// 3. Two hundred requests arrive together against a $1.00 budget.

// BudgetRow is one way of enforcing a budget.
type BudgetRow struct {
	Mode     string  `json:"mode"`
	Requests int     `json:"requests"`
	Admitted int     `json:"admitted"`
	CapUSD   float64 `json:"cap_usd"`
	SpentUSD float64 `json:"spent_usd"`
	OverUSD  float64 `json:"over_usd"`
}

func budgetRace() []BudgetRow {
	const requests, capUSD = 200, 1.0
	prompt := strings.Repeat("z", 4000) // about 1,000 tokens; each request costs about $0.025
	run := func(mode string, naive bool) BudgetRow {
		provider := &mock.Server{TTFB: 100 * time.Millisecond, FixedCompletion: 500}
		t := team("k", "chat")
		t.BudgetUSD, t.BudgetWindow = capUSD, "day"
		cfg := &config.Config{
			Providers: map[string]config.Provider{"primary": {TimeoutMS: 5000}},
			Models:    map[string]config.Model{"chat": {Targets: []config.Target{target("primary", 10, 30)}}},
			Teams:     map[string]config.Team{"app": t},
			Features:  config.Features{NaiveBudget: naive},
		}
		b := newBed(cfg, map[string]*mock.Server{"primary": provider})
		defer b.close()
		samples := pool(requests, requests, func(int) sample {
			return post(b.url, "k", body(prompt, "max_tokens", 500), 10*time.Second)
		})
		spent := usd(b.gw.Usage()[0].SpentNano)
		return BudgetRow{mode, requests, successes(samples), capUSD, spent, round(max(0, spent-capUSD), 4)}
	}
	return []BudgetRow{
		run("check the balance, then spend", true),
		run("reserve the worst case, then settle", false),
	}
}

// ---------------------------------------------------------------------------------
// 4. Sixty questions, each asked ten times at once and later ten times more.

// CacheRow is one cache configuration.
type CacheRow struct {
	Config        string  `json:"config"`
	Requests      int     `json:"requests"`
	ProviderCalls int64   `json:"provider_calls"`
	SpentUSD      float64 `json:"spent_usd"`
	SavedUSD      float64 `json:"saved_usd"`
}

func cacheBurst() []CacheRow {
	const questions, copies = 60, 10
	run := func(label string, enabled, noCoalesce bool) CacheRow {
		// Slow enough that every copy in a burst arrives before the first answer is back.
		provider := &mock.Server{TTFB: 400 * time.Millisecond}
		cfg := &config.Config{
			Providers: map[string]config.Provider{"primary": {TimeoutMS: 5000}},
			Models:    map[string]config.Model{"chat": {Targets: []config.Target{target("primary", 10, 30)}}},
			Teams:     map[string]config.Team{"app": team("k", "chat")},
			Cache:     config.Cache{Enabled: enabled},
			Features:  config.Features{NoCoalesce: noCoalesce},
		}
		b := newBed(cfg, map[string]*mock.Server{"primary": provider})
		defer b.close()
		ask := func(i int) sample {
			question := "Summarise ticket " + strings.Repeat("#", i%questions) + " for the on-call engineer."
			return post(b.url, "k", body(question, "temperature", 0, "max_tokens", 200), 10*time.Second)
		}
		pool(questions*copies, questions*copies, ask) // the burst: every copy at the same moment
		pool(20, questions*copies, ask)               // the same questions again, later
		u := b.gw.Usage()[0]
		return CacheRow{label, 2 * questions * copies, provider.Served.Load(), usd(u.SpentNano), usd(u.SavedNano)}
	}
	return []CacheRow{
		run("no cache", false, false),
		run("cache", true, true),
		run("cache and request coalescing", true, false),
	}
}

// ---------------------------------------------------------------------------------
// 5. Callers start a long streamed answer and leave after the first 50 tokens.

// CancelRow is one way of handling a caller that hangs up.
type CancelRow struct {
	Config          string  `json:"config"`
	Streams         int     `json:"streams"`
	TokensRead      int     `json:"tokens_read"`
	TokensGenerated int64   `json:"tokens_generated"`
	BilledUSD       float64 `json:"billed_usd"`
}

func hangUp() []CancelRow {
	const streams, length, chunk, eventsRead = 100, 400, 10, 5
	run := func(label string, noCancel bool) CancelRow {
		provider := &mock.Server{TTFB: 10 * time.Millisecond, PerToken: time.Millisecond, ChunkTokens: chunk, FixedCompletion: length}
		cfg := &config.Config{
			Providers: map[string]config.Provider{"primary": {TimeoutMS: 5000}},
			Models:    map[string]config.Model{"chat": {Targets: []config.Target{target("primary", 10, 30)}}},
			Teams:     map[string]config.Team{"app": team("k", "chat")},
			Features:  config.Features{NoCancel: noCancel},
		}
		b := newBed(cfg, map[string]*mock.Server{"primary": provider})
		defer b.close()
		pool(50, streams, func(int) sample {
			readEvents(b.url, "k", body("write a long report", "stream", true, "max_tokens", length), eventsRead)
			return sample{}
		})
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if b.gw.Usage()[0].Requests == streams {
				break
			}
		}
		return CancelRow{label, streams, streams * eventsRead * chunk, provider.CompletionTokens.Load(), usd(b.gw.Usage()[0].SpentNano)}
	}
	return []CancelRow{
		run("keep reading from the provider", true),
		run("cancel the provider request", false),
	}
}

// ---------------------------------------------------------------------------------
// 6. What the gateway adds to a request when nothing is going wrong.

// OverheadStats compares a direct call with the same call through the gateway.
type OverheadStats struct {
	Requests     int     `json:"requests"`
	DirectP50MS  float64 `json:"direct_p50_ms"`
	DirectP99MS  float64 `json:"direct_p99_ms"`
	GatewayP50MS float64 `json:"gateway_p50_ms"`
	GatewayP99MS float64 `json:"gateway_p99_ms"`
	AddedP50MS   float64 `json:"added_p50_ms"`
}

func overhead() OverheadStats {
	const requests, warmup = 3000, 300
	provider := &mock.Server{FixedCompletion: 20}
	dir, err := os.MkdirTemp("", "tollgate")
	must(err)
	defer os.RemoveAll(dir)
	t := team("k", "chat")
	t.RequestsPerMin, t.TokensPerMin, t.BudgetUSD, t.BudgetWindow = 1e9, 1e12, 1e6, "day"
	cfg := &config.Config{
		LedgerPath: filepath.Join(dir, "ledger.jsonl"),
		Providers:  map[string]config.Provider{"primary": {TimeoutMS: 5000, Breaker: config.Breaker{Failures: 5}}},
		Models:     map[string]config.Model{"chat": {Targets: []config.Target{target("primary", 1, 2)}}},
		Teams:      map[string]config.Team{"app": t},
		Cache:      config.Cache{Enabled: true},
	}
	b := newBed(cfg, map[string]*mock.Server{"primary": provider})
	defer b.close()
	direct := serve(provider)
	defer direct.Close()
	measure := func(url string) []sample {
		out := make([]sample, 0, requests)
		for i := 0; i < requests+warmup; i++ {
			s := post(url, "k", body("ping", "max_tokens", 20), 5*time.Second)
			if i >= warmup {
				out = append(out, s)
			}
		}
		return out
	}
	d, g := measure(direct.URL), measure(b.url)
	stats := OverheadStats{Requests: requests,
		DirectP50MS: percentile(d, 0.5), DirectP99MS: percentile(d, 0.99),
		GatewayP50MS: percentile(g, 0.5), GatewayP99MS: percentile(g, 0.99)}
	stats.AddedP50MS = round(stats.GatewayP50MS-stats.DirectP50MS, 2)
	return stats
}
