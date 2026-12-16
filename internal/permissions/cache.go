package permissions

import "sync"

// cache memoises resolved rule sets by (user, resource type, action, target
// path) — the path is part of the key because the resolver filters rules by
// it, so a set resolved for one group says nothing about another. Each
// entry records the permission_version it was resolved at; a lookup at a
// different version misses, and the next resolve overwrites the entry — so a
// version bump invalidates naturally and the cache stays bounded by the number
// of distinct (user, resource type, action) triples, not by version churn.
type cache struct {
	mu      sync.RWMutex
	entries map[string]cacheEntry
}

type cacheEntry struct {
	version int
	rules   []Rule
}

func newCache() *cache {
	return &cache{entries: map[string]cacheEntry{}}
}

// cacheKey joins the parts with NUL, which cannot occur in an identifier or
// an ltree path.
func cacheKey(userID, resourceType, action, targetPath, bound string) string {
	return userID + "\x00" + resourceType + "\x00" + action + "\x00" + targetPath + "\x00" + bound
}

// get returns the cached rules for the triple, but only if they were resolved
// at the given permission version.
func (c *cache) get(userID string, version int, resourceType, action, targetPath, bound string) ([]Rule, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.entries[cacheKey(userID, resourceType, action, targetPath, bound)]
	if !ok || e.version != version {
		return nil, false
	}
	return e.rules, true
}

// put stores rules for the triple, replacing any entry at an older version.
func (c *cache) put(userID string, version int, resourceType, action, targetPath, bound string, rules []Rule) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[cacheKey(userID, resourceType, action, targetPath, bound)] = cacheEntry{version: version, rules: rules}
}

// invalidateAll drops every entry. Needed because API-key identities carry a
// constant permission version (the JWT staleness bump never fires for them),
// so a permission-table write must clear the cache wholesale or those users
// serve stale rules until process restart.
func (c *cache) invalidateAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = map[string]cacheEntry{}
}
