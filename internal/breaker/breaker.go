// Package breaker is a circuit breaker for one upstream provider.
package breaker

import (
	"sync"
	"time"

	"github.com/pritichaudhariii/tollgate/internal/clock"
)

// State of a breaker.
type State int

// The three states. Closed lets traffic through; Open refuses it; HalfOpen
// lets exactly one request through to find out whether the provider is back.
const (
	Closed State = iota
	Open
	HalfOpen
)

func (s State) String() string {
	return [...]string{"closed", "open", "half-open"}[s]
}

// Breaker opens after a run of consecutive failures and probes again after a
// cooldown. Without it, every request during an outage pays the provider's full
// timeout before failing over.
type Breaker struct {
	mu        sync.Mutex
	clock     clock.Clock
	threshold int
	cooldown  time.Duration
	state     State
	failures  int
	openedAt  time.Time
	probing   bool
}

// New returns a closed breaker. A nil *Breaker never trips.
func New(c clock.Clock, threshold int, cooldown time.Duration) *Breaker {
	if threshold <= 0 {
		return nil
	}
	return &Breaker{clock: c, threshold: threshold, cooldown: cooldown}
}

// Allow reports whether a request may be sent. Every allowed request must be
// followed by exactly one call to Success or Failure.
func (b *Breaker) Allow() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Closed:
		return true
	case Open:
		if b.clock.Now().Sub(b.openedAt) < b.cooldown {
			return false
		}
		b.state, b.probing = HalfOpen, true
		return true
	default: // HalfOpen: one probe at a time
		if b.probing {
			return false
		}
		b.probing = true
		return true
	}
}

// Success records a healthy response and closes the breaker.
func (b *Breaker) Success() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state, b.failures, b.probing = Closed, 0, false
}

// Failure records a failed attempt.
func (b *Breaker) Failure() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures++
	if b.state == HalfOpen || b.failures >= b.threshold {
		b.state, b.openedAt, b.probing = Open, b.clock.Now(), false
	}
}

// Abandon gives back an allowed request that says nothing about the provider,
// such as one the caller cancelled. A half-open breaker goes back to open with
// its cooldown already served, so the next request probes again.
func (b *Breaker) Abandon() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == HalfOpen {
		b.state, b.probing = Open, false
	}
}

// State returns the current state without changing it.
func (b *Breaker) State() State {
	if b == nil {
		return Closed
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}
