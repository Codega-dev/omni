package pluginproto

import (
	"context"
	"encoding/json"
	"testing"
)

// TestQuotaSentinel pins the Plan 179 invariant: negative = unlimited,
// zero = deny-all (even at zero usage). The old rule (0 = unlimited)
// must not come back.
func TestQuotaSentinel(t *testing.T) {
	huge := Quota{MaxStorageBytes: -1, StorageBytesUsed: 1 << 60, MaxAISpendCents: -1, AISpendCentsMonth: 1 << 60}
	if huge.Over() {
		t.Error("negative limits must allow, even at huge usage")
	}
	zeroAtZero := Quota{}
	if !zeroAtZero.StorageOver() || !zeroAtZero.AIOver() || !zeroAtZero.Over() {
		t.Error("Quota{} (zero limits, zero usage) must deny on every axis")
	}
	zeroAtHuge := Quota{StorageBytesUsed: 1 << 40, AISpendCentsMonth: 1 << 40}
	if !zeroAtHuge.Over() {
		t.Error("zero limits must deny at any usage")
	}
	atLimit := Quota{MaxStorageBytes: 100, StorageBytesUsed: 100, MaxAISpendCents: 50, AISpendCentsMonth: 49}
	if !atLimit.StorageOver() {
		t.Error("usage == max must deny (storage)")
	}
	if atLimit.AIOver() {
		t.Error("usage < max must allow (ai)")
	}
	below := Quota{MaxStorageBytes: 101, StorageBytesUsed: 100, MaxAISpendCents: 50, AISpendCentsMonth: 49}
	if below.Over() {
		t.Error("usage below max on every axis must allow")
	}
	// Usage never goes negative from the server (clamped at read), but a
	// hand-built negative must not flip a deny-all into an allow... it
	// counts as zero, which is still >= a zero max.
	neg := Quota{MaxStorageBytes: 0, StorageBytesUsed: -50}
	if !neg.StorageOver() {
		t.Error("negative usage against a zero limit must still deny")
	}
}

// TestAllowMatrix pins the AND rule: allowed only while NEITHER axis is
// over — group-over denies a user-under caller and vice versa.
func TestAllowMatrix(t *testing.T) {
	under := Quota{MaxStorageBytes: 1000, StorageBytesUsed: 10, MaxAISpendCents: 1000, AISpendCentsMonth: 10}
	over := Quota{MaxStorageBytes: 100, StorageBytesUsed: 100, MaxAISpendCents: 100, AISpendCentsMonth: 100}
	free := UnlimitedQuota()
	cases := []struct {
		name      string
		user      Quota
		group     Quota
		wantAllow bool
	}{
		{"both under allows", under, under, true},
		{"user over denies", over, under, false},
		{"group over denies", under, over, false},
		{"both over denies", over, over, false},
		{"both unlimited allows", free, free, true},
		{"user unlimited group under allows", free, under, true},
		{"user under group unlimited allows", under, free, true},
		{"user deny-all denies", Quota{}, free, false},
		{"group deny-all denies", free, Quota{}, false},
	}
	for _, c := range cases {
		if got := Allow(c.user, c.group); got != c.wantAllow {
			t.Errorf("%s: Allow = %v, want %v", c.name, got, c.wantAllow)
		}
	}
}

// TestUnlimitedQuotaIsExplicit pins the fail-open sentinel: negative
// limits (never the zero value) with zero usage.
func TestUnlimitedQuotaIsExplicit(t *testing.T) {
	q := UnlimitedQuota()
	if q.MaxStorageBytes != -1 || q.MaxAISpendCents != -1 {
		t.Errorf("UnlimitedQuota limits = %+v, want -1/-1", q)
	}
	if q.StorageBytesUsed != 0 || q.AISpendCentsMonth != 0 {
		t.Errorf("UnlimitedQuota usage = %+v, want 0/0", q)
	}
	if (Quota{}) == q {
		t.Error("UnlimitedQuota must never equal the zero value (which denies)")
	}
	if q.Over() {
		t.Error("UnlimitedQuota must allow")
	}
}

// TestQuotaJSONRoundTrip pins the omitempty removal: 0 and -1 limits
// alike survive an envelope round-trip, so a deny-all 0 is never
// confused with a missing field.
func TestQuotaJSONRoundTrip(t *testing.T) {
	for _, q := range []Quota{
		{},
		UnlimitedQuota(),
		{MaxStorageBytes: 0, StorageBytesUsed: 0, MaxAISpendCents: -1, AISpendCentsMonth: 42},
		{MaxStorageBytes: 1 << 40, StorageBytesUsed: 7, MaxAISpendCents: 100, AISpendCentsMonth: 99},
	} {
		raw, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		var back Quota
		if err := json.Unmarshal(raw, &back); err != nil {
			t.Fatal(err)
		}
		if back != q {
			t.Errorf("round-trip = %+v, want %+v (wire %s)", back, q, raw)
		}
	}
	// The zero value must serialize its limits explicitly: dropping 0
	// would let a deny-all read back as unlimited.
	raw, _ := json.Marshal(Quota{})
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["max_storage_bytes"] != float64(0) || m["max_ai_spend_cents"] != float64(0) {
		t.Errorf("zero Quota wire form drops its limits: %s", raw)
	}
}

// TestGroupQuotaContext pins the second axis on the context: attached,
// read back, and absent when never attached (treat as unlimited).
func TestGroupQuotaContext(t *testing.T) {
	if _, ok := GroupQuotaFromContext(context.Background()); ok {
		t.Error("bare context must report no group quota")
	}
	want := Quota{MaxStorageBytes: 100, StorageBytesUsed: 100, MaxAISpendCents: -1}
	ctx := WithGroupQuota(context.Background(), want)
	got, ok := GroupQuotaFromContext(ctx)
	if !ok {
		t.Fatal("attached group quota not present")
	}
	if got != want {
		t.Errorf("group quota = %+v, want %+v", got, want)
	}
	// The two axes ride independent keys.
	uq := Quota{MaxStorageBytes: 5, StorageBytesUsed: 1, MaxAISpendCents: 5, AISpendCentsMonth: 1}
	ctx = WithQuota(ctx, uq)
	if back, _ := QuotaFromContext(ctx); back != uq {
		t.Errorf("user quota disturbed by group quota: %+v", back)
	}
	if back, _ := GroupQuotaFromContext(ctx); back != want {
		t.Errorf("group quota disturbed by user quota: %+v", back)
	}
}
