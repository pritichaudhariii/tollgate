// Package mock is a stand-in LLM provider with the failure modes of a real one.
//
// It answers the chat completions API with deterministic sizes and timings,
// counts everything it is asked to do, and can be told to hang, refuse, throttle
// or run out of capacity. The tests and the experiments both use it, so the
// gateway is always measured against something that can misbehave on command.
package mock

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pritichaudhariii/tollgate/internal/limit"
	"github.com/pritichaudhariii/tollgate/internal/openai"
)

// Mode is how the provider is behaving right now.
type Mode int32

// OK answers normally. Hang accepts the connection and never answers, like a
// provider whose load balancer is up and whose backends are not. Down answers
// 503 at once. Throttle answers 429 with a Retry-After.
const (
	OK Mode = iota
	Hang
	Down
	Throttle
)

// Server is one mock provider.
type Server struct {
	TTFB            time.Duration // time to first byte
	PerToken        time.Duration // generation time per completion token
	ChunkTokens     int           // tokens per streamed chunk
	FixedCompletion int           // completion length; 0 derives one from the prompt
	Capacity        *limit.Bucket // provider-wide tokens per window; nil is unlimited
	OmitUsage       bool          // leave the usage chunk out of streams, as some providers do

	mode atomic.Int32

	Requests         atomic.Int64 // requests received, in any mode
	Served           atomic.Int64 // requests answered with a completion
	Throttled        atomic.Int64 // requests refused for capacity
	PromptTokens     atomic.Int64
	CompletionTokens atomic.Int64 // tokens generated, including for callers who left
}

// SetMode changes how the provider behaves from now on.
func (s *Server) SetMode(m Mode) { s.mode.Store(int32(m)) }

func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	select {
	case <-time.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Server) completionTokens(req *openai.Request) int {
	n := s.FixedCompletion
	if n == 0 {
		h := fnv.New32a()
		_, _ = h.Write(req.Canonical())
		n = 40 + int(h.Sum32()%160)
	}
	if req.MaxTokens > 0 {
		n = min(n, req.MaxTokens)
	}
	return n
}

// ServeHTTP implements POST .../chat/completions.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.Requests.Add(1)
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
		openai.WriteError(w, http.StatusNotFound, "not_found", "unknown endpoint")
		return
	}
	body, _ := io.ReadAll(r.Body)
	req, err := openai.Parse(body)
	if err != nil {
		openai.WriteError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	switch Mode(s.mode.Load()) {
	case Hang:
		<-r.Context().Done()
		return
	case Down:
		openai.WriteError(w, http.StatusServiceUnavailable, "overloaded", "the service is unavailable")
		return
	case Throttle:
		w.Header().Set("Retry-After", "1")
		openai.WriteError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "slow down")
		return
	}
	prompt := openai.EstimateTokens(req.Messages)
	n := s.completionTokens(req)
	// An account over its quota is refused whatever the size of the request, and
	// a request that is let in is charged in full even if that overdraws the
	// quota. One very large request can therefore lock every caller out.
	if s.Capacity != nil && s.Capacity.Level() <= 0 {
		s.Throttled.Add(1)
		w.Header().Set("Retry-After", "1")
		openai.WriteError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "provider capacity exhausted")
		return
	}
	s.Capacity.Adjust(-(prompt + int64(n)))
	s.Served.Add(1)
	s.PromptTokens.Add(prompt)
	usage := fmt.Sprintf(`{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d}`, prompt, n, prompt+int64(n))
	if req.Stream {
		s.stream(w, r, req, n, usage)
		return
	}
	// A provider keeps generating, and billing, after a non-streaming caller
	// hangs up, so the tokens are counted whether or not anyone reads them.
	s.CompletionTokens.Add(int64(n))
	if !sleep(r.Context(), s.TTFB+time.Duration(n)*s.PerToken) {
		return
	}
	content, _ := json.Marshal(strings.Repeat("tok ", n))
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"id":"chatcmpl-mock","object":"chat.completion","model":%q,"choices":[{"index":0,`+
		`"message":{"role":"assistant","content":%s},"finish_reason":"stop"}],"usage":%s}`, req.Model, content, usage)
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request, req *openai.Request, n int, usage string) {
	if !sleep(r.Context(), s.TTFB) {
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	flusher := http.NewResponseController(w)
	step := max(1, s.ChunkTokens)
	for sent := 0; sent < n; sent += step {
		size := min(step, n-sent)
		// Generation stops when the caller disconnects; tokens made so far are billed.
		if !sleep(r.Context(), time.Duration(size)*s.PerToken) {
			return
		}
		s.CompletionTokens.Add(int64(size))
		content, _ := json.Marshal(strings.Repeat("tok ", size))
		fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-mock\",\"object\":\"chat.completion.chunk\",\"model\":%q,"+
			"\"choices\":[{\"index\":0,\"delta\":{\"content\":%s}}]}\n\n", req.Model, content)
		if flusher.Flush() != nil {
			return
		}
	}
	if !s.OmitUsage {
		fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-mock\",\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":%s}\n\n", usage)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	_ = flusher.Flush()
}
