package omnichat

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"

	"github.com/ricochet2200/glimmer/inputs"
)

// watchQuery subscribes to changes on the conversation's comments and
// turn rows. Events carry only a resource id, so each event triggers
// a re-query of the thread (see refresh).
const watchQuery = `subscription($t: UUID!) {
  ticketCommentsEvents(filter: { resourceType: ["TicketComments"] }) { eventType resourceType resourceID }
  ticketCommentTurnsEvents(filter: { resourceType: ["TicketCommentTurns"] }) { eventType resourceType resourceID }
}`

// liveWatcher merges server-written tool and approval rows into the
// sunk Rows while an mci/ turn runs.
type liveWatcher struct {
	cfg     Config
	store   *Store
	convID  string
	modelID string

	mu       sync.Mutex
	rows     []inputs.ChatMessage // server rows, in thread order
	byID     map[string]int       // comment id -> index in rows
	seen     map[string]bool      // comment ids already reported
	done     bool
	sink     func(inputs.ChatChunk)
	sinkRows []inputs.ChatMessage // session rows, replaced on each chunk
	seq      int
}

func newLiveWatcher(cfg Config, store *Store, convID, modelID string, sink func(inputs.ChatChunk)) *liveWatcher {
	return &liveWatcher{
		cfg:     cfg,
		store:   store,
		convID:  convID,
		modelID: modelID,
		byID:    map[string]int{},
		seen:    map[string]bool{},
		sink:    sink,
	}
}

func (w *liveWatcher) run(ctx context.Context) {
	if err := w.refresh(ctx); err != nil {
		// Best effort: watching is an enhancement, the turn continues.
	}
	sub, ok := w.cfg.Transport.(Subscriber)
	if !ok {
		// No subscription channel: the initial refresh above still
		// merges any server rows already written.
		return
	}
	_ = sub.Subscribe(ctx, watchQuery, map[string]any{"t": w.convID}, func(raw json.RawMessage) {
		w.onEvent(ctx, raw)
	})
}

// onEvent handles one subscription event. It refreshes the thread
// from the server, so updates to existing rows (a tool moving from
// running to ok, a comment's resolution) are picked up in place.
func (w *liveWatcher) onEvent(ctx context.Context, raw json.RawMessage) {
	_ = raw
	_ = w.refresh(ctx)
}

// refresh re-queries the thread and merges server tool and approval
// rows into w.rows, in thread order. It sinks the merged Rows only
// when a server row is new or changed.
func (w *liveWatcher) refresh(ctx context.Context) error {
	h, err := w.store.Load(ctx, w.convID)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	changed := false
	for _, r := range h.Rows {
		if r.Role != inputs.ChatRoleTool && r.Role != inputs.ChatRoleApproval {
			continue
		}
		if idx, ok := w.byID[r.ID]; ok {
			if !reflect.DeepEqual(w.rows[idx], r) {
				w.rows[idx] = r
				changed = true
			}
			continue
		}
		w.byID[r.ID] = len(w.rows)
		w.rows = append(w.rows, r)
		w.seen[r.ID] = true
		changed = true
	}
	if changed {
		w.emitLocked()
	}
	return nil
}

func (w *liveWatcher) emitLocked() {
	if w.sink == nil {
		return
	}
	w.sink(inputs.ChatChunk{Rows: w.mergedLocked()})
}

// mergedLocked returns the session rows with server rows inserted in
// thread order, before any assistant text of the reply in progress.
// Server rows always precede the session's assistant row (the reply
// text is streamed after the server's tool and approval rows), and
// session rows keep their own order.
func (w *liveWatcher) mergedLocked() []inputs.ChatMessage {
	var merged []inputs.ChatMessage
	inserted := false
	for _, r := range w.sinkRows {
		if !inserted && r.Role == inputs.ChatRoleAssistant {
			merged = append(merged, w.rows...)
			inserted = true
		}
		merged = append(merged, r)
	}
	if !inserted {
		merged = append(merged, w.rows...)
	}
	return merged
}

// intercept wraps the session sink: session rows are recorded, and
// every sink re-emits with the server rows merged in. Server rows
// are sunk on their own via refresh.
func (w *liveWatcher) intercept(ch inputs.ChatChunk) {
	if ch.Rows == nil {
		w.sink(ch)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.sinkRows = append([]inputs.ChatMessage(nil), ch.Rows...)
	w.emitLocked()
}

// start runs the watcher in a goroutine until ctx ends.
func (w *liveWatcher) start(ctx context.Context) {
	go w.run(ctx)
}

func isMCIModel(modelID string) bool {
	return len(modelID) >= 4 && modelID[:4] == "mci/"
}
