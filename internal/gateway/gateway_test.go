package gateway_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pritichaudhariii/tollgate/internal/budget"
	"github.com/pritichaudhariii/tollgate/internal/clock"
	"github.com/pritichaudhariii/tollgate/internal/config"
	"github.com/pritichaudhariii/tollgate/internal/gateway"
	"github.com/pritichaudhariii/tollgate/internal/mock"
)

// rig is a gateway in front of two mock providers, on a clock the test controls.
type rig struct {
	t       *testing.T
	clock   *clock.Fake
	primary *mock.Server
	backup  *mock.Server
	gw      *gateway.Gateway
	url     string
}

// Prices: primary $1 in / $2 out per million tokens, backup $3 / $6.
func newRig(t *testing.T, mutate func(*config.Config)) *rig {
	t.Helper()
	r := &rig{
		t:       t,
		clock:   clock.NewFake(time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)),
		primary: &mock.Server{FixedCompletion: 50, ChunkTokens: 10},
		backup:  &mock.Server{FixedCompletion: 50, ChunkTokens: 10},
	}
	primary, backup := httptest.NewServer(r.primary), httptest.NewServer(r.backup)
	t.Cleanup(primary.Close)
	t.Cleanup(backup.Close)
	cfg := &config.Config{
		AdminKeySHA256: config.HashKey("admin"),
		Providers: map[string]config.Provider{
			"primary": {BaseURL: primary.URL + "/v1", TimeoutMS: 150, Breaker: config.Breaker{Failures: 3, CooldownMS: 5000}},
			"backup":  {BaseURL: backup.URL + "/v1", TimeoutMS: 150, Breaker: config.Breaker{Failures: 3, CooldownMS: 5000}},
		},
		Models: map[string]config.Model{
			"fast": {Targets: []config.Target{
				{Provider: "primary", Model: "primary-small", InputUSDPerMTok: 1, OutputUSDPerMTok: 2},
				{Provider: "backup", Model: "backup-small", InputUSDPerMTok: 3, OutputUSDPerMTok: 6},
			}},
			"solo": {Targets: []config.Target{{Provider: "primary", Model: "primary-large"}}},
		},
		Teams: map[string]config.Team{
			"search": {KeySHA256: []string{config.HashKey("key-search")}, Models: []string{"fast", "solo"}},
			"ads":    {KeySHA256: []string{config.HashKey("key-ads")}, Models: []string{"fast"}},
		},
	}
	if mutate != nil {
		mutate(cfg)
	}
	encoded, _ := json.Marshal(cfg)
	parsed, err := config.Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	r.gw, err = gateway.New(parsed, r.clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(r.gw)
	t.Cleanup(server.Close)
	t.Cleanup(func() { _ = r.gw.Close() })
	r.url = server.URL
	return r
}

type reply struct {
	status int
	header http.Header
	body   string
}

func (r reply) errorType() string {
	var e struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(r.body), &e)
	return e.Error.Type
}

func chat(prompt string, extra ...any) map[string]any {
	body := map[string]any{"model": "fast", "messages": []map[string]string{{"role": "user", "content": prompt}}}
	for i := 0; i+1 < len(extra); i += 2 {
		body[extra[i].(string)] = extra[i+1]
	}
	return body
}

func (r *rig) do(method, path, key string, body any) reply {
	r.t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, _ := json.Marshal(body)
		reader = bytes.NewReader(encoded)
	}
	req, _ := http.NewRequest(method, r.url+path, reader)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, resp.Header, string(data)}
}

func (r *rig) post(key string, body any) reply {
	r.t.Helper()
	return r.do(http.MethodPost, "/v1/chat/completions", key, body)
}

func (r *rig) usage(team string) budget.Usage {
	for _, u := range r.gw.Usage() {
		if u.Team == team {
			return u
		}
	}
	r.t.Fatalf("no team %s", team)
	return budget.Usage{}
}

// A 16-character prompt is 4 + 16/4 = 8 prompt tokens; the mock answers with 50.
const prompt16 = "0123456789abcdef"

func TestRequestIsForwardedAndBilledToTheToken(t *testing.T) {
	r := newRig(t, nil)
	got := r.post("key-search", chat(prompt16))
	if got.status != 200 || !strings.Contains(got.body, `"model":"primary-small"`) {
		t.Fatalf("%d %s", got.status, got.body)
	}
	if got.header.Get("X-Tollgate-Provider") != "primary" || got.header.Get("X-Tollgate-Request-Id") == "" {
		t.Fatalf("headers: %v", got.header)
	}
	// 8 prompt tokens at $1/M + 50 completion tokens at $2/M = $0.000108, or 108,000 nano-dollars.
	if got.header.Get("X-Tollgate-Cost-Usd") != "0.000108000" {
		t.Fatalf("cost header = %s", got.header.Get("X-Tollgate-Cost-Usd"))
	}
	u := r.usage("search")
	if u.SpentNano != 108_000 || u.PromptTokens != 8 || u.CompletionTokens != 50 || u.Requests != 1 || u.ReservedNano != 0 {
		t.Fatalf("ledger: %+v", u)
	}
}

func TestRequestsThatNeverReachAProvider(t *testing.T) {
	r := newRig(t, nil)
	cases := []struct {
		name   string
		key    string
		body   any
		status int
		kind   string
	}{
		{"no key", "", chat("x"), 401, "invalid_api_key"},
		{"wrong key", "nope", chat("x"), 401, "invalid_api_key"},
		{"not json", "key-search", "plain", 400, "invalid_request_error"},
		{"no messages", "key-search", map[string]any{"model": "fast"}, 400, "invalid_request_error"},
		{"unknown model", "key-search", chat("x", "model", "ghost"), 404, "model_not_found"},
		{"model of another team", "key-ads", chat("x", "model", "solo"), 404, "model_not_found"},
	}
	for _, c := range cases {
		if got := r.post(c.key, c.body); got.status != c.status || got.errorType() != c.kind {
			t.Errorf("%s: %d %s", c.name, got.status, got.body)
		}
	}
	if r.primary.Requests.Load()+r.backup.Requests.Load() != 0 {
		t.Fatal("none of these should have reached a provider")
	}
}

func TestFailoverThenCircuitBreaker(t *testing.T) {
	r := newRig(t, nil)
	r.primary.SetMode(mock.Down)
	for i := 0; i < 3; i++ {
		if got := r.post("key-search", chat("x")); got.status != 200 || got.header.Get("X-Tollgate-Provider") != "backup" {
			t.Fatalf("request %d should fail over: %d %s", i, got.status, got.body)
		}
	}
	// Three failures opened the circuit: the next requests do not touch primary.
	for i := 0; i < 5; i++ {
		r.post("key-search", chat("x"))
	}
	if got := r.primary.Requests.Load(); got != 3 {
		t.Fatalf("primary saw %d requests, want 3 and then none", got)
	}
	if r.gw.Metric("attempts", "primary", "skipped") != 5 || r.gw.Metric("attempts", "backup", "ok") != 8 {
		t.Fatal("attempt counters")
	}
	if !strings.Contains(r.do("GET", "/metrics", "", nil).body, `tollgate_breaker_open{provider="primary"} 1`) {
		t.Fatal("the open circuit should show in the metrics")
	}

	// After the cooldown one request probes primary; it has recovered.
	r.primary.SetMode(mock.OK)
	r.clock.Advance(5 * time.Second)
	if got := r.post("key-search", chat("x")); got.header.Get("X-Tollgate-Provider") != "primary" {
		t.Fatalf("the probe should have gone to primary, got %s", got.header.Get("X-Tollgate-Provider"))
	}
}

func TestHangingProviderIsTimedOutAndFailedOver(t *testing.T) {
	r := newRig(t, nil)
	r.primary.SetMode(mock.Hang)
	started := time.Now()
	got := r.post("key-search", chat("x"))
	if got.status != 200 || got.header.Get("X-Tollgate-Provider") != "backup" {
		t.Fatalf("%d %s", got.status, got.body)
	}
	if elapsed := time.Since(started); elapsed < 150*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("took %v, want about one 150 ms timeout", elapsed)
	}
}

func TestProviderRejectionIsFinalAndPassedThrough(t *testing.T) {
	r := newRig(t, nil)
	// The gateway accepts a request with messages; the provider refuses its odd shape.
	got := r.post("key-search", map[string]any{"model": "fast", "messages": []any{map[string]any{"role": "user"}}, "stream": false, "max_tokens": 1, "n": "x"})
	if got.status != 200 {
		t.Fatalf("baseline: %d %s", got.status, got.body)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `{"error":{"message":"context too long","type":"invalid_request_error"}}`)
	}))
	defer bad.Close()
	r2 := newRig(t, func(c *config.Config) {
		p := c.Providers["primary"]
		p.BaseURL = bad.URL + "/v1"
		c.Providers["primary"] = p
	})
	got = r2.post("key-search", chat("x"))
	if got.status != 400 || !strings.Contains(got.body, "context too long") {
		t.Fatalf("a provider's 400 should reach the caller as is: %d %s", got.status, got.body)
	}
	if r2.backup.Requests.Load() != 0 {
		t.Fatal("a 400 is the caller's fault; the backup must not be asked the same question")
	}
	if u := r2.usage("search"); u.ReservedNano != 0 || u.SpentNano != 0 {
		t.Fatalf("a rejected request costs nothing and holds nothing: %+v", u)
	}
}

func TestWhenEveryProviderFails(t *testing.T) {
	r := newRig(t, func(c *config.Config) {
		m := c.Models["fast"]
		m.MaxPasses, m.BackoffMS = 2, 1
		c.Models["fast"] = m
	})
	r.primary.SetMode(mock.Down)
	r.backup.SetMode(mock.Down)
	if got := r.post("key-search", chat("x")); got.status != 503 || !strings.Contains(got.body, "all providers failed") {
		t.Fatalf("%d %s", got.status, got.body)
	}
	if r.primary.Requests.Load() != 2 || r.backup.Requests.Load() != 2 {
		t.Fatal("two passes over two targets")
	}
	// Both circuits are now open (3 failures needs one more request).
	r.post("key-search", chat("x"))
	got := r.post("key-search", chat("x"))
	if got.status != 503 || got.errorType() != "no_healthy_upstream" {
		t.Fatalf("with every circuit open the gateway should fail fast: %d %s", got.status, got.body)
	}

	throttled := newRig(t, nil)
	throttled.primary.SetMode(mock.Throttle)
	throttled.backup.SetMode(mock.Throttle)
	got = throttled.post("key-search", chat("x"))
	if got.status != 429 || got.header.Get("Retry-After") != "1" {
		t.Fatalf("when providers throttle, the caller is told to retry: %d %v", got.status, got.header)
	}
}

func TestRequestRateLimit(t *testing.T) {
	r := newRig(t, func(c *config.Config) {
		team := c.Teams["search"]
		team.RequestsPerMin = 2
		c.Teams["search"] = team
	})
	r.post("key-search", chat("x"))
	r.post("key-search", chat("x"))
	got := r.post("key-search", chat("x"))
	if got.status != 429 || got.errorType() != "rate_limit_requests" || got.header.Get("Retry-After") != "30" {
		t.Fatalf("%d %s %v", got.status, got.body, got.header)
	}
	if other := r.post("key-ads", chat("x")); other.status != 200 {
		t.Fatal("one team's limit must not affect another")
	}
	r.clock.Advance(30 * time.Second)
	if got := r.post("key-search", chat("x")); got.status != 200 {
		t.Fatal("the limit refills over time")
	}
}

func TestTokenRateLimitReservesThenReconciles(t *testing.T) {
	r := newRig(t, func(c *config.Config) {
		team := c.Teams["search"]
		team.TokensPerMin = 300
		c.Teams["search"] = team
	})
	// Each request reserves 8 + max_tokens 100 = 108 and really uses 8 + 50 = 58.
	// Reserving alone would allow two (2 x 108 = 216); returning the unused part allows four.
	for i := 0; i < 4; i++ {
		if got := r.post("key-search", chat(prompt16, "max_tokens", 100)); got.status != 200 {
			t.Fatalf("request %d: %d %s", i, got.status, got.body)
		}
	}
	// 4 x 58 = 232 used, 68 left: not enough to reserve another 108.
	got := r.post("key-search", chat(prompt16, "max_tokens", 100))
	if got.status != 429 || got.errorType() != "rate_limit_tokens" || got.header.Get("Retry-After") == "" {
		t.Fatalf("%d %s", got.status, got.body)
	}
	huge := r.post("key-search", chat(prompt16, "max_tokens", 1000))
	if huge.status != 429 || !strings.Contains(huge.body, "more than team search may use in a whole window") {
		t.Fatalf("a request that can never fit should say so: %s", huge.body)
	}
	if r.primary.Requests.Load() != 4 {
		t.Fatal("refused requests must not reach the provider")
	}
}

func TestBudgetIsEnforcedAndReleasedOnFailure(t *testing.T) {
	r := newRig(t, func(c *config.Config) {
		team := c.Teams["search"]
		team.BudgetUSD, team.BudgetWindow = 0.001, "day" // 1,000,000 nano-dollars
		c.Teams["search"] = team
	})
	// Worst case per request: 8 x $3/M + 100 x $6/M = 624,000 nano. Real cost on primary: 108,000.
	r.primary.SetMode(mock.Down)
	r.backup.SetMode(mock.Down)
	r.post("key-search", chat(prompt16, "max_tokens", 100))
	if u := r.usage("search"); u.ReservedNano != 0 || u.SpentNano != 0 {
		t.Fatalf("a failed request must give its reservation back: %+v", u)
	}
	r.primary.SetMode(mock.OK)
	for i := 0; i < 4; i++ {
		if got := r.post("key-search", chat(prompt16, "max_tokens", 100)); got.status != 200 {
			t.Fatalf("request %d: %d %s", i, got.status, got.body)
		}
	}
	// Spent 432,000. Another worst case of 624,000 would pass the cap.
	got := r.post("key-search", chat(prompt16, "max_tokens", 100))
	if got.status != 429 || got.errorType() != "budget_exceeded" {
		t.Fatalf("%d %s", got.status, got.body)
	}
	if u := r.usage("search"); u.SpentNano != 432_000 || u.SpentNano > u.CapNano {
		t.Fatalf("ledger: %+v", u)
	}
	r.clock.Advance(24 * time.Hour)
	if got := r.post("key-search", chat(prompt16, "max_tokens", 100)); got.status != 200 {
		t.Fatal("a daily budget resets the next day")
	}
}

func cached(c *config.Config) { c.Cache = config.Cache{Enabled: true, TTLSeconds: 60} }

func TestCacheServesRepeatsOfDeterministicRequests(t *testing.T) {
	r := newRig(t, cached)
	first := r.post("key-search", chat(prompt16, "temperature", 0))
	second := r.post("key-search", chat(prompt16, "temperature", 0))
	if first.header.Get("X-Tollgate-Cache") != "miss" || second.header.Get("X-Tollgate-Cache") != "hit" || first.body != second.body {
		t.Fatalf("cache headers: %q then %q", first.header.Get("X-Tollgate-Cache"), second.header.Get("X-Tollgate-Cache"))
	}
	if second.header.Get("X-Tollgate-Cost-Usd") != "0.000000000" {
		t.Fatal("a cache hit costs nothing")
	}
	u := r.usage("search")
	if r.primary.Requests.Load() != 1 || u.SpentNano != 108_000 || u.SavedNano != 108_000 || u.CacheHits != 1 || u.Requests != 2 {
		t.Fatalf("provider calls %d, ledger %+v", r.primary.Requests.Load(), u)
	}

	// Sampled output is never cached, and neither is a request with no temperature.
	for _, body := range []map[string]any{chat(prompt16, "temperature", 0.7), chat(prompt16)} {
		r.post("key-search", body)
		if got := r.post("key-search", body); got.header.Get("X-Tollgate-Cache") != "" {
			t.Fatalf("should not be cached: %v", body)
		}
	}
	// Another team asking the same thing does not see this team's cached answer.
	if got := r.post("key-ads", chat(prompt16, "temperature", 0)); got.header.Get("X-Tollgate-Cache") != "miss" {
		t.Fatal("the cache is scoped to the team by default")
	}
	r.clock.Advance(61 * time.Second)
	if got := r.post("key-search", chat(prompt16, "temperature", 0)); got.header.Get("X-Tollgate-Cache") != "miss" {
		t.Fatal("entries expire")
	}

	shared := newRig(t, func(c *config.Config) { c.Cache = config.Cache{Enabled: true, Scope: "global"} })
	shared.post("key-search", chat(prompt16, "temperature", 0))
	if got := shared.post("key-ads", chat(prompt16, "temperature", 0)); got.header.Get("X-Tollgate-Cache") != "hit" {
		t.Fatal("global scope shares answers across teams")
	}
}

func burst(r *rig, n int, body map[string]any) map[string]int {
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := map[string]int{}
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got := r.post("key-search", body)
			mu.Lock()
			defer mu.Unlock()
			if got.status != 200 {
				seen["failed"]++
			}
			seen[got.header.Get("X-Tollgate-Cache")]++
		}()
	}
	wg.Wait()
	return seen
}

func TestConcurrentIdenticalRequestsMakeOneUpstreamCall(t *testing.T) {
	r := newRig(t, cached)
	r.primary.TTFB = 100 * time.Millisecond
	seen := burst(r, 30, chat(prompt16, "temperature", 0))
	if r.primary.Requests.Load() != 1 || seen["miss"] != 1 || seen["coalesced"] != 29 || seen["failed"] != 0 {
		t.Fatalf("provider calls %d, results %v", r.primary.Requests.Load(), seen)
	}
	u := r.usage("search")
	if u.SpentNano != 108_000 || u.SavedNano != 29*108_000 || u.ReservedNano != 0 {
		t.Fatalf("one request is paid for and 29 are saved: %+v", u)
	}

	// With coalescing off, the same burst misses the cache thirty times.
	plain := newRig(t, func(c *config.Config) { cached(c); c.Features.NoCoalesce = true })
	plain.primary.TTFB = 100 * time.Millisecond
	burst(plain, 30, chat(prompt16, "temperature", 0))
	if got := plain.primary.Requests.Load(); got != 30 {
		t.Fatalf("without coalescing the provider saw %d calls, want 30", got)
	}
}

func readStream(t *testing.T, r *rig, body map[string]any, stopAfter int) (events []string, cancel func()) {
	t.Helper()
	encoded, _ := json.Marshal(body)
	ctx, stop := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, r.url+"/v1/chat/completions", bytes.NewReader(encoded))
	req.Header.Set("Authorization", "Bearer key-search")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream response: %d %v", resp.StatusCode, resp.Header)
	}
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		if line := scanner.Text(); strings.HasPrefix(line, "data: ") {
			events = append(events, strings.TrimPrefix(line, "data: "))
			if stopAfter > 0 && len(events) == stopAfter {
				break
			}
		}
	}
	return events, func() { stop(); resp.Body.Close() }
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if done() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestStreamIsRelayedAndBilledFromItsUsageChunk(t *testing.T) {
	r := newRig(t, nil)
	events, done := readStream(t, r, chat(prompt16, "stream", true), 0)
	done()
	// 50 tokens in chunks of 10, one usage chunk, then [DONE].
	if len(events) != 7 || events[6] != "[DONE]" || !strings.Contains(events[5], `"completion_tokens":50`) {
		t.Fatalf("events: %q", events)
	}
	waitFor(t, "the ledger", func() bool { return r.usage("search").Requests == 1 })
	if u := r.usage("search"); u.SpentNano != 108_000 || u.CompletionTokens != 50 {
		t.Fatalf("ledger: %+v", u)
	}

	// A provider that sends no usage chunk is billed from the text that came through.
	r.primary.OmitUsage = true
	_, done = readStream(t, r, chat(prompt16, "stream", true), 0)
	done()
	waitFor(t, "the ledger", func() bool { return r.usage("search").Requests == 2 })
	if u := r.usage("search"); u.SpentNano != 216_000 {
		t.Fatalf("estimated usage should match here: %+v", u)
	}
}

func TestCallerHangingUpStopsTheProvider(t *testing.T) {
	r := newRig(t, nil)
	r.primary.FixedCompletion, r.primary.PerToken = 400, 2*time.Millisecond
	_, hangUp := readStream(t, r, chat(prompt16, "stream", true, "max_tokens", 400), 3)
	hangUp()
	waitFor(t, "the ledger", func() bool { return r.usage("search").Requests == 1 })
	time.Sleep(150 * time.Millisecond) // long enough for a provider that kept going to finish
	generated := r.primary.CompletionTokens.Load()
	if generated >= 200 {
		t.Fatalf("the provider generated %d of 400 tokens after the caller left at 30", generated)
	}
	u := r.usage("search")
	if u.CompletionTokens < 30 || u.CompletionTokens > generated || u.ReservedNano != 0 {
		t.Fatalf("billed %d tokens for %d generated: %+v", u.CompletionTokens, generated, u)
	}
}

func TestAdminAndIntrospectionEndpoints(t *testing.T) {
	r := newRig(t, nil)
	r.post("key-search", chat(prompt16))
	if got := r.do("GET", "/v1/usage", "key-search", nil); got.status != 401 {
		t.Fatal("a team key is not an admin key")
	}
	got := r.do("GET", "/v1/usage", "admin", nil)
	if got.status != 200 || !strings.Contains(got.body, `"team":"search"`) || !strings.Contains(got.body, `"spent_nano":108000`) {
		t.Fatalf("%d %s", got.status, got.body)
	}
	models := r.do("GET", "/v1/models", "key-ads", nil)
	if !strings.Contains(models.body, `"id":"fast"`) || strings.Contains(models.body, "solo") {
		t.Fatalf("a team sees only its own models: %s", models.body)
	}
	if r.do("GET", "/healthz", "", nil).body != "ok\n" {
		t.Fatal("healthz")
	}
	metrics := r.do("GET", "/metrics", "", nil).body
	for _, want := range []string{
		`tollgate_requests_total{team="search",model="fast",status="200"} 1`,
		`tollgate_tokens_total{team="search",model="fast",kind="completion"} 50`,
		`tollgate_upstream_attempts_total{provider="primary",outcome="ok"} 1`,
		`tollgate_request_seconds_count{model="fast"} 1`,
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics missing %s", want)
		}
	}
	if got := r.do("POST", "/v1/embeddings", "key-search", nil); got.status != 404 {
		t.Fatalf("unknown routes are 404, got %d", got.status)
	}
}

func TestSpendSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	withLedger := func(c *config.Config) { c.LedgerPath = path }
	first := newRig(t, withLedger)
	first.post("key-search", chat(prompt16))
	first.post("key-search", chat(prompt16))
	_ = first.gw.Close()
	second := newRig(t, withLedger)
	if u := second.usage("search"); u.SpentNano != 216_000 || u.Requests != 2 {
		t.Fatalf("after restart: %+v", u)
	}
}
