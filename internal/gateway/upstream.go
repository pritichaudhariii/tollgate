package gateway

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/pritichaudhariii/tollgate/internal/openai"
)

// upstreamError is a failure to get a usable answer from any provider. When body
// is set, it is a provider's own error (a 400, say) passed through unchanged.
type upstreamError struct {
	status     int
	kind       string
	message    string
	retryAfter string
	body       []byte
}

func (e *upstreamError) Error() string { return e.message }

func retryable(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// send finds a provider that accepts the request. On success the response has
// status 200 and an open body, and the caller must call stop when done with it.
//
// Targets are tried in order of preference. A target whose circuit is open is
// skipped without waiting. A failure that could be the provider's fault (a
// timeout, a 5xx, a 429) moves on to the next target; an answer that is the
// caller's fault (a 400) is final, because another provider would say the same.
func (g *Gateway) send(ctx context.Context, c *call) (*http.Response, target, func(), error) {
	var last *upstreamError
	for pass := 0; pass < c.route.passes; pass++ {
		if pass > 0 {
			select {
			case <-time.After(c.route.backoff << (pass - 1)):
			case <-ctx.Done():
				return nil, target{}, nil, ctx.Err()
			}
		}
		for _, tg := range c.route.targets {
			if !tg.p.breaker.Allow() {
				g.m.attempts.Add(1, tg.p.name, "skipped")
				continue
			}
			resp, stop, err := g.do(ctx, tg, c)
			switch {
			case err != nil && ctx.Err() != nil:
				tg.p.breaker.Abandon()
				return nil, target{}, nil, ctx.Err()
			case err != nil:
				tg.p.breaker.Failure()
				g.m.attempts.Add(1, tg.p.name, "error")
				status, what := http.StatusBadGateway, "could not be reached"
				if errors.Is(err, errTimeout) {
					status, what = http.StatusGatewayTimeout, "timed out"
				}
				last = &upstreamError{status: status, kind: "upstream_error",
					message: "provider " + tg.p.name + " " + what}
			case resp.StatusCode == http.StatusOK:
				tg.p.breaker.Success()
				g.m.attempts.Add(1, tg.p.name, "ok")
				return resp, tg, stop, nil
			default:
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
				resp.Body.Close()
				stop()
				if !retryable(resp.StatusCode) {
					tg.p.breaker.Success() // it answered; the request was the problem
					g.m.attempts.Add(1, tg.p.name, "rejected")
					return nil, target{}, nil, &upstreamError{status: resp.StatusCode, body: body,
						message: "provider " + tg.p.name + " rejected the request"}
				}
				tg.p.breaker.Failure()
				g.m.attempts.Add(1, tg.p.name, "failed")
				last = &upstreamError{status: resp.StatusCode, kind: "upstream_error",
					message:    "provider " + tg.p.name + " returned " + resp.Status,
					retryAfter: resp.Header.Get("Retry-After")}
			}
		}
	}
	if last == nil {
		return nil, target{}, nil, &upstreamError{status: http.StatusServiceUnavailable, kind: "no_healthy_upstream",
			message: "no provider is available for " + c.route.name + ": every circuit is open"}
	}
	if last.status != http.StatusTooManyRequests {
		last.status = max(last.status, http.StatusBadGateway)
		last.retryAfter = ""
	}
	last.message = "all providers failed for " + c.route.name + "; last: " + last.message
	return nil, target{}, nil, last
}

var errTimeout = errors.New("upstream timeout")

// do makes one attempt against one target. The timeout covers the wait for
// response headers and, for a non-streaming request, the body; a stream that has
// started is allowed to run for as long as it keeps going.
func (g *Gateway) do(ctx context.Context, tg target, c *call) (*http.Response, func(), error) {
	attemptCtx, cancel := context.WithCancel(ctx)
	var timedOut atomic.Bool
	timer := time.AfterFunc(tg.p.timeout, func() {
		timedOut.Store(true)
		cancel()
	})
	stop := func() {
		timer.Stop()
		cancel()
	}
	req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost,
		tg.p.baseURL+"/chat/completions", bytes.NewReader(c.req.Upstream(tg.model)))
	if err != nil {
		stop()
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-Id", c.id)
	if tg.p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+tg.p.apiKey)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		stop()
		if timedOut.Load() {
			return nil, nil, errTimeout
		}
		return nil, nil, err
	}
	if c.req.Stream && resp.StatusCode == http.StatusOK {
		timer.Stop()
	}
	return resp, stop, nil
}

// stream relays a server-sent-event response line by line, reading the usage out
// of it as it passes.
func (g *Gateway) stream(w http.ResponseWriter, r *http.Request, c *call) {
	ctx := r.Context()
	if g.cfg.Features.NoCancel {
		ctx = context.WithoutCancel(ctx)
	}
	resp, tg, stop, err := g.send(ctx, c)
	if err != nil {
		g.fail(w, c, err)
		return
	}
	defer stop()
	defer resp.Body.Close()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Tollgate-Provider", tg.p.name)
	w.WriteHeader(http.StatusOK)
	flusher := http.NewResponseController(w)
	_ = flusher.Flush()

	var usage *openai.Usage
	chars := 0
	clientGone := false
	reader := bufio.NewReaderSize(resp.Body, 32<<10)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if data, ok := bytes.CutPrefix(trimmed, []byte("data:")); ok {
				if data = bytes.TrimSpace(data); !bytes.Equal(data, []byte("[DONE]")) {
					chunk := openai.ParseChunk(data)
					chars += chunk.DeltaChars
					if chunk.Usage != nil {
						usage = chunk.Usage
					}
				}
			}
			if !clientGone {
				if _, werr := w.Write(line); werr != nil {
					clientGone = true
				} else if len(trimmed) == 0 {
					clientGone = flusher.Flush() != nil
				}
			}
			if clientGone && !g.cfg.Features.NoCancel {
				break
			}
		}
		if err != nil {
			break
		}
	}

	// A stream cut short has no usage chunk. What was generated is still billed,
	// so it is counted from the text that came through.
	prompt, completion := c.promptEst, int64(chars+3)/4
	if usage != nil {
		prompt, completion = usage.PromptTokens, usage.CompletionTokens
	}
	status := http.StatusOK
	if clientGone || r.Context().Err() != nil {
		status = 499
	}
	g.settle(c, tg.p.name, prompt, completion, prompt*tg.inNano+completion*tg.outNano, status, "")
}
