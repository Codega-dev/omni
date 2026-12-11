// Package cache provides an in-process LRU store for search query results.
// The search plugin populates the cache on search.query and reads it on
// search.summarize, allowing the two calls to share retrieved chunks without
// a second OpenSearch round-trip.
//
// **invariant:** Get returns (val, true) only for entries whose TTL has not
// expired at the moment of the call; expired entries are treated as absent.
package cache

import (
	"container/list"
	"sync"
	"time"
)

// QueryEntry holds the data cached between search.query and search.summarize.
type QueryEntry struct {
	Query  string
	Chunks []CachedChunk
}

// CachedChunk carries the provenance and content of one retrieved chunk.
// It holds the chunk's full text, not the excerpt the query response
// shows, so a summary is written from everything that was retrieved.
type CachedChunk struct {
	RepoID        string
	DocID         string
	SectionTitle  string
	SectionAnchor string
	Breadcrumb    string
	URL           string
	Content       string
	Score         float32

	// Source location and code structure, so a summary can cite where
	// each claim came from. Zero lines mean "unknown".
	Path       string
	StartLine  int
	EndLine    int
	ChunkIndex int
	Kind       string
	Symbol     string
}

type entry struct {
	key     string
	value   QueryEntry
	expires time.Time
	elem    *list.Element
}

// QueryCache is a bounded LRU cache with per-entry TTL.
//
// **invariant:** len(items) == lru.Len() at all times; the eviction loop and
// all mutation paths hold mu before touching either structure.
type QueryCache struct {
	mu      sync.Mutex
	items   map[string]*entry
	lru     *list.List // front = most recently used
	maxSize int
	ttl     time.Duration
}

// New returns a QueryCache that holds at most maxSize entries, each expiring
// after ttl. A background goroutine sweeps expired entries every sweepEvery
// duration until the returned stop function is called.
func New(maxSize int, ttl, sweepEvery time.Duration) (*QueryCache, func()) {
	c := &QueryCache{
		items:   make(map[string]*entry, maxSize),
		lru:     list.New(),
		maxSize: maxSize,
		ttl:     ttl,
	}
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(sweepEvery)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				c.sweep()
			case <-stop:
				return
			}
		}
	}()
	return c, func() { close(stop) }
}

// Set adds or replaces an entry. Evicts the LRU entry when full.
func (c *QueryCache) Set(key string, val QueryEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[key]; ok {
		e.value = val
		e.expires = time.Now().Add(c.ttl)
		c.lru.MoveToFront(e.elem)
		return
	}
	if c.lru.Len() >= c.maxSize {
		c.evictOldest()
	}
	e := &entry{key: key, value: val, expires: time.Now().Add(c.ttl)}
	e.elem = c.lru.PushFront(e)
	c.items[key] = e
}

// Get retrieves an entry. Returns (zero, false) when absent or expired.
func (c *QueryCache) Get(key string) (QueryEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[key]
	if !ok {
		return QueryEntry{}, false
	}
	if time.Now().After(e.expires) {
		c.remove(e)
		return QueryEntry{}, false
	}
	c.lru.MoveToFront(e.elem)
	return e.value, true
}

func (c *QueryCache) sweep() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for _, e := range c.items {
		if now.After(e.expires) {
			c.remove(e)
		}
	}
}

func (c *QueryCache) evictOldest() {
	back := c.lru.Back()
	if back == nil {
		return
	}
	c.remove(back.Value.(*entry))
}

func (c *QueryCache) remove(e *entry) {
	c.lru.Remove(e.elem)
	delete(c.items, e.key)
}
