package plugin

import (
	"sync"
	"time"

	"example.com/omni/internal/eventbus"
)

// Deduper tracks the latest OccurredAt the plugin has processed for
// each (ResourceType, ResourceID) key. After a reconnect the engine
// may re-deliver events the plugin has already handled — calling
// Seen(event) at the top of every handler short-circuits those.
//
// **invariant:** Seen is monotonic per (ResourceType, ResourceID):
// once an event at time T is marked seen, every later Seen call for
// the same resource with OccurredAt <= T returns true. Lower-time
// events for the same resource are skipped without updating the
// stored timestamp.
//
// Deduper is in-memory and per-plugin-process. Restarting the
// plugin loses dedup state — accept this as the trade-off for a
// stdlib-only implementation. Production plugins that need
// cross-restart dedup persist their own bookmark (e.g. last
// processed_at in a per-plugin table).
type Deduper struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

// NewDeduper returns an empty Deduper ready for concurrent use.
func NewDeduper() *Deduper {
	return &Deduper{seen: make(map[string]time.Time)}
}

// Seen reports whether the plugin has already processed an event at
// or after this one's OccurredAt for the same resource. The first
// call for a given resource returns false and records the event;
// every later call with an OccurredAt <= the stored value returns
// true; a strictly later event returns false and updates the record.
//
// Idiom:
//
//	if dedup.Seen(event) { return nil }
//	... handle event ...
//
// Events lacking a ResourceID (server bugs, malformed payloads) are
// treated as unseen — the safer behavior is to process them once
// rather than silently skip.
func (d *Deduper) Seen(e eventbus.Event) bool {
	if e.ResourceID == "" {
		return false
	}
	key := e.ResourceType + ":" + e.ResourceID
	d.mu.Lock()
	defer d.mu.Unlock()
	if prev, ok := d.seen[key]; ok && !e.OccurredAt.After(prev) {
		return true
	}
	d.seen[key] = e.OccurredAt
	return false
}

// Forget drops the recorded timestamp for one resource. Used when a
// plugin knows a resource has been reset (re-created with the same
// id, or an explicit replay request). Most plugins never need this.
func (d *Deduper) Forget(resourceType, resourceID string) {
	if resourceID == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.seen, resourceType+":"+resourceID)
}

// Reset clears every tracked resource. Mainly useful in tests.
func (d *Deduper) Reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seen = make(map[string]time.Time)
}
