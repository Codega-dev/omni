package eventbus

import (
	"strings"
	"sync"
)

// subscriberBuffer is how many events a subscriber's channel holds before the
// Hub treats it as too slow and drops it.
const subscriberBuffer = 32

// Hub fans events out to in-process subscribers. It is safe for concurrent
// use.
//
// **invariant:** every channel Subscribe returns is closed exactly once —
// when its cancel func runs, or when the Hub drops it for being slow.
// **invariant:** resource types are matched case-insensitively —
// canonicalised to lower case on both Subscribe and Publish. The publish
// side lowercases resource types (maybePublishEvent) while the subscribe
// side keys off the verbatim DSL table name ("Bugs"), so exact-equality
// matching silently dropped every event; the Hub reconciles the two.
// **invariant:** Publish touches only the subscribers of the event's
// resource type — subscribers are indexed by type, so the cost of an
// event is its audience, not the size of the whole hub.
type Hub struct {
	mu     sync.Mutex
	byType map[string]map[int]*subscriber
	types  map[int]string // subscriber id → its resource type, for drop
	next   int
}

// subscriber is one open subscription: the channel its events arrive on.
type subscriber struct {
	ch chan Event
}

// NewHub returns an empty Hub.
func NewHub() *Hub {
	return &Hub{byType: map[string]map[int]*subscriber{}, types: map[int]string{}}
}

// Subscribe registers interest in one resource type. It returns the channel
// events arrive on and a cancel func; the caller must invoke cancel once it is
// done, which closes the channel.
func (h *Hub) Subscribe(resourceType string) (<-chan Event, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	id := h.next
	h.next++
	rt := strings.ToLower(resourceType)
	s := &subscriber{ch: make(chan Event, subscriberBuffer)}
	set := h.byType[rt]
	if set == nil {
		set = map[int]*subscriber{}
		h.byType[rt] = set
	}
	set[id] = s
	h.types[id] = rt
	return s.ch, func() { h.drop(id) }
}

// Publish delivers e to every subscriber of its resource type. A subscriber
// whose buffer is full is dropped — an event never blocks the publisher.
func (h *Hub) Publish(e Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	rt := strings.ToLower(e.ResourceType)
	for id, s := range h.byType[rt] {
		select {
		case s.ch <- e:
		default:
			h.removeLocked(id)
			close(s.ch)
		}
	}
}

// SubscriberCount returns the number of open subscriptions. Primarily a
// test affordance — wait for subscribers to register before publishing.
func (h *Hub) SubscriberCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.types)
}

// drop removes a subscription and closes its channel, unless the Hub already
// dropped it for being slow.
func (h *Hub) drop(id int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	rt, ok := h.types[id]
	if !ok {
		return
	}
	s := h.byType[rt][id]
	h.removeLocked(id)
	close(s.ch)
}

// removeLocked forgets subscriber id; the caller holds mu and closes the
// channel.
func (h *Hub) removeLocked(id int) {
	rt := h.types[id]
	delete(h.types, id)
	if set := h.byType[rt]; set != nil {
		delete(set, id)
		if len(set) == 0 {
			delete(h.byType, rt)
		}
	}
}
