package engine

import (
	"context"
	"testing"
)

// Compile-time: the production source provides the tx capability.
var _ TxSource = (*PgxSource)(nil)

// TestWithTx_NestedJoins_NoPool: a tx-scoped child must run a nested
// WithTx callback on itself (joining the ambient transaction). The child
// here has a nil pool, so any attempt to open a second transaction would
// nil-panic — the guard is what keeps this test alive.
func TestWithTx_NestedJoins_NoPool(t *testing.T) {
	child := &PgxSource{inTx: true}
	ran := false
	err := child.WithTx(context.Background(), func(ds DataSource) error {
		if ds != DataSource(child) {
			t.Error("nested WithTx did not hand back the ambient tx source")
		}
		ran = true
		return nil
	})
	if err != nil || !ran {
		t.Fatalf("nested WithTx: ran=%v err=%v", ran, err)
	}
}
