package engine

import (
	"context"
	"errors"
	"sync"

	"example.com/omni/gen/ir"
)

// errRowHidden is what an after_read hook returns for a row the caller may
// not see. The single-row and relation resolvers answer it exactly as they
// answer a missing row (null, no error), and list paths drop the row, so a
// hidden row is indistinguishable from an id that does not exist.
var errRowHidden = errors.New("row hidden from caller")

// Phase identifies one hook invocation point. Phases come in two
// families:
//
//   - before_*  fire before the DataSource is touched. Mutating the
//     args (the *ListOptions, the input map, an id) is the engine's
//     contract — built-in hooks like validation, default-deny scoping,
//     ltree auto-compute, and computed defaults all rely on it.
//   - after_*   fire after a successful DataSource call. They receive
//     the resulting row by reference; returning an error rejects the
//     completed work (the engine has not yet returned to the GraphQL
//     layer when an after-hook fires).
type Phase string

const (
	PhaseBeforeList      Phase = "before_list"
	PhaseBeforeRead      Phase = "before_read"
	PhaseBeforeCreate    Phase = "before_create"
	PhaseBeforeUpdate    Phase = "before_update"
	PhaseBeforeDelete    Phase = "before_delete"
	PhaseBeforeSubscribe Phase = "before_subscribe"
	PhaseAfterRead       Phase = "after_read"
	PhaseAfterCreate     Phase = "after_create"
	PhaseAfterUpdate     Phase = "after_update"
	PhaseAfterDelete     Phase = "after_delete"
)

// AllTables is the table name used to register a hook against every
// table at once (e.g., the permission check that fires on all
// resolvers).
const AllTables = "*"

// Hook signatures, one per phase. Before-* hooks receive a mutable
// payload so default-deny scoping, validation, and computed-default
// hooks can shape the request before it reaches the DataSource.
// After-* hooks receive the row produced by the DataSource — mutating
// it in place is permitted (e.g., to redact sensitive columns).
type (
	BeforeListHook      func(ctx context.Context, t ir.TableDef, opt *ListOptions) error
	BeforeReadHook      func(ctx context.Context, t ir.TableDef, id any) error
	BeforeCreateHook    func(ctx context.Context, t ir.TableDef, input map[string]any) error
	BeforeUpdateHook    func(ctx context.Context, t ir.TableDef, id any, input map[string]any) error
	BeforeDeleteHook    func(ctx context.Context, t ir.TableDef, id any) error
	BeforeSubscribeHook func(ctx context.Context, t ir.TableDef) error
	// BeforeChannelHook fires before a granted or scoped channel is
	// used: action is "write" for a publish, "subscribe" for a
	// subscription. groupID is the group a scoped publish names, "" when
	// none is in question yet. Open channels never run it.
	BeforeChannelHook func(ctx context.Context, ch ir.ChannelDef, action, groupID string) error
	// ChannelReachHook decides whether the subscriber's own grant on a
	// scoped channel reaches the group of an event. It is asked per event,
	// so it records nothing.
	ChannelReachHook func(ctx context.Context, ch ir.ChannelDef, groupID string) (bool, error)
	AfterReadHook    func(ctx context.Context, t ir.TableDef, row map[string]any) error
	AfterCreateHook  func(ctx context.Context, t ir.TableDef, row map[string]any) error
	AfterUpdateHook  func(ctx context.Context, t ir.TableDef, row map[string]any) error
	AfterDeleteHook  func(ctx context.Context, t ir.TableDef, id any) error
)

// Hooks is the engine's hook registry. Each phase carries a per-table
// slice of typed hook functions; the special table name AllTables
// ("*") matches every table. Hooks are dispatched AllTables-first,
// then table-specific; within each group, registration order is
// preserved. The first non-nil error short-circuits the chain.
//
// **invariant:** every Run* method is nil-safe — a nil *Hooks runs no
// hooks and returns nil. The engine relies on this to treat
// "no hooks configured" identically to "no hooks fired", with no
// separate branch at every call site.
type Hooks struct {
	mu              sync.RWMutex
	beforeList      map[string][]BeforeListHook
	beforeRead      map[string][]BeforeReadHook
	beforeCreate    map[string][]BeforeCreateHook
	beforeUpdate    map[string][]BeforeUpdateHook
	beforeDelete    map[string][]BeforeDeleteHook
	beforeSubscribe map[string][]BeforeSubscribeHook
	// beforeChannel is keyed by the declared channel name (pattern
	// included) or AllTables, like the table maps.
	beforeChannel map[string][]BeforeChannelHook
	channelReach  []ChannelReachHook
	afterRead     map[string][]AfterReadHook
	afterCreate   map[string][]AfterCreateHook
	afterUpdate   map[string][]AfterUpdateHook
	afterDelete   map[string][]AfterDeleteHook
}

// NewHooks returns an empty registry. Use AllTables ("*") as the table
// argument to a Register* method when a hook should fire for every
// table.
func NewHooks() *Hooks {
	return &Hooks{
		beforeList:      map[string][]BeforeListHook{},
		beforeRead:      map[string][]BeforeReadHook{},
		beforeCreate:    map[string][]BeforeCreateHook{},
		beforeUpdate:    map[string][]BeforeUpdateHook{},
		beforeDelete:    map[string][]BeforeDeleteHook{},
		beforeSubscribe: map[string][]BeforeSubscribeHook{},
		beforeChannel:   map[string][]BeforeChannelHook{},
		afterRead:       map[string][]AfterReadHook{},
		afterCreate:     map[string][]AfterCreateHook{},
		afterUpdate:     map[string][]AfterUpdateHook{},
		afterDelete:     map[string][]AfterDeleteHook{},
	}
}

// --- Registration ----------------------------------------------------

func (h *Hooks) BeforeList(table string, fn BeforeListHook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.beforeList[table] = append(h.beforeList[table], fn)
}

func (h *Hooks) BeforeRead(table string, fn BeforeReadHook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.beforeRead[table] = append(h.beforeRead[table], fn)
}

func (h *Hooks) BeforeCreate(table string, fn BeforeCreateHook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.beforeCreate[table] = append(h.beforeCreate[table], fn)
}

func (h *Hooks) BeforeUpdate(table string, fn BeforeUpdateHook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.beforeUpdate[table] = append(h.beforeUpdate[table], fn)
}

func (h *Hooks) BeforeDelete(table string, fn BeforeDeleteHook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.beforeDelete[table] = append(h.beforeDelete[table], fn)
}

func (h *Hooks) BeforeSubscribe(table string, fn BeforeSubscribeHook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.beforeSubscribe[table] = append(h.beforeSubscribe[table], fn)
}

// BeforeChannel registers fn for the channel declared as channel (its
// name, pattern included) or for every channel with AllTables.
func (h *Hooks) BeforeChannel(channel string, fn BeforeChannelHook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.beforeChannel[channel] = append(h.beforeChannel[channel], fn)
}

func (h *Hooks) AfterRead(table string, fn AfterReadHook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.afterRead[table] = append(h.afterRead[table], fn)
}

func (h *Hooks) AfterCreate(table string, fn AfterCreateHook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.afterCreate[table] = append(h.afterCreate[table], fn)
}

func (h *Hooks) AfterUpdate(table string, fn AfterUpdateHook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.afterUpdate[table] = append(h.afterUpdate[table], fn)
}

func (h *Hooks) AfterDelete(table string, fn AfterDeleteHook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.afterDelete[table] = append(h.afterDelete[table], fn)
}

// --- Dispatch --------------------------------------------------------

// fanFns appends the wildcard and table-specific slices for one phase,
// while holding only a read lock for the copy. The returned slice is
// safe to iterate without holding the lock.
func fanFns[T any](mu *sync.RWMutex, byTable map[string][]T, table string) []T {
	mu.RLock()
	defer mu.RUnlock()
	wild := byTable[AllTables]
	specific := byTable[table]
	if len(wild) == 0 && len(specific) == 0 {
		return nil
	}
	out := make([]T, 0, len(wild)+len(specific))
	out = append(out, wild...)
	out = append(out, specific...)
	return out
}

func (h *Hooks) RunBeforeList(ctx context.Context, t ir.TableDef, opt *ListOptions) error {
	if h == nil {
		return nil
	}
	for _, fn := range fanFns(&h.mu, h.beforeList, t.Name) {
		if err := fn(ctx, t, opt); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hooks) RunBeforeRead(ctx context.Context, t ir.TableDef, id any) error {
	if h == nil {
		return nil
	}
	for _, fn := range fanFns(&h.mu, h.beforeRead, t.Name) {
		if err := fn(ctx, t, id); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hooks) RunBeforeCreate(ctx context.Context, t ir.TableDef, input map[string]any) error {
	if h == nil {
		return nil
	}
	for _, fn := range fanFns(&h.mu, h.beforeCreate, t.Name) {
		if err := fn(ctx, t, input); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hooks) RunBeforeUpdate(ctx context.Context, t ir.TableDef, id any, input map[string]any) error {
	if h == nil {
		return nil
	}
	for _, fn := range fanFns(&h.mu, h.beforeUpdate, t.Name) {
		if err := fn(ctx, t, id, input); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hooks) RunBeforeDelete(ctx context.Context, t ir.TableDef, id any) error {
	if h == nil {
		return nil
	}
	for _, fn := range fanFns(&h.mu, h.beforeDelete, t.Name) {
		if err := fn(ctx, t, id); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hooks) RunBeforeSubscribe(ctx context.Context, t ir.TableDef) error {
	if h == nil {
		return nil
	}
	for _, fn := range fanFns(&h.mu, h.beforeSubscribe, t.Name) {
		if err := fn(ctx, t); err != nil {
			return err
		}
	}
	return nil
}

// RunBeforeChannel runs the channel hooks for ch with action "write"
// (publish) or "subscribe". Nil-safe like every Run method.
func (h *Hooks) RunBeforeChannel(ctx context.Context, ch ir.ChannelDef, action, groupID string) error {
	if h == nil {
		return nil
	}
	for _, fn := range fanFns(&h.mu, h.beforeChannel, ch.Name) {
		if err := fn(ctx, ch, action, groupID); err != nil {
			return err
		}
	}
	return nil
}

// ChannelReach registers fn for every scoped channel.
func (h *Hooks) ChannelReach(fn ChannelReachHook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.channelReach = append(h.channelReach, fn)
}

// RunChannelReach reports whether every ChannelReach hook admits the caller
// to events of ch in groupID. Without one there is nothing to ask.
func (h *Hooks) RunChannelReach(ctx context.Context, ch ir.ChannelDef, groupID string) (bool, error) {
	if h == nil {
		return true, nil
	}
	h.mu.RLock()
	fns := h.channelReach
	h.mu.RUnlock()
	for _, fn := range fns {
		if ok, err := fn(ctx, ch, groupID); err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

func (h *Hooks) RunAfterRead(ctx context.Context, t ir.TableDef, row map[string]any) error {
	if h == nil {
		return nil
	}
	for _, fn := range fanFns(&h.mu, h.afterRead, t.Name) {
		if err := fn(ctx, t, row); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hooks) RunAfterCreate(ctx context.Context, t ir.TableDef, row map[string]any) error {
	if h == nil {
		return nil
	}
	for _, fn := range fanFns(&h.mu, h.afterCreate, t.Name) {
		if err := fn(ctx, t, row); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hooks) RunAfterUpdate(ctx context.Context, t ir.TableDef, row map[string]any) error {
	if h == nil {
		return nil
	}
	for _, fn := range fanFns(&h.mu, h.afterUpdate, t.Name) {
		if err := fn(ctx, t, row); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hooks) RunAfterDelete(ctx context.Context, t ir.TableDef, id any) error {
	if h == nil {
		return nil
	}
	for _, fn := range fanFns(&h.mu, h.afterDelete, t.Name) {
		if err := fn(ctx, t, id); err != nil {
			return err
		}
	}
	return nil
}
