//go:build integration

package engine

import (
	"context"
	"errors"
	"testing"

	"example.com/omni/gen/parser"
)

const txTestDSL = `table Things {
  id    uuid  pk default(gen_random_uuid())
  label text
}
`

// txHarness applies txTestDSL and hands back the source plus the harness.
func txHarness(t *testing.T) (*PgxSource, *harness) {
	t.Helper()
	h := newHarness(t, txTestDSL)
	return NewPgxSource(h.pool), h
}

func countThings(t *testing.T, h *harness) int {
	t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(), `SELECT count(*) FROM things`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

// TestWithTx_CommitPersistsAll: two inserts in one WithTx both land.
func TestWithTx_CommitPersistsAll(t *testing.T) {
	src, h := txHarness(t)
	s, err := parser.Parse("tx.dsl", []byte(txTestDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	things := s.Tables["Things"]

	err = src.WithTx(context.Background(), func(ds DataSource) error {
		for _, label := range []string{"a", "b"} {
			if _, err := ds.Insert(context.Background(), things, map[string]any{"label": label}, []string{"id"}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithTx: %v", err)
	}
	if n := countThings(t, h); n != 2 {
		t.Errorf("rows = %d, want 2", n)
	}
}

// TestWithTx_ErrorRollsBack: a callback error discards every statement,
// including ones that already succeeded.
func TestWithTx_ErrorRollsBack(t *testing.T) {
	src, h := txHarness(t)
	s, _ := parser.Parse("tx.dsl", []byte(txTestDSL))
	things := s.Tables["Things"]

	boom := errors.New("boom")
	err := src.WithTx(context.Background(), func(ds DataSource) error {
		if _, err := ds.Insert(context.Background(), things, map[string]any{"label": "doomed"}, []string{"id"}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("WithTx err = %v, want boom", err)
	}
	if n := countThings(t, h); n != 0 {
		t.Errorf("rows = %d, want 0 after rollback", n)
	}
}

// TestWithTx_NestedSharesFate: an inner WithTx joins the outer
// transaction, so an outer failure discards the inner's writes too.
func TestWithTx_NestedSharesFate(t *testing.T) {
	src, h := txHarness(t)
	s, _ := parser.Parse("tx.dsl", []byte(txTestDSL))
	things := s.Tables["Things"]

	boom := errors.New("boom")
	err := src.WithTx(context.Background(), func(ds DataSource) error {
		inner := ds.(TxSource)
		if err := inner.WithTx(context.Background(), func(ds2 DataSource) error {
			_, err := ds2.Insert(context.Background(), things, map[string]any{"label": "inner"}, []string{"id"})
			return err
		}); err != nil {
			return err
		}
		return boom // outer aborts AFTER the inner "committed"
	})
	if !errors.Is(err, boom) {
		t.Fatalf("WithTx err = %v, want boom", err)
	}
	if n := countThings(t, h); n != 0 {
		t.Errorf("rows = %d, want 0 — inner WithTx must join the outer tx, not fork its own", n)
	}
}
