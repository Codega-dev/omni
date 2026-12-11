package engine

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
)

// RegisterPersonalHooks installs default-deny enforcement on every
// @personal(col) table in s. The semantics mirror scoped hooks but key
// on a recipient user id instead of a group:
//
//   - BeforeList injects OwnerScope{Column, UserID} so SQL and stub both
//     filter to the caller's rows. No user means no rows (empty result,
//     never an error that leaks the table's existence).
//   - AfterRead drops a row whose column is not the caller's id as if
//     absent.
//   - BeforeCreate forces a human caller's row to carry their id and
//     rejects a different supplied value; scope is forced to "user"
//     when the table carries a scope column.
//   - BeforeUpdate / BeforeDelete make the column immutable and refuse
//     another user's row (explicit read-before-write so a direct storage
//     path cannot bypass the after_read gate).
//   - AfterCreate fans out server/group notices: one copy per other
//     recipient sharing a broadcast_id (see registerPersonalFanout).
//
// A plugin caller is unrestricted (the same bypass the
// scoped hooks use for the all-groups case).
func RegisterPersonalHooks(s ir.Schema, h *Hooks, ds DataSource) {
	if h == nil {
		return
	}
	for _, name := range s.TableNames() {
		t := s.Tables[name]
		if t.Directives.Personal == "" {
			continue
		}
		registerPersonalEnforcement(t, h, ds)
		registerPersonalFanout(s, t, h, ds)
	}
}

func registerPersonalEnforcement(t ir.TableDef, h *Hooks, ds DataSource) {
	tableName := t.Name
	column := t.Directives.Personal

	h.BeforeList(tableName, func(ctx context.Context, _ ir.TableDef, opt *ListOptions) error {
		if isPersonalBypass(ctx) {
			return nil
		}
		u, ok := auth.UserFromContext(ctx)
		if !ok || u.ID == "" {
			opt.OwnerScope = &OwnerScope{Column: column, UserID: ""}
			return nil
		}
		opt.OwnerScope = &OwnerScope{Column: column, UserID: u.ID}
		return nil
	})

	h.AfterRead(tableName, func(ctx context.Context, _ ir.TableDef, row map[string]any) error {
		if isPersonalBypass(ctx) {
			return nil
		}
		u, ok := auth.UserFromContext(ctx)
		if !ok || u.ID == "" {
			return fmt.Errorf("personal %s: not found", tableName)
		}
		if ownerIDString(row[column]) != u.ID {
			return fmt.Errorf("personal %s: not found", tableName)
		}
		return nil
	})

	h.BeforeCreate(tableName, func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
		if isPersonalBypass(ctx) {
			return nil
		}
		u, ok := auth.UserFromContext(ctx)
		if !ok || u.ID == "" {
			return fmt.Errorf("personal %s: requires an authenticated user", tableName)
		}
		if v, present := input[column]; present && v != nil {
			if s, _ := UUIDScalar.Serialize(v).(string); s != "" {
				if s != u.ID {
					return fmt.Errorf("personal %s: %s belongs to another user", tableName, column)
				}
			} else if fmt.Sprint(v) != u.ID {
				return fmt.Errorf("personal %s: %s belongs to another user", tableName, column)
			}
		}
		input[column] = u.ID
		if _, hasScope := t.FieldsByName["scope"]; hasScope {
			input["scope"] = "user"
		}
		return nil
	})

	h.BeforeUpdate(tableName, func(ctx context.Context, _ ir.TableDef, id any, input map[string]any) error {
		if isPersonalBypass(ctx) {
			return nil
		}
		u, ok := auth.UserFromContext(ctx)
		if !ok || u.ID == "" {
			return fmt.Errorf("personal %s: requires an authenticated user", tableName)
		}
		if _, present := input[column]; present {
			return fmt.Errorf("personal %s: %s is immutable", tableName, column)
		}
		if ds == nil {
			return nil
		}
		row, err := ds.GetByID(ctx, t, []string{column}, id)
		if err != nil {
			return err
		}
		if row == nil {
			return nil
		}
		if ownerIDString(row[column]) != u.ID {
			return fmt.Errorf("personal %s: not found", tableName)
		}
		return nil
	})

	h.BeforeDelete(tableName, func(ctx context.Context, t2 ir.TableDef, id any) error {
		if isPersonalBypass(ctx) {
			return nil
		}
		u, ok := auth.UserFromContext(ctx)
		if !ok || u.ID == "" {
			return fmt.Errorf("personal %s: requires an authenticated user", tableName)
		}
		if ds == nil {
			return nil
		}
		row, err := ds.GetByID(ctx, t2, []string{column}, id)
		if err != nil {
			return err
		}
		if row == nil {
			return nil
		}
		if ownerIDString(row[column]) != u.ID {
			return fmt.Errorf("personal %s: not found", tableName)
		}
		return nil
	})
}

// isPersonalBypass reports whether ctx belongs to a caller unrestricted
// by personal scoping: any plugin service account (the same bypass the
// scoped hooks use for all-groups).
func isPersonalBypass(ctx context.Context) bool {
	u, ok := auth.UserFromContext(ctx)
	if !ok {
		return false
	}
	return u.Kind == "plugin"
}

// registerPersonalFanout installs the broadcast fan-out for one personal
// table: when a privileged caller creates a row with scope server/group
// and no broadcast_id, one copy per other recipient is inserted through
// the engine's own create path with the creator's context, sharing a
// fresh broadcast_id that is also written back onto the original row.
// server targets every enabled human user; group targets every human
// with a membership in the row's group or beneath it. The original row
// stays the creator's own copy. A failed copy logs and continues. Copies
// carry scope preserved but a non-null broadcast_id, and the hook skips
// any row that already has one so a copy never fans out again.
func registerPersonalFanout(s ir.Schema, t ir.TableDef, h *Hooks, ds DataSource) {
	if !hasPersonalFanout(t) {
		return
	}
	tableName := t.Name
	column := t.Directives.Personal
	h.AfterCreate(tableName, func(ctx context.Context, td ir.TableDef, row map[string]any) error {
		if ownerBroadcastID(row) != "" {
			return nil
		}
		scope, _ := row["scope"].(string)
		if scope != "server" && scope != "group" {
			return nil
		}
		if !isPersonalBypass(ctx) {
			return nil
		}
		if ds == nil {
			return nil
		}
		recipients, err := personalFanoutRecipients(ctx, ds, s, t, row)
		if err != nil {
			return nil
		}
		if len(recipients) == 0 {
			return nil
		}
		broadcastID := uuid.NewString()
		originalRecipient := ownerIDString(row[column])
		for _, recipient := range recipients {
			if recipient == "" || recipient == originalRecipient {
				continue
			}
			copy := personalFanoutCopy(t, column, row, recipient, broadcastID)
			inserted, err := ds.Insert(ctx, t, copy, AllColumns(t))
			if err != nil {
				continue
			}
			maybePublishEvent(ctx, ds, t, "inserted", inserted)
		}
		row["broadcast_id"] = broadcastID
		if id, ok := row["id"]; ok && id != nil {
			_ = updateBroadcastID(ctx, ds, t, id, broadcastID)
		}
		return nil
	})
}

// hasPersonalFanout reports whether a @personal table has the broadcast
// shape (a scope and a broadcast_id column) that registerPersonalFanout
// fans out on. On such a table a privileged creator names the recipient;
// on any other @personal table the column is always the caller's own id.
func hasPersonalFanout(t ir.TableDef) bool {
	_, hasBroadcast := t.FieldsByName["broadcast_id"]
	_, hasScope := t.FieldsByName["scope"]
	return hasBroadcast && hasScope
}

// ownerBroadcastID returns the row's broadcast_id as text, "" when null.
func ownerBroadcastID(row map[string]any) string {
	v, ok := row["broadcast_id"]
	if !ok || v == nil {
		return ""
	}
	if s, _ := UUIDScalar.Serialize(v).(string); s != "" {
		return s
	}
	s := fmt.Sprint(v)
	if s == "<nil>" || s == "" {
		return ""
	}
	return s
}

// updateBroadcastID writes the shared broadcast_id back onto the original
// row. Failures are swallowed: the copies already share the id and the
// original creation must not fail because the write-back did not.
func updateBroadcastID(ctx context.Context, ds DataSource, t ir.TableDef, id any, broadcastID string) error {
	_, err := ds.Update(ctx, t, id, map[string]any{"broadcast_id": broadcastID}, AllColumns(t))
	return err
}

// personalFanoutCopy builds one recipient's copy: the notice content
// shared, a fresh id left to the store, the recipient and broadcast set,
// per-copy read/dismiss state and timestamps left null/default.
func personalFanoutCopy(t ir.TableDef, column string, row map[string]any, recipient, broadcastID string) map[string]any {
	out := map[string]any{}
	for i := range t.Fields {
		name := t.Fields[i].Name
		switch name {
		case "id", "created_at", "updated_at", "read_at", "dismissed_at":
			continue
		case "broadcast_id":
			out[name] = broadcastID
			continue
		}
		if name == column {
			out[name] = recipient
			continue
		}
		if v, ok := row[name]; ok && v != nil {
			out[name] = v
		}
	}
	out[column] = recipient
	out["broadcast_id"] = broadcastID
	return out
}

// personalFanoutRecipients resolves who else receives one server- or
// group-wide notice: every enabled human user for server scope; every
// enabled human with a membership in the row's group or beneath it for
// group scope. It mirrors groupResolver's downward expansion (membership
// in a group reaches every child) without calling the resolver per user.
func personalFanoutRecipients(ctx context.Context, ds DataSource, s ir.Schema, t ir.TableDef, row map[string]any) ([]string, error) {
	usersTable, ok := s.Tables["Users"]
	if !ok {
		return nil, nil
	}
	userRows, err := ds.List(ctx, usersTable, AllColumns(usersTable), ListOptions{})
	if err != nil {
		return nil, err
	}
	enabledHumans := map[string]bool{}
	for _, u := range userRows {
		if kind, hasKind := u["kind"]; hasKind && kind != nil {
			if fmt.Sprint(kind) != "" && fmt.Sprint(kind) != "human" {
				continue
			}
		}
		if disabled, ok := u["disabled"].(bool); ok && disabled {
			continue
		}
		id := ownerIDString(u["id"])
		if id != "" {
			enabledHumans[id] = true
		}
	}
	scope, _ := row["scope"].(string)
	if scope == "server" {
		out := make([]string, 0, len(enabledHumans))
		for id := range enabledHumans {
			out = append(out, id)
		}
		return out, nil
	}
	if scope != "group" {
		return nil, nil
	}
	groupsTable, ok := s.Tables["Groups"]
	if !ok {
		return nil, nil
	}
	membershipsTable, ok := s.Tables["Memberships"]
	if !ok {
		return nil, nil
	}
	groupID := ownerIDString(row["group_id"])
	if groupID == "" {
		return nil, nil
	}
	target, err := ds.GetByID(ctx, groupsTable, AllColumns(groupsTable), groupID)
	if err != nil || target == nil {
		return nil, nil
	}
	targetPath := fmt.Sprint(target["path"])
	if targetPath == "" || targetPath == "<nil>" {
		return nil, nil
	}
	groupRows, err := ds.List(ctx, groupsTable, AllColumns(groupsTable), ListOptions{})
	if err != nil {
		return nil, err
	}
	descendants := map[string]bool{}
	for _, g := range groupRows {
		path := fmt.Sprint(g["path"])
		if path == targetPath || (targetPath != "" && len(path) > len(targetPath) && path[:len(targetPath)+1] == targetPath+".") {
			if id := ownerIDString(g["id"]); id != "" {
				descendants[id] = true
			}
		}
	}
	membershipRows, err := ds.List(ctx, membershipsTable, AllColumns(membershipsTable), ListOptions{})
	if err != nil {
		return nil, err
	}
	outSet := map[string]bool{}
	for _, m := range membershipRows {
		if !descendants[ownerIDString(m["group_id"])] {
			continue
		}
		uid := ownerIDString(m["user_id"])
		if enabledHumans[uid] {
			outSet[uid] = true
		}
	}
	out := make([]string, 0, len(outSet))
	for id := range outSet {
		out = append(out, id)
	}
	return out, nil
}

// ownerIDString normalises a recipient column to a canonical UUID string
// so it can be compared against the authenticated user id (which arrives
// as canonical text). PgxSource already normalizes uuid columns; the
// [16]byte branch is for values that did not come through PgxSource.
// Mirrors groupIDString's [16]byte handling.
func ownerIDString(v any) string {
	switch g := v.(type) {
	case string:
		return g
	case [16]byte:
		return uuid.UUID(g).String()
	case uuid.UUID:
		return g.String()
	case []byte:
		if id, err := uuid.FromBytes(g); err == nil {
			return id.String()
		}
	}
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// CanonicalOwnerID is the exported form of ownerIDString for integration
// tests that compare broadcast ids from sources that bypass PgxSource's
// normalization ([16]byte) against canonical text.
func CanonicalOwnerID(v any) string { return ownerIDString(v) }
