package media

import (
	"DiskMediaAnalyzer/scanner"
	"sync"
)

// DefaultMaxCacheEntries caps the in-memory ProbeResult cache to bound memory across libraries.
const DefaultMaxCacheEntries = 100_000

type cacheKey struct {
	Path        string
	Size        int64
	ModTimeNano int64
}

// Cache stores container-derived ProbeResult values keyed by (canonicalPath, size, modTimeNano).
// Title and Season are intentionally excluded so scanning the same files under different
// root folders always recomputes accurate relative titles and seasons.
type Cache struct {
	mu         sync.RWMutex
	maxEntries int
	entries    map[cacheKey]ProbeResult
}

// NewCache creates a bounded ProbeResult cache (defaults to DefaultMaxCacheEntries if <= 0).
func NewCache(maxEntries int) *Cache {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxCacheEntries
	}
	return &Cache{
		maxEntries: maxEntries,
		entries:    make(map[cacheKey]ProbeResult, 1024),
	}
}

// Get looks up a cached ProbeResult matching the file's canonical path, size, and modTime.
func (c *Cache) Get(path string, size, modTimeNano int64) (ProbeResult, bool) {
	if c == nil {
		return ProbeResult{}, false
	}
	key := cacheKey{
		Path:        scanner.NormalizeKey(path),
		Size:        size,
		ModTimeNano: modTimeNano,
	}
	c.mu.RLock()
	res, ok := c.entries[key]
	c.mu.RUnlock()
	return res, ok
}

// Put stores a ProbeResult in the cache, applying halving eviction when maxEntries is reached.
func (c *Cache) Put(path string, size, modTimeNano int64, res ProbeResult) {
	if c == nil {
		return
	}
	key := cacheKey{
		Path:        scanner.NormalizeKey(path),
		Size:        size,
		ModTimeNano: modTimeNano,
	}
	c.mu.Lock()
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.maxEntries {
		// Halving eviction amortizes cleanup cost under write lock.
		evictCount := len(c.entries) / 2
		if evictCount < 1 {
			evictCount = 1
		}
		removed := 0
		for k := range c.entries {
			delete(c.entries, k)
			removed++
			if removed >= evictCount {
				break
			}
		}
	}
	c.entries[key] = res
	c.mu.Unlock()
}

// Len returns the current number of cached entries.
func (c *Cache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	n := len(c.entries)
	c.mu.RUnlock()
	return n
}
