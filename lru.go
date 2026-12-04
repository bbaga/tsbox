package tsbox

import (
	"container/list"
	"sync"
)

// lru caches transpiled scripts in memory, bounded by total bytes (keys +
// values): the least recently used scripts are evicted first. Entries larger
// than the whole budget are not cached.
type lru struct {
	mu       sync.Mutex
	maxBytes int
	bytes    int
	ll       *list.List
	m        map[string]*list.Element
}

type lruEntry struct{ key, val string }

func (e *lruEntry) size() int { return len(e.key) + len(e.val) }

func newLRU(maxBytes int) *lru {
	return &lru{maxBytes: maxBytes, ll: list.New(), m: map[string]*list.Element{}}
}

func (c *lru) get(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[key]; ok {
		c.ll.MoveToFront(e)
		return e.Value.(*lruEntry).val, true
	}
	return "", false
}

// add reports whether the entry is cached.
func (c *lru) add(key, val string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[key]; ok {
		c.ll.MoveToFront(e)
		return true
	}
	ent := &lruEntry{key, val}
	if ent.size() > c.maxBytes {
		return false
	}
	c.m[key] = c.ll.PushFront(ent)
	c.bytes += ent.size()
	for c.bytes > c.maxBytes {
		old := c.ll.Back()
		c.ll.Remove(old)
		oe := old.Value.(*lruEntry)
		delete(c.m, oe.key)
		c.bytes -= oe.size()
	}
	return true
}

func (c *lru) stats() (entries, bytes int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len(), c.bytes
}
