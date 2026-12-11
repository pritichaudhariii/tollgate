// Package cache holds finished responses and collapses concurrent identical
// requests into one upstream call.
package cache

import (
	"container/list"
	"sync"
	"time"

	"github.com/pritichaudhariii/tollgate/internal/clock"
)

// Entry is a stored response and what it cost to produce.
type Entry struct {
	Body             []byte
	Provider         string
	PromptTokens     int64
	CompletionTokens int64
	CostNano         int64
}

type item struct {
	key     string
	entry   Entry
	expires time.Time
}

// Cache is a size-bounded LRU with a time to live.
type Cache struct {
	mu    sync.Mutex
	clock clock.Clock
	ttl   time.Duration
	max   int
	order *list.List // front is most recently used
	items map[string]*list.Element
}

// New returns a cache holding at most max entries for ttl each.
func New(c clock.Clock, max int, ttl time.Duration) *Cache {
	return &Cache{clock: c, ttl: ttl, max: max, order: list.New(), items: map[string]*list.Element{}}
}

// Get returns a live entry and marks it recently used.
func (c *Cache) Get(key string) (Entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return Entry{}, false
	}
	it := el.Value.(*item)
	if !c.clock.Now().Before(it.expires) {
		c.order.Remove(el)
		delete(c.items, key)
		return Entry{}, false
	}
	c.order.MoveToFront(el)
	return it.entry, true
}

// Put stores an entry, evicting the least recently used one if full.
func (c *Cache) Put(key string, e Entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	expires := c.clock.Now().Add(c.ttl)
	if el, ok := c.items[key]; ok {
		el.Value = &item{key, e, expires}
		c.order.MoveToFront(el)
		return
	}
	c.items[key] = c.order.PushFront(&item{key, e, expires})
	for c.order.Len() > c.max {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(*item).key)
	}
}

// Len returns the number of stored entries, expired ones included.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

type call struct {
	done  chan struct{}
	entry Entry
	err   error
}

// Group runs one call per key at a time. A caller that arrives while a call for
// the same key is in flight waits for it and shares its result.
//
// A cache alone does not do this: a burst of identical requests all miss
// together, because none of them has finished when the others look.
type Group struct {
	mu    sync.Mutex
	calls map[string]*call
}

// Do runs fn once per key among concurrent callers. shared is true for the
// callers that waited instead of running fn.
func (g *Group) Do(key string, fn func() (Entry, error)) (entry Entry, shared bool, err error) {
	g.mu.Lock()
	if g.calls == nil {
		g.calls = map[string]*call{}
	}
	if c, ok := g.calls[key]; ok {
		g.mu.Unlock()
		<-c.done
		return c.entry, true, c.err
	}
	c := &call{done: make(chan struct{})}
	g.calls[key] = c
	g.mu.Unlock()

	c.entry, c.err = fn()
	g.mu.Lock()
	delete(g.calls, key)
	g.mu.Unlock()
	close(c.done)
	return c.entry, false, c.err
}
