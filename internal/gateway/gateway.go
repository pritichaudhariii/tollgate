// Package gateway is the HTTP handler that ties the pieces together.
//
// A request passes these gates in order, and the order is deliberate:
//
//	authenticate → request rate → cache → token rate → budget → upstream
//
// The cache sits before the token and budget gates because a cached answer
// spends neither. It sits after the request-rate gate because a caller hammering
// the gateway is a problem whether or not the answers are cached.
package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/pritichaudhariii/tollgate/internal/breaker"
	"github.com/pritichaudhariii/tollgate/internal/budget"
	"github.com/pritichaudhariii/tollgate/internal/cache"
	"github.com/pritichaudhariii/tollgate/internal/clock"
	"github.com/pritichaudhariii/tollgate/internal/config"
	"github.com/pritichaudhariii/tollgate/internal/limit"
	"github.com/pritichaudhariii/tollgate/internal/metrics"
	"github.com/pritichaudhariii/tollgate/internal/openai"
)

type team struct {
	name   string
	models map[string]bool
	reqs   *limit.Bucket
	tokens *limit.Bucket
}

type provider struct {
	name    string
	baseURL string
	apiKey  string
	timeout time.Duration
	breaker *breaker.Breaker
}

type target struct {
	p       *provider
	model   string
	inNano  int64 // nano-dollars per prompt token
	outNano int64 // nano-dollars per completion token
}

type route struct {
	name    string
	targets []target
	passes  int
	backoff time.Duration
	maxIn   int64
	maxOut  int64
}

// Gateway is an http.Handler. Build one with New.
type Gateway struct {
	cfg       *config.Config
	clock     clock.Clock
	log       *slog.Logger
	client    *http.Client
	keys      map[string]*team
	routes    map[string]*route
	providers map[string]*provider
	cache     *cache.Cache
	group     cache.Group
	ledger    *budget.Ledger
	mux       *http.ServeMux
	m         instruments
	registry  *metrics.Registry
}

type instruments struct {
	requests *metrics.Metric
	tokens   *metrics.Metric
	cost     *metrics.Metric
	saved    *metrics.Metric
	cache    *metrics.Metric
	attempts *metrics.Metric
	limited  *metrics.Metric
	breaker  *metrics.Metric
	latency  *metrics.Metric
}

// New builds a gateway from a validated configuration.
func New(cfg *config.Config, c clock.Clock, log *slog.Logger) (*Gateway, error) {
	g := &Gateway{
		cfg:       cfg,
		clock:     c,
		log:       log,
		keys:      map[string]*team{},
		routes:    map[string]*route{},
		providers: map[string]*provider{},
		ledger:    budget.New(c, cfg.Features.NaiveBudget),
		registry:  &metrics.Registry{},
		client: &http.Client{Transport: &http.Transport{
			MaxIdleConns:        512,
			MaxIdleConnsPerHost: 256,
			IdleConnTimeout:     90 * time.Second,
		}},
	}
	for name, pc := range cfg.Providers {
		p := &provider{name: name, baseURL: pc.BaseURL, apiKey: pc.APIKey, timeout: ms(pc.TimeoutMS)}
		if !cfg.Features.NoBreaker {
			p.breaker = breaker.New(c, pc.Breaker.Failures, ms(pc.Breaker.CooldownMS))
		}
		g.providers[name] = p
	}
	for name, mc := range cfg.Models {
		rt := &route{name: name, passes: mc.MaxPasses, backoff: ms(mc.BackoffMS)}
		for _, tc := range mc.Targets {
			tg := target{
				p:       g.providers[tc.Provider],
				model:   tc.Model,
				inNano:  int64(math.Round(tc.InputUSDPerMTok * 1000)),
				outNano: int64(math.Round(tc.OutputUSDPerMTok * 1000)),
			}
			rt.targets = append(rt.targets, tg)
			rt.maxIn, rt.maxOut = max(rt.maxIn, tg.inNano), max(rt.maxOut, tg.outNano)
		}
		g.routes[name] = rt
	}
	for name, tc := range cfg.Teams {
		window := ms(tc.LimitWindowMS)
		t := &team{
			name:   name,
			models: map[string]bool{},
			reqs:   limit.NewBucket(c, tc.RequestsPerMin, window),
			tokens: limit.NewBucket(c, tc.TokensPerMin, window),
		}
		for _, model := range tc.Models {
			t.models[model] = true
		}
		for _, key := range tc.KeySHA256 {
			g.keys[key] = t
		}
		g.ledger.AddTeam(name, int64(math.Round(tc.BudgetUSD*budget.NanoPerUSD)), tc.BudgetWindow)
	}
	if cfg.LedgerPath != "" {
		if err := g.ledger.Attach(cfg.LedgerPath); err != nil {
			return nil, fmt.Errorf("ledger: %w", err)
		}
	}
	if cfg.Cache.Enabled {
		g.cache = cache.New(c, cfg.Cache.MaxEntries, time.Duration(cfg.Cache.TTLSeconds)*time.Second)
	}
	g.instrument()
	g.mux = http.NewServeMux()
	g.mux.HandleFunc("POST /v1/chat/completions", g.chat)
	g.mux.HandleFunc("GET /v1/models", g.models)
	g.mux.HandleFunc("GET /v1/usage", g.usage)
	g.mux.HandleFunc("GET /metrics", g.metrics)
	g.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	return g, nil
}

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }

func (g *Gateway) instrument() {
	r := g.registry
	g.m = instruments{
		requests: r.Counter("tollgate_requests_total", "Requests by outcome.", "team", "model", "status"),
		tokens:   r.Counter("tollgate_tokens_total", "Tokens billed by providers.", "team", "model", "kind"),
		cost:     r.Counter("tollgate_cost_usd_total", "Spend in US dollars.", "team", "model"),
		saved:    r.Counter("tollgate_saved_usd_total", "Spend avoided by the cache.", "team", "model"),
		cache:    r.Counter("tollgate_cache_total", "Cache lookups by result.", "result"),
		attempts: r.Counter("tollgate_upstream_attempts_total", "Upstream attempts by outcome.", "provider", "outcome"),
		limited:  r.Counter("tollgate_rejected_total", "Requests refused before reaching a provider.", "team", "reason"),
		breaker:  r.Gauge("tollgate_breaker_open", "1 while a provider's circuit is open.", "provider"),
		latency: r.Histogram("tollgate_request_seconds", "End-to-end request time.",
			[]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}, "model"),
	}
}

// ServeHTTP makes the gateway an http.Handler.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if p := recover(); p != nil && p != http.ErrAbortHandler {
			g.log.Error("panic", "path", r.URL.Path, "panic", p)
			openai.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		}
	}()
	g.mux.ServeHTTP(w, r)
}

// Close flushes the ledger.
func (g *Gateway) Close() error { return g.ledger.Close() }

// Usage returns every team's position in its budget period.
func (g *Gateway) Usage() []budget.Usage { return g.ledger.Snapshot() }

// Metric returns a counter's value, for tests and experiments.
func (g *Gateway) Metric(name string, labelValues ...string) float64 {
	switch name {
	case "attempts":
		return g.m.attempts.Value(labelValues...)
	case "cache":
		return g.m.cache.Value(labelValues...)
	case "rejected":
		return g.m.limited.Value(labelValues...)
	}
	return 0
}

func bearer(r *http.Request) string {
	key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(key)
}

// authenticate maps a caller's key to its team. Only hashes are compared, so
// lookup time does not depend on how much of a guessed key is right.
func (g *Gateway) authenticate(w http.ResponseWriter, r *http.Request) *team {
	key := bearer(r)
	if t := g.keys[config.HashKey(key)]; key != "" && t != nil {
		return t
	}
	openai.WriteError(w, http.StatusUnauthorized, "invalid_api_key", "missing or unknown API key")
	return nil
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "tg-" + hex.EncodeToString(b[:])
}

func retryAfter(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
}

func (g *Gateway) reject(w http.ResponseWriter, t *team, reason, message string, wait time.Duration) {
	g.m.limited.Add(1, t.name, reason)
	if wait > 0 {
		retryAfter(w, wait)
	}
	openai.WriteError(w, http.StatusTooManyRequests, reason, message)
}

// call is everything the gateway knows about one request while it is in flight.
type call struct {
	id        string
	team      *team
	route     *route
	req       *openai.Request
	start     time.Time
	promptEst int64
	estTokens int64
	estCost   int64
}

func (g *Gateway) chat(w http.ResponseWriter, r *http.Request) {
	t := g.authenticate(w, r)
	if t == nil {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, g.cfg.MaxBodyBytes))
	if err != nil {
		openai.WriteError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body too large")
		return
	}
	req, err := openai.Parse(body)
	if err != nil {
		openai.WriteError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	rt := g.routes[req.Model]
	if rt == nil || !t.models[req.Model] {
		openai.WriteError(w, http.StatusNotFound, "model_not_found",
			fmt.Sprintf("model %q does not exist or team %s may not use it", req.Model, t.name))
		return
	}
	maxOut := int64(req.MaxTokens)
	if maxOut == 0 {
		maxOut = int64(g.cfg.DefaultMaxTokens)
	}
	c := &call{id: newID(), team: t, route: rt, req: req, start: g.clock.Now()}
	c.promptEst = openai.EstimateTokens(req.Messages)
	c.estTokens = c.promptEst + maxOut
	c.estCost = c.promptEst*rt.maxIn + maxOut*rt.maxOut
	w.Header().Set("X-Tollgate-Request-Id", c.id)

	if ok, wait := t.reqs.Take(1); !ok {
		g.reject(w, t, "rate_limit_requests", "request rate limit reached for team "+t.name, wait)
		return
	}

	key, cacheable := g.cacheKey(c)
	if cacheable {
		if entry, ok := g.cache.Get(key); ok {
			g.m.cache.Add(1, "hit")
			g.finishCached(w, c, entry, "hit")
			return
		}
	}

	if t.tokens.TooLarge(c.estTokens) {
		g.reject(w, t, "rate_limit_tokens", fmt.Sprintf(
			"this request needs about %d tokens, more than team %s may use in a whole window", c.estTokens, t.name), 0)
		return
	}
	if ok, wait := t.tokens.Take(c.estTokens); !ok {
		g.reject(w, t, "rate_limit_tokens", "token rate limit reached for team "+t.name, wait)
		return
	}
	if !g.ledger.Reserve(t.name, c.estCost) {
		t.tokens.Adjust(c.estTokens)
		g.reject(w, t, "budget_exceeded", "team "+t.name+" has reached its budget for this period", 0)
		return
	}

	if req.Stream {
		g.stream(w, r, c)
		return
	}

	fetch := func(ctx context.Context) (cache.Entry, error) {
		entry, err := g.fetch(ctx, c)
		if err == nil && cacheable {
			g.cache.Put(key, entry)
		}
		return entry, err
	}
	var entry cache.Entry
	shared := false
	if cacheable && !g.cfg.Features.NoCoalesce {
		// The upstream call must outlive the caller that started it: others may be
		// waiting on the same result.
		entry, shared, err = g.group.Do(key, func() (cache.Entry, error) {
			return fetch(context.WithoutCancel(r.Context()))
		})
	} else {
		entry, err = fetch(r.Context())
	}
	if cacheable {
		g.m.cache.Add(1, map[bool]string{true: "coalesced", false: "miss"}[shared])
	}
	if err != nil {
		g.fail(w, c, err)
		return
	}
	if shared {
		t.tokens.Adjust(c.estTokens)
		g.ledger.Release(t.name, c.estCost)
		g.finishCached(w, c, entry, "coalesced")
		return
	}
	g.settle(c, entry.Provider, entry.PromptTokens, entry.CompletionTokens, entry.CostNano, http.StatusOK, cacheLabel(cacheable))
	g.respond(w, c, entry, cacheLabel(cacheable), entry.CostNano)
}

func cacheLabel(cacheable bool) string {
	if cacheable {
		return "miss"
	}
	return ""
}

// cacheKey returns the key for a request that may be answered from the cache.
// Only requests that ask for deterministic output qualify: caching a sampled
// answer would turn one random draw into the answer everyone gets.
func (g *Gateway) cacheKey(c *call) (string, bool) {
	if g.cache == nil || c.req.Stream || c.req.Temperature == nil || *c.req.Temperature != 0 {
		return "", false
	}
	h := sha256.New()
	if g.cfg.Cache.Scope == "team" {
		h.Write([]byte(c.team.name))
	}
	h.Write([]byte{0})
	h.Write(c.req.Canonical())
	return hex.EncodeToString(h.Sum(nil)), true
}

// fetch gets a complete response from upstream.
func (g *Gateway) fetch(ctx context.Context, c *call) (cache.Entry, error) {
	resp, tg, stop, err := g.send(ctx, c)
	if err != nil {
		return cache.Entry{}, err
	}
	defer stop()
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		tg.p.breaker.Failure()
		return cache.Entry{}, &upstreamError{status: http.StatusBadGateway, kind: "upstream_error",
			message: "provider " + tg.p.name + " closed the response early"}
	}
	usage, ok := openai.ResponseUsage(body)
	if !ok {
		usage = openai.Usage{PromptTokens: c.promptEst, CompletionTokens: int64(len(body)+3) / 4}
	}
	return cache.Entry{
		Body:             body,
		Provider:         tg.p.name,
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		CostNano:         usage.PromptTokens*tg.inNano + usage.CompletionTokens*tg.outNano,
	}, nil
}

// settle replaces the request's reservations with what it really used.
func (g *Gateway) settle(c *call, providerName string, prompt, completion, cost int64, status int, cached string) {
	c.team.tokens.Adjust(c.estTokens - (prompt + completion))
	g.ledger.Commit(c.estCost, budget.Record{
		Time: c.start, RequestID: c.id, Team: c.team.name, Model: c.route.name, Provider: providerName,
		PromptTokens: prompt, CompletionTokens: completion, CostNano: cost, Cache: cached, Status: status,
	})
	g.m.tokens.Add(float64(prompt), c.team.name, c.route.name, "prompt")
	g.m.tokens.Add(float64(completion), c.team.name, c.route.name, "completion")
	g.m.cost.Add(float64(cost)/budget.NanoPerUSD, c.team.name, c.route.name)
	g.observe(c, status)
}

func (g *Gateway) observe(c *call, status int) {
	elapsed := g.clock.Now().Sub(c.start)
	g.m.requests.Add(1, c.team.name, c.route.name, strconv.Itoa(status))
	g.m.latency.Observe(elapsed.Seconds(), c.route.name)
	g.log.Info("request", "id", c.id, "team", c.team.name, "model", c.route.name,
		"status", status, "stream", c.req.Stream, "ms", elapsed.Milliseconds())
}

// finishCached answers from a stored response. It costs the team nothing and
// records what it would have cost.
func (g *Gateway) finishCached(w http.ResponseWriter, c *call, entry cache.Entry, how string) {
	g.ledger.Commit(0, budget.Record{
		Time: c.start, RequestID: c.id, Team: c.team.name, Model: c.route.name, Provider: entry.Provider,
		SavedNano: entry.CostNano, Cache: how, Status: http.StatusOK,
	})
	g.m.saved.Add(float64(entry.CostNano)/budget.NanoPerUSD, c.team.name, c.route.name)
	g.observe(c, http.StatusOK)
	g.respond(w, c, entry, how, 0)
}

func (g *Gateway) respond(w http.ResponseWriter, c *call, entry cache.Entry, cached string, cost int64) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(entry.Body)))
	h.Set("X-Tollgate-Provider", entry.Provider)
	h.Set("X-Tollgate-Cost-Usd", strconv.FormatFloat(float64(cost)/budget.NanoPerUSD, 'f', 9, 64))
	if cached != "" {
		h.Set("X-Tollgate-Cache", cached)
	}
	_, _ = w.Write(entry.Body)
}

// fail gives back the reservations and reports an upstream failure.
func (g *Gateway) fail(w http.ResponseWriter, c *call, err error) {
	c.team.tokens.Adjust(c.estTokens)
	g.ledger.Release(c.team.name, c.estCost)
	ue, ok := err.(*upstreamError)
	if !ok {
		// The caller went away before any provider answered.
		g.observe(c, 499)
		return
	}
	g.observe(c, ue.status)
	if ue.retryAfter != "" {
		w.Header().Set("Retry-After", ue.retryAfter)
	}
	if ue.body != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(ue.status)
		_, _ = w.Write(ue.body)
		return
	}
	openai.WriteError(w, ue.status, ue.kind, ue.message)
}

func (g *Gateway) models(w http.ResponseWriter, r *http.Request) {
	t := g.authenticate(w, r)
	if t == nil {
		return
	}
	type model struct {
		ID     string `json:"id"`
		Object string `json:"object"`
	}
	list := []model{}
	for name := range g.routes {
		if t.models[name] {
			list = append(list, model{name, "model"})
		}
	}
	writeJSON(w, map[string]any{"object": "list", "data": list})
}

func (g *Gateway) usage(w http.ResponseWriter, r *http.Request) {
	want := g.cfg.AdminKeySHA256
	got := config.HashKey(bearer(r))
	if want == "" || subtle.ConstantTimeCompare([]byte(want), []byte(got)) != 1 {
		openai.WriteError(w, http.StatusUnauthorized, "invalid_api_key", "admin key required")
		return
	}
	writeJSON(w, map[string]any{"teams": g.ledger.Snapshot()})
}

func (g *Gateway) metrics(w http.ResponseWriter, _ *http.Request) {
	for name, p := range g.providers {
		open := 0.0
		if p.breaker.State() == breaker.Open {
			open = 1
		}
		g.m.breaker.Set(open, name)
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	_, _ = g.registry.WriteTo(w)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
