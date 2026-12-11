package engine

import (
	"context"
	"strings"
	"testing"

	"example.com/omni/internal/auth"
)

// ownerDSL is the conventional shape the owner auto-fill hook keys on: a
// non-nullable owner_user_id foreign key into Users.
const ownerDSL = `
table Users {
  id uuid pk
}
table Docs {
  id            uuid pk
  title         text
  owner_user_id uuid ->Users.id
}
`

func TestBuiltin_OwnerAutoFill(t *testing.T) {
	s := parseSchema(t, ownerDSL)
	hooks := NewHooks()
	RegisterBuiltinHooks(s, &stubSource{}, hooks)
	td := s.Tables["Docs"]

	// Authenticated caller: owner is stamped from the request context,
	// since the file-upload input carries no owner field.
	in := map[string]any{"title": "x"}
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	if err := hooks.RunBeforeCreate(ctx, td, in); err != nil {
		t.Fatalf("RunBeforeCreate: %v", err)
	}
	if in["owner_user_id"] != "u1" {
		t.Fatalf("owner_user_id = %v, want u1", in["owner_user_id"])
	}

	// An explicit owner in the input is left untouched.
	in2 := map[string]any{"title": "x", "owner_user_id": "u2"}
	if err := hooks.RunBeforeCreate(ctx, td, in2); err != nil {
		t.Fatalf("RunBeforeCreate explicit: %v", err)
	}
	if in2["owner_user_id"] != "u2" {
		t.Fatalf("explicit owner overwritten: got %v", in2["owner_user_id"])
	}

	// A caller with no user identity (an unauthenticated request) hitting
	// a required owner column must reject with a clear message, not a raw
	// NOT NULL.
	in3 := map[string]any{"title": "x"}
	err := hooks.RunBeforeCreate(context.Background(), td, in3)
	if err == nil || !strings.Contains(err.Error(), "owner_user_id requires an authenticated user") {
		t.Fatalf("expected clear owner error for an identity-less caller, got %v", err)
	}
}
