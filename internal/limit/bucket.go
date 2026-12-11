// Package limit implements the token bucket used for both request and token
// rate limits.
package limit

import (
	"sync"
	"time"

	"github.com/pritichaudhariii/tollgate/internal/clock"
)

// Bucket is a token bucket that can be overdrawn after the fact.
//
// An LLM request's real size is only known when the response arrives. The
// gateway therefore takes an estimate up front and calls Adjust with the
// difference afterwards. Adjust may push the balance below zero: a request that
// turned out larger than estimated is paid for by the requests that follow it,
// not waved through for free.
type Bucket struct {
	mu       sync.Mutex
	clock    clock.Clock
	capacity float64
	rate     float64 // units per second
	level    float64
	last     time.Time
}

// NewBucket allows limit units per window, with bursts up to limit.
// A nil *Bucket means "no limit" and every method accepts it.
func NewBucket(c clock.Clock, limit int64, window time.Duration) *Bucket {
	if limit <= 0 {
		return nil
	}
	return &Bucket{
		clock:    c,
		capacity: float64(limit),
		rate:     float64(limit) / window.Seconds(),
		level:    float64(limit),
		last:     c.Now(),
	}
}

func (b *Bucket) refill() {
	now := b.clock.Now()
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.level = min(b.capacity, b.level+elapsed*b.rate)
		b.last = now
	}
}

// Take removes n units if they are available. If not, it reports how long until
// they would be. A request larger than the whole bucket can never pass; that is
// reported as ok=false with a zero wait, and TooLarge tells the two apart.
func (b *Bucket) Take(n int64) (ok bool, wait time.Duration) {
	if b == nil {
		return true, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill()
	need := float64(n)
	if need > b.capacity {
		return false, 0
	}
	if b.level >= need {
		b.level -= need
		return true, 0
	}
	return false, time.Duration((need - b.level) / b.rate * float64(time.Second))
}

// TooLarge reports whether n exceeds the bucket's capacity outright.
func (b *Bucket) TooLarge(n int64) bool {
	return b != nil && float64(n) > b.capacity
}

// Adjust returns units (delta > 0) or charges extra ones (delta < 0).
func (b *Bucket) Adjust(delta int64) {
	if b == nil || delta == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill()
	b.level = min(b.capacity, b.level+float64(delta))
}

// Level returns the current balance, which is negative while in debt.
func (b *Bucket) Level() float64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill()
	return b.level
}
