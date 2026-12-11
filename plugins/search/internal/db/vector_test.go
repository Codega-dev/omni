package db_test

import (
	"context"
	"testing"

	"example.com/omni-plugin-search/internal/dbtest"
)

func TestOpenInstallsVector(t *testing.T) {
	d := dbtest.Open(t)
	var v string
	if err := d.Pool().QueryRow(context.Background(),
		`SELECT extversion FROM pg_extension WHERE extname='vector'`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	t.Logf("pgvector %s", v)
}
