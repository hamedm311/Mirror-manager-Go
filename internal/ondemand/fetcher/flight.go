package fetcher

import (
	"container/list"
	"context"
	"sync"
	"time"
)

// flightGroup is a keyed mutex: at most one holder per key (an absolute
// target path). Entries are reference counted and removed once idle, so the
// map only holds keys with a holder or waiters. Waiting honours ctx.
type flightGroup struct {
	mu sync.Mutex
	m  map[string]*flight
}

type flight struct {
	ch   chan struct{} // capacity 1: holding = a token is in the channel
	refs int
}

func newFlightGroup() *flightGroup { return &flightGroup{m: map[string]*flight{}} }

// acquire blocks until key is held by the caller or ctx is done. The returned
// release must be called exactly once on success.
func (g *flightGroup) acquire(ctx context.Context, key string) (release func(), err error) {
	g.mu.Lock()
	fl := g.m[key]
	if fl == nil {
		fl = &flight{ch: make(chan struct{}, 1)}
		g.m[key] = fl
	}
	fl.refs++
	g.mu.Unlock()

	select {
	case fl.ch <- struct{}{}:
	case <-ctx.Done():
		g.unref(key, fl)
		return nil, ctx.Err()
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			<-fl.ch
			g.unref(key, fl)
		})
	}, nil
}

// tryAcquire takes key only if nobody holds it; ok is false (and nothing is
// held) when a download or purge of the same path is in progress.
func (g *flightGroup) tryAcquire(key string) (release func(), ok bool) {
	g.mu.Lock()
	fl := g.m[key]
	if fl == nil {
		fl = &flight{ch: make(chan struct{}, 1)}
		g.m[key] = fl
	}
	fl.refs++
	g.mu.Unlock()
	select {
	case fl.ch <- struct{}{}:
	default:
		g.unref(key, fl)
		return nil, false
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			<-fl.ch
			g.unref(key, fl)
		})
	}, true
}

func (g *flightGroup) unref(key string, fl *flight) {
	g.mu.Lock()
	fl.refs--
	if fl.refs == 0 {
		delete(g.m, key)
	}
	g.mu.Unlock()
}

// size is the number of live keys (tests).
func (g *flightGroup) size() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.m)
}

// negCache remembers origin 404/403 answers for a short time. It is a bounded
// LRU: the least recently used entry is dropped when full.
type negCache struct {
	mu  sync.Mutex
	ttl time.Duration
	max int
	ll  *list.List
	m   map[string]*list.Element
	now func() time.Time
}

type negEntry struct {
	key     string
	status  int
	expires time.Time
}

func newNegCache(ttl time.Duration, max int) *negCache {
	return &negCache{ttl: ttl, max: max, ll: list.New(), m: map[string]*list.Element{}, now: time.Now}
}

func (c *negCache) get(key string) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.m[key]
	if !ok {
		return 0, false
	}
	e := el.Value.(*negEntry)
	if !c.now().Before(e.expires) {
		c.ll.Remove(el)
		delete(c.m, key)
		return 0, false
	}
	c.ll.MoveToFront(el)
	return e.status, true
}

func (c *negCache) put(key string, status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	exp := c.now().Add(c.ttl)
	if el, ok := c.m[key]; ok {
		e := el.Value.(*negEntry)
		e.status, e.expires = status, exp
		c.ll.MoveToFront(el)
		return
	}
	c.m[key] = c.ll.PushFront(&negEntry{key: key, status: status, expires: exp})
	for c.ll.Len() > c.max {
		old := c.ll.Back()
		c.ll.Remove(old)
		delete(c.m, old.Value.(*negEntry).key)
	}
}

func (c *negCache) del(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[key]; ok {
		c.ll.Remove(el)
		delete(c.m, key)
	}
}

// delPrefix drops every entry whose key starts with prefix (purge of a mirror).
func (c *negCache) delPrefix(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, el := range c.m {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			c.ll.Remove(el)
			delete(c.m, k)
		}
	}
}

func (c *negCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}
