package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"example.com/omni/internal/auth"
)

func TestDelegationMinter(t *testing.T) {
	issuer := auth.NewIssuer([]byte("test-secret-test-secret-test-sec"), 15*time.Minute)
	lookup := func(_ context.Context, userID string) (int, error) {
		if userID == "missing" {
			return 0, errors.New("no such user")
		}
		return 7, nil
	}
	mint := newDelegationMinter(lookup, issuer)

	// An API-key caller carries no version; the minted token has the database's.
	tok, err := mint(context.Background(), auth.User{ID: "u1", Kind: "human"}, "plugin-chat")
	if err != nil {
		t.Fatal(err)
	}
	u, err := issuer.Verify(tok)
	if err != nil {
		t.Fatal(err)
	}
	if u.PermissionVersion != 7 || u.Actor != "plugin-chat" || u.Audience != auth.DelegatedAudience {
		t.Errorf("minted %+v, want pv 7, actor plugin-chat, delegated audience", u)
	}

	// A service account (API key only) is delegated to like a person.
	tok, err = mint(context.Background(), auth.User{ID: "s1", Kind: "service"}, "plugin-search")
	if err != nil {
		t.Fatalf("service caller: %v", err)
	}
	if u, err := issuer.Verify(tok); err != nil || u.Kind != "service" || u.PermissionVersion != 7 || u.Actor != "plugin-search" {
		t.Errorf("service minted %+v (%v), want kind service, pv 7, actor plugin-search", u, err)
	}

	if _, err := mint(context.Background(), auth.User{ID: "p1", Kind: "plugin"}, "plugin-chat"); err == nil {
		t.Error("minted a token for a plugin-kind caller")
	}
	if _, err := mint(context.Background(), auth.User{ID: "missing", Kind: "human"}, "plugin-chat"); err == nil || !strings.Contains(err.Error(), "no such user") {
		t.Errorf("lookup error not returned: %v", err)
	}
}
