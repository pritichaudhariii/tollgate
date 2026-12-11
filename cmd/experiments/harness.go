package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pritichaudhariii/tollgate/internal/clock"
	"github.com/pritichaudhariii/tollgate/internal/config"
	"github.com/pritichaudhariii/tollgate/internal/gateway"
	"github.com/pritichaudhariii/tollgate/internal/mock"
)

var client = &http.Client{Transport: &http.Transport{MaxIdleConns: 1024, MaxIdleConnsPerHost: 1024}}

// bed is a gateway in front of mock providers, all on real sockets.
type bed struct {
	gw      *gateway.Gateway
	url     string
	servers []*httptest.Server
}

func (b *bed) close() {
	_ = b.gw.Close()
	for _, s := range b.servers {
		s.Close()
	}
}

func serve(h http.Handler) *httptest.Server { return httptest.NewServer(h) }

// newBed builds a gateway. Provider base URLs in cfg are filled in from mocks.
func newBed(cfg *config.Config, mocks map[string]*mock.Server) *bed {
	b := &bed{}
	for name, m := range mocks {
		s := serve(m)
		b.servers = append(b.servers, s)
		p := cfg.Providers[name]
		p.BaseURL = s.URL + "/v1"
		cfg.Providers[name] = p
	}
	encoded, _ := json.Marshal(cfg)
	parsed, err := config.Parse(encoded)
	must(err)
	b.gw, err = gateway.New(parsed, clock.Real{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	must(err)
	front := serve(b.gw)
	b.servers = append(b.servers, front)
	b.url = front.URL
	return b
}

func team(key string, models ...string) config.Team {
	return config.Team{KeySHA256: []string{config.HashKey(key)}, Models: models}
}

func body(prompt string, extra ...any) []byte {
	m := map[string]any{"model": "chat", "messages": []map[string]string{{"role": "user", "content": prompt}}}
	for i := 0; i+1 < len(extra); i += 2 {
		m[extra[i].(string)] = extra[i+1]
	}
	out, _ := json.Marshal(m)
	return out
}

type sample struct {
	ok      bool
	status  int
	latency time.Duration
}

func post(url, key string, payload []byte, timeout time.Duration) sample {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/chat/completions", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+key)
	started := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return sample{latency: time.Since(started)}
	}
	_, err = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return sample{ok: err == nil && resp.StatusCode == 200, status: resp.StatusCode, latency: time.Since(started)}
}

// readEvents opens a stream, reads n events and hangs up.
func readEvents(url, key string, payload []byte, n int) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/chat/completions", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	scanner := bufio.NewScanner(resp.Body)
	for seen := 0; seen < n && scanner.Scan(); {
		if strings.HasPrefix(scanner.Text(), "data: ") {
			seen++
		}
	}
}

// pool runs jobs on a fixed number of workers and returns one sample per job.
func pool(workers, jobs int, run func(i int) sample) []sample {
	out := make([]sample, jobs)
	next := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				out[i] = run(i)
			}
		}()
	}
	for i := 0; i < jobs; i++ {
		next <- i
	}
	close(next)
	wg.Wait()
	return out
}

func successes(samples []sample) int {
	n := 0
	for _, s := range samples {
		if s.ok {
			n++
		}
	}
	return n
}

// percentile returns the p-th percentile latency in milliseconds.
func percentile(samples []sample, p float64) float64 {
	if len(samples) == 0 {
		return 0
	}
	sorted := make([]time.Duration, len(samples))
	for i, s := range samples {
		sorted[i] = s.latency
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	index := min(len(sorted)-1, int(p*float64(len(sorted))))
	return round(float64(sorted[index])/float64(time.Millisecond), 2)
}

// mean returns the mean latency in milliseconds.
func mean(samples []sample) float64 {
	var total time.Duration
	for _, s := range samples {
		total += s.latency
	}
	return round(float64(total)/float64(max(1, len(samples)))/float64(time.Millisecond), 1)
}

func round(v float64, places int) float64 {
	scale := 1.0
	for i := 0; i < places; i++ {
		scale *= 10
	}
	return float64(int64(v*scale+0.5)) / scale
}

func usd(nano int64) float64 { return round(float64(nano)/1e9, 4) }
