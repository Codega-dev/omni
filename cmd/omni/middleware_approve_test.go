package main

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/internal/auth"
)

// verdictDB steers the trust-gate lookups: the verdict rank per key
// hash or identity, the kind per hash, and whether the verdict column
// exists at all.
type verdictDB struct {
	ranks      map[string]int
	kinds      map[string]string
	noColumn   bool
	legacySeen []string
}

func (d *verdictDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	if d.noColumn && (strings.Contains(sql, "pr.approved") || strings.Contains(sql, "CASE approved")) {
		return fakeRow{scan: func(dest ...any) error {
			return &pgconn.PgError{Code: "42703", Message: `column "approved" does not exist`}
		}}
	}
	if strings.Contains(sql, "FROM apikeys") {
		return fakeRow{scan: func(dest ...any) error {
			hash, _ := args[0].(string)
			kind := "human"
			if k, ok := d.kinds[hash]; ok {
				kind = k
			}
			rank := 1
			if r, ok := d.ranks[hash]; ok {
				rank = r
			}
			*dest[0].(*string) = "user-" + hash
			*dest[1].(*string) = kind
			if len(dest) > 2 {
				*dest[2].(*int) = rank
			}
			return nil
		}}
	}
	return fakeRow{scan: func(dest ...any) error {
		id, _ := args[0].(string)
		rank := 1
		if r, ok := d.ranks[id]; ok {
			rank = r
		}
		*dest[0].(*int) = rank
		return nil
	}}
}

func (d *verdictDB) Exec(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

// TestAPIKeyLookup_TrustGate pins the HTTP half of the verdict through
// the real lookup closure: an approved plugin resolves, a pending or
// rejected one does not, and a human with no registration row is
// unaffected (the gate keys on kind, never on the rank alone).
func TestAPIKeyLookup_TrustGate(t *testing.T) {
	h := auth.HashAPIKey
	db := &verdictDB{
		ranks: map[string]int{h("k-approved"): 2, h("k-pending"): 1, h("k-rejected"): 0},
		kinds: map[string]string{h("k-approved"): "plugin", h("k-pending"): "plugin", h("k-rejected"): "plugin"},
	}
	lookup := apiKeyLookup(db, &pluginRegistry{})
	ctx := context.Background()

	u, err := lookup(ctx, "k-approved")
	if err != nil || u.ID != "user-"+h("k-approved") || u.Kind != "plugin" {
		t.Fatalf("approved plugin lookup = %+v %v", u, err)
	}
	for _, key := range []string{"k-pending", "k-rejected"} {
		if u, err := lookup(ctx, key); err == nil {
			t.Errorf("%s resolved to %+v, want refusal", key, u)
		} else if !strings.Contains(err.Error(), "not approved") {
			t.Errorf("%s err = %v, want the approval message", key, err)
		}
	}
	u, err = lookup(ctx, "k-human")
	if err != nil || u.Kind != "human" {
		t.Errorf("human lookup = %+v %v, want resolution regardless of rank", u, err)
	}
}

// TestAPIKeyLookup_ServiceKey: a service account's key authenticates with no
// Plugins row (the verdict reads pending, which gates plugins only), while a
// plugin key with no approved row is still refused.
func TestAPIKeyLookup_ServiceKey(t *testing.T) {
	h := auth.HashAPIKey
	db := &verdictDB{
		ranks: map[string]int{h("k-service"): 1, h("k-plugin"): 1},
		kinds: map[string]string{h("k-service"): "service", h("k-plugin"): "plugin"},
	}
	lookup := apiKeyLookup(db, &pluginRegistry{})
	ctx := context.Background()

	u, err := lookup(ctx, "k-service")
	if err != nil || u.ID != "user-"+h("k-service") || u.Kind != "service" {
		t.Errorf("service lookup = %+v %v, want kind service with no Plugins row", u, err)
	}
	if u, err := lookup(ctx, "k-plugin"); err == nil {
		t.Errorf("unapproved plugin key resolved to %+v, want refusal", u)
	}
}

// TestAPIKeyLookup_LegacyFallback pins the pre-gate behavior: when the
// verdict column is missing, lookups resolve exactly like before the
// gate existed.
func TestAPIKeyLookup_LegacyFallback(t *testing.T) {
	db := &verdictDB{noColumn: true, kinds: map[string]string{auth.HashAPIKey("k-old"): "plugin"}}
	lookup := apiKeyLookup(db, &pluginRegistry{})
	ctx := context.Background()

	u, err := lookup(ctx, "k-old")
	if err != nil || u.ID != "user-"+auth.HashAPIKey("k-old") || u.Kind != "plugin" {
		t.Errorf("legacy lookup = %+v %v, want the plugin user resolved", u, err)
	}
	if !pluginIdentityApproved(ctx, db, "user-k-old") {
		t.Error("legacy schema must read as approved — fail open, like the WS probe")
	}
}

// TestPluginIdentityApproved_DenyByDefault pins the bootstrap half: an
// identity with no registration row is denied under a required gate.
func TestPluginIdentityApproved_DenyByDefault(t *testing.T) {
	db := &verdictDB{ranks: map[string]int{"known": 2}}
	ctx := context.Background()

	if !pluginIdentityApproved(ctx, db, "known") {
		t.Error("approved identity denied")
	}
	if pluginIdentityApproved(ctx, db, "never-registered") {
		t.Error("row-less identity allowed — bootstrap must not bypass the gate")
	}
}
