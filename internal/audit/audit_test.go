package audit

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/internal/auth"
)

// fakeExec records the statement and arguments Write issues.
type fakeExec struct {
	sql  string
	args []any
}

func (f *fakeExec) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.sql = sql
	f.args = args
	return pgconn.CommandTag{}, nil
}

func TestWrite_FullEntry(t *testing.T) {
	ctx := auth.WithUser(context.Background(), auth.User{ID: "11111111-1111-1111-1111-111111111111"})
	fe := &fakeExec{}
	err := Write(ctx, fe, Entry{
		Action:       "update_invoices",
		ResourceType: "invoices",
		ResourceID:   "22222222-2222-2222-2222-222222222222",
		Before:       map[string]any{"amount": "10"},
		After:        map[string]any{"amount": "20"},
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if len(fe.args) != 6 {
		t.Fatalf("expected 6 args, got %d: %v", len(fe.args), fe.args)
	}
	if fe.args[0] != "11111111-1111-1111-1111-111111111111" {
		t.Errorf("actor = %v, want the context user", fe.args[0])
	}
	if fe.args[1] != "update_invoices" || fe.args[2] != "invoices" {
		t.Errorf("action/resource = %v/%v", fe.args[1], fe.args[2])
	}
	if fe.args[3] != "22222222-2222-2222-2222-222222222222" {
		t.Errorf("resource id = %v", fe.args[3])
	}
	before, ok := fe.args[4].(string)
	if !ok || before != `{"amount":"10"}` {
		t.Errorf("before_state = %v, want JSON string", fe.args[4])
	}
	if after, ok := fe.args[5].(string); !ok || after != `{"amount":"20"}` {
		t.Errorf("after_state = %v, want JSON string", fe.args[5])
	}
}

func TestWrite_CreateHasNoBefore(t *testing.T) {
	fe := &fakeExec{}
	// No user in context, and no Before snapshot — both must be SQL NULL.
	err := Write(context.Background(), fe, Entry{
		Action:       "create_invoices",
		ResourceType: "invoices",
		ResourceID:   "33333333-3333-3333-3333-333333333333",
		After:        map[string]any{"amount": "5"},
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if fe.args[0] != nil {
		t.Errorf("actor = %v, want nil with no context user", fe.args[0])
	}
	if fe.args[4] != nil {
		t.Errorf("before_state = %v, want nil for a create", fe.args[4])
	}
	if _, ok := fe.args[5].(string); !ok {
		t.Errorf("after_state = %v, want a JSON string", fe.args[5])
	}
}
