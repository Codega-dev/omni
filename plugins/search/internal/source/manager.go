package source

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

// Store persists source declarations. The search plugin's db package
// implements it.
type Store interface {
	ListSpecs(ctx context.Context) ([]Spec, error)
}

// Manager owns the sync loop for every declared source: one ticker per source
// for drivers that can only be polled, plus event-driven syncs for drivers
// that implement Watcher.
//
// **invariant:** at most one sync runs per source at a time; a trigger that
// arrives while a sync is in flight is coalesced into one follow-up pass
// rather than queued or dropped.
type Manager struct {
	store   Store
	indexer Indexer
	deps    Deps
	workers int

	// subscribe runs one event stream until ctx ends; see SetSubscribe.
	subscribe SubscribeFunc

	mu      sync.Mutex
	running map[string]bool // source id → a sync is in flight
	pending map[string]bool // source id → another sync was requested meanwhile
	started map[string]bool // source id → its interval loop is already running
	status  map[string]Status
	subs    map[string]context.CancelFunc // source id → its event stream
}

// SubscribeFunc runs one subscription on field until ctx is cancelled, calling
// onItem with the id each event names and onReconnect after a re-subscribe
// (events may have been missed while the link was down).
type SubscribeFunc func(ctx context.Context, field string, onItem func(ctx context.Context, itemID string), onReconnect func(ctx context.Context))

// SetSubscribe installs the event-stream runner for ItemWatcher drivers. Set it
// before Run; without one, such sources are swept on their interval only.
func (m *Manager) SetSubscribe(fn SubscribeFunc) { m.subscribe = fn }

// Status is what a source's sync loop last did. Callers poll it to follow a
// long first index without holding an RPC open for the duration.
//
// Runs is what makes the poll unambiguous: a caller that declares a source and
// waits for "not syncing" can otherwise be fooled by the sync it triggered not
// having started yet, and read the previous run's completion as its own.
type Status struct {
	Running bool      `json:"syncing"`
	Runs    int       `json:"runs"`
	LastRun time.Time `json:"last_synced,omitempty"`
	Last    Result    `json:"last_result"`
	// Reason records why the source is not (or no longer) indexed, e.g. a
	// refused read grant. Empty after a successful sweep.
	Reason string `json:"reason,omitempty"`
}

// Status returns the current sync state for one source.
func (m *Manager) Status(sourceID string) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.status[sourceID]
	st.Running = m.running[sourceID]
	return st
}

// NewManager builds a Manager. deps may be zero when no remote-driver source
// is declared; NewDriver reports the mistake if one appears later.
func NewManager(store Store, indexer Indexer, deps Deps, workers int) *Manager {
	return &Manager{
		store:   store,
		indexer: indexer,
		deps:    deps,
		workers: workers,
		running: map[string]bool{},
		pending: map[string]bool{},
		started: map[string]bool{},
		status:  map[string]Status{},
		subs:    map[string]context.CancelFunc{},
	}
}

// Run starts the scheduler and blocks until ctx is cancelled. Every source
// syncs once at startup — the index is a cache of the sources, so a restart
// reconciles rather than trusting whatever the last process left behind.
func (m *Manager) Run(ctx context.Context) {
	specs, err := m.store.ListSpecs(ctx)
	if err != nil {
		log.Printf("search: sources: load: %v", err)
		return
	}
	for _, spec := range specs {
		m.startLoop(ctx, spec)
	}
}

// startLoop launches a source's interval loop unless one is already running.
// search.source.add is idempotent and gets called on every producer run, so
// without this guard re-declaring a source would stack a second ticker on it.
func (m *Manager) startLoop(ctx context.Context, spec Spec) {
	m.mu.Lock()
	if m.started[spec.ID] {
		m.mu.Unlock()
		go m.SyncOne(ctx, spec.ID) // re-declared: pick up the new spec now
		return
	}
	m.started[spec.ID] = true
	m.mu.Unlock()
	go m.loop(ctx, spec)
}

// loop syncs one source at startup and then on its interval. Event-driven
// drivers still get a slow interval sweep as a backstop: a missed event should
// cost freshness, never correctness.
func (m *Manager) loop(ctx context.Context, spec Spec) {
	defer func() {
		m.mu.Lock()
		delete(m.started, spec.ID)
		m.mu.Unlock()
	}()
	m.SyncOne(ctx, spec.ID)

	t := time.NewTicker(spec.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !m.declared(ctx, spec.ID) {
				// Removed through search.source.remove — stop sweeping rather
				// than ticking forever against a source that no longer exists.
				log.Printf("search: source %s: no longer declared, stopping", spec.ID)
				m.stopSubscription(spec.ID)
				return
			}
			m.SyncOne(ctx, spec.ID)
		}
	}
}

// declared reports whether a source still exists in the store.
func (m *Manager) declared(ctx context.Context, sourceID string) bool {
	specs, err := m.store.ListSpecs(ctx)
	if err != nil {
		return true // can't tell; keep the loop alive rather than lose it
	}
	for _, s := range specs {
		if s.ID == sourceID {
			return true
		}
	}
	return false
}

// AllWatchEvents lists every omni event type any driver can react to.
//
// Deliberately not derived from the sources declared right now: the
// subscription is registered once at startup, so scoping it to today's sources
// would mean a git source added later sat on its interval sweep until the next
// restart. The driver set is closed and small; subscribing to all of it costs
// one filtered dispatch.
func AllWatchEvents() []string { return []string{GitChangedEvent} }

// SyncEvent syncs every source whose driver watches the given event type.
func (m *Manager) SyncEvent(ctx context.Context, eventType string) {
	specs, err := m.store.ListSpecs(ctx)
	if err != nil {
		log.Printf("search: sources: load on %s: %v", eventType, err)
		return
	}
	for _, spec := range specs {
		d, err := NewDriver(spec, m.deps)
		if err != nil {
			continue
		}
		w, ok := d.(Watcher)
		if !ok {
			continue
		}
		for _, ev := range w.WatchEvents() {
			if ev == eventType {
				go m.SyncOne(ctx, spec.ID)
				break
			}
		}
	}
}

// SyncOne runs a sync for one source, coalescing concurrent triggers. It
// re-reads the spec so a source edited through search.source.add takes effect
// without a restart.
func (m *Manager) SyncOne(ctx context.Context, sourceID string) Result {
	m.mu.Lock()
	if m.running[sourceID] {
		// Someone is already syncing this source. Record that the world moved
		// again so they run one more pass, and return rather than piling up.
		m.pending[sourceID] = true
		m.mu.Unlock()
		return Result{}
	}
	m.running[sourceID] = true
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.running[sourceID] = false
		again := m.pending[sourceID]
		m.pending[sourceID] = false
		m.mu.Unlock()
		if again && ctx.Err() == nil {
			go m.SyncOne(ctx, sourceID)
		}
	}()

	specs, err := m.store.ListSpecs(ctx)
	if err != nil {
		log.Printf("search: source %s: load: %v", sourceID, err)
		return Result{}
	}
	var spec Spec
	found := false
	for _, s := range specs {
		if s.ID == sourceID {
			spec, found = s, true
			break
		}
	}
	if !found {
		m.stopSubscription(sourceID)
		return Result{}
	}

	driver, err := NewDriver(spec, m.deps)
	if err != nil {
		log.Printf("search: source %s: %v", sourceID, err)
		return Result{}
	}

	start := time.Now()
	res, err := syncWith(ctx, spec, driver, m.indexer, m.workers)
	reason := ""
	if err != nil {
		res.Failed++
		res.Errors = append(res.Errors, err.Error())
		log.Printf("search: source %s: sync: %v", sourceID, err)
		reason = err.Error()
		if spec.Driver == DriverTable && errors.Is(err, ErrNotAuthorized) {
			m.stopSubscription(sourceID)
			res.Pruned += m.purge(ctx, spec)
		}
	} else {
		if res.Indexed > 0 || res.Pruned > 0 || res.Failed > 0 {
			log.Printf("search: source %s: %d listed, %d indexed, %d unchanged, %d pruned, %d failed (%s)",
				sourceID, res.Listed, res.Indexed, res.Unchanged, res.Pruned, res.Failed,
				time.Since(start).Round(time.Millisecond))
		}
		if w, ok := driver.(ItemWatcher); ok {
			m.ensureSubscription(ctx, spec, w)
		}
	}

	m.mu.Lock()
	m.status[sourceID] = Status{
		Runs:    m.status[sourceID].Runs + 1,
		LastRun: time.Now(),
		Last:    res,
		Reason:  reason,
	}
	m.mu.Unlock()
	return res
}

// purge deletes every indexed document of a source whose read access was
// refused: the index is a privileged copy, so losing the grant must remove the
// rows. A source with nothing indexed is left alone. It returns how many
// documents it removed.
func (m *Manager) purge(ctx context.Context, spec Spec) int {
	known, err := m.indexer.IndexedState(ctx, spec.ID)
	if err != nil {
		log.Printf("search: source %s: purge: read index state: %v", spec.ID, err)
		return 0
	}
	n := 0
	for docID := range known {
		if err := m.indexer.DeleteDoc(ctx, spec.ID, docID); err != nil {
			log.Printf("search: source %s: purge %s: %v", spec.ID, docID, err)
			continue
		}
		n++
	}
	if n > 0 {
		log.Printf("search: source %s: access refused — removed %d indexed document(s)", spec.ID, n)
	}
	return n
}

// ensureSubscription starts the source's event stream once. It is called only
// after a successful sweep, so a source still waiting for operator approval
// never spins a refused subscription.
func (m *Manager) ensureSubscription(ctx context.Context, spec Spec, w ItemWatcher) {
	if m.subscribe == nil {
		return
	}
	m.mu.Lock()
	if _, ok := m.subs[spec.ID]; ok {
		m.mu.Unlock()
		return
	}
	subCtx, cancel := context.WithCancel(ctx)
	m.subs[spec.ID] = cancel
	m.mu.Unlock()
	field := w.ItemEventField()
	go m.subscribe(subCtx, field,
		func(ctx context.Context, itemID string) {
			if err := m.SyncItem(ctx, spec.ID, itemID); err != nil {
				log.Printf("search: source %s: event for %s: %v", spec.ID, itemID, err)
			}
		},
		func(ctx context.Context) { go m.SyncOne(ctx, spec.ID) })
}

// stopSubscription ends a source's event stream, if it has one.
func (m *Manager) stopSubscription(sourceID string) {
	m.mu.Lock()
	cancel := m.subs[sourceID]
	delete(m.subs, sourceID)
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// StopSource ends a removed source's event stream.
func (m *Manager) StopSource(sourceID string) { m.stopSubscription(sourceID) }

// SyncItem brings one item of an ItemWatcher source in line with its origin:
// a vanished item is deleted, anything else is read and indexed by the same
// per-item code a sweep uses. It never lists the source.
func (m *Manager) SyncItem(ctx context.Context, sourceID, itemID string) error {
	spec, found, err := m.spec(ctx, sourceID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("source %q is not declared", sourceID)
	}
	driver, err := NewDriver(spec, m.deps)
	if err != nil {
		return err
	}
	w, ok := driver.(ItemWatcher)
	if !ok {
		return fmt.Errorf("source %q: driver %q does not report single-item events", sourceID, spec.Driver)
	}
	item, exists, err := w.Item(ctx, itemID)
	if err != nil {
		if spec.Driver == DriverTable && errors.Is(err, ErrNotAuthorized) {
			go m.SyncOne(ctx, sourceID) // the sweep purges and records the reason
		}
		return err
	}
	if !exists {
		return m.indexer.DeleteDoc(ctx, spec.ID, itemID)
	}
	// The document may already be indexed; an empty rendering must drop it.
	_, err = syncItem(ctx, spec, driver, m.indexer, item, true)
	return err
}

// spec loads one source's declaration.
func (m *Manager) spec(ctx context.Context, sourceID string) (Spec, bool, error) {
	specs, err := m.store.ListSpecs(ctx)
	if err != nil {
		return Spec{}, false, err
	}
	for _, s := range specs {
		if s.ID == sourceID {
			return s, true, nil
		}
	}
	return Spec{}, false, nil
}

// StartSource begins the scheduled loop for a source declared after Run — the
// path search.source.add takes, so a new source starts indexing without a
// plugin restart.
func (m *Manager) StartSource(ctx context.Context, sourceID string) {
	specs, err := m.store.ListSpecs(ctx)
	if err != nil {
		log.Printf("search: source %s: load: %v", sourceID, err)
		return
	}
	for _, s := range specs {
		if s.ID == sourceID {
			m.startLoop(ctx, s)
			return
		}
	}
}
