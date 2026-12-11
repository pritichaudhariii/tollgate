package cache

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pritichaudhariii/tollgate/internal/clock"
)

func TestCacheExpiresAndEvicts(t *testing.T) {
	c := clock.NewFake(time.Unix(0, 0))
	cache := New(c, 2, time.Minute)
	cache.Put("a", Entry{Body: []byte("A")})
	cache.Put("b", Entry{Body: []byte("B")})
	cache.Get("a")                           // a is now the most recently used
	cache.Put("c", Entry{Body: []byte("C")}) // evicts b
	if _, ok := cache.Get("b"); ok {
		t.Fatal("the least recently used entry should have been evicted")
	}
	if e, ok := cache.Get("a"); !ok || string(e.Body) != "A" || cache.Len() != 2 {
		t.Fatal("a should have survived")
	}
	cache.Put("a", Entry{Body: []byte("A2")})
	if e, _ := cache.Get("a"); string(e.Body) != "A2" {
		t.Fatal("put should replace")
	}
	c.Advance(time.Minute)
	if _, ok := cache.Get("a"); ok || cache.Len() != 1 {
		t.Fatal("entries expire after the ttl")
	}
}

func TestGroupRunsOneCallPerKey(t *testing.T) {
	var g Group
	var calls, shared atomic.Int64
	release := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entry, wasShared, err := g.Do("k", func() (Entry, error) {
				calls.Add(1)
				<-release
				return Entry{Provider: "p"}, nil
			})
			if err != nil || entry.Provider != "p" {
				t.Error("every caller should get the result")
			}
			if wasShared {
				shared.Add(1)
			}
		}()
	}
	for calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // let the rest pile up behind the first
	close(release)
	wg.Wait()
	if calls.Load() != 1 || shared.Load() != 49 {
		t.Fatalf("calls=%d shared=%d, want 1 and 49", calls.Load(), shared.Load())
	}
	// A failure is shared too, and the next call after it runs afresh.
	boom := errors.New("boom")
	if _, _, err := g.Do("k", func() (Entry, error) { return Entry{}, boom }); err != boom {
		t.Fatal("errors propagate")
	}
	if _, shared, _ := g.Do("k", func() (Entry, error) { return Entry{}, nil }); shared {
		t.Fatal("a finished call is not reused")
	}
}
