package dbtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"math"
	mrand "math/rand"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"example.com/omni-plugin-search/internal/db"
)

const defaultAdminDSN = "postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable"

// AdminDSN returns the DSN of the maintenance database the scratch databases
// are created from: the local postgres superuser. It reads no environment
// (configuration comes from the ini, OS facts from omni/platform).
func AdminDSN() string {
	return defaultAdminDSN
}

// Open creates a scratch database, opens it with db.Open and drops it on
// cleanup. It skips the test when Postgres or pgvector 0.8.0+ is missing.
func Open(t *testing.T) *db.DB {
	t.Helper()
	d, _ := OpenDSN(t)
	return d
}

// OpenDSN is Open that also returns the scratch database's connection URL.
func OpenDSN(t *testing.T) (*db.DB, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	admin, err := pgx.Connect(ctx, AdminDSN())
	if err != nil {
		t.Skipf("no Postgres at %s: %v", AdminDSN(), err)
	}
	defer admin.Close(ctx)

	var ok bool
	if err := admin.QueryRow(ctx, `
		SELECT COALESCE((SELECT string_to_array(default_version, '.')::int[] >= ARRAY[0,8]
		                   FROM pg_available_extensions WHERE name = 'vector'), false)`).Scan(&ok); err != nil || !ok {
		t.Skipf("pgvector 0.8.0 or later is not available on %s (err=%v)", AdminDSN(), err)
	}

	var b [6]byte
	_, _ = rand.Read(b[:])
	name := "omni_search_test_" + hex.EncodeToString(b[:])
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Skipf("cannot create scratch database: %v", err)
	}
	u, err := url.Parse(AdminDSN())
	if err != nil {
		t.Fatalf("parse admin DSN: %v", err)
	}
	u.Path = "/" + name
	dsn := u.String()

	d, err := db.Open(ctx, dsn)
	if err != nil {
		dropDB(name)
		t.Fatalf("db.Open scratch database: %v", err)
	}
	t.Cleanup(func() {
		d.Close()
		dropDB(name)
	})
	return d, dsn
}

func dropDB(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := pgx.Connect(ctx, AdminDSN())
	if err != nil {
		return
	}
	defer c.Close(ctx)
	_, _ = c.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
}

// Dim is the embedding dimension of search_chunks.embedding.
const Dim = 768

// ClusteredVectors returns n deterministic unit vectors of Dim dimensions drawn
// around `clusters` random centres, so nearest neighbours are meaningful.
func ClusteredVectors(seed int64, n, clusters int) [][]float32 {
	rng := mrand.New(mrand.NewSource(seed))
	centres := make([][]float32, clusters)
	for c := range centres {
		centres[c] = randUnit(rng)
	}
	out := make([][]float32, n)
	for i := range out {
		c := centres[i%clusters]
		v := make([]float32, Dim)
		var norm float64
		for j := range v {
			v[j] = c[j] + float32(rng.NormFloat64())*0.05
			norm += float64(v[j] * v[j])
		}
		norm = math.Sqrt(norm)
		for j := range v {
			v[j] /= float32(norm)
		}
		out[i] = v
	}
	return out
}

func randUnit(rng *mrand.Rand) []float32 {
	v := make([]float32, Dim)
	var norm float64
	for j := range v {
		v[j] = float32(rng.NormFloat64())
		norm += float64(v[j] * v[j])
	}
	norm = math.Sqrt(norm)
	for j := range v {
		v[j] /= float32(norm)
	}
	return v
}

// Literal formats v as a pgvector text literal.
func Literal(v []float32) string {
	parts := make([]string, len(v))
	for i, f := range v {
		parts[i] = strconv.FormatFloat(float64(f), 'g', -1, 32)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// Seed registers repoID (idempotently) and writes one document whose chunks
// carry vecs, straight through SQL so it does not depend on the code under
// test. principals restricts the document; nil leaves it inheriting the repo.
func Seed(t *testing.T, d *db.DB, repoID, docID string, principals []string, vecs [][]float32) {
	t.Helper()
	ctx := context.Background()
	if principals == nil {
		principals = []string{}
	}
	pool := d.Pool()
	if _, err := pool.Exec(ctx, `INSERT INTO search_repos (repo_id, display_name, base_url, index_name)
		VALUES ($1, $1, '', $1) ON CONFLICT DO NOTHING`, repoID); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO search_documents (repo_id, doc_id, source_type, content_hash, chunk_count, doc_principals)
		VALUES ($1, $2, 'text', 'h', $3, $4) ON CONFLICT DO NOTHING`, repoID, docID, len(vecs), principals); err != nil {
		t.Fatalf("seed doc: %v", err)
	}
	batch := &pgx.Batch{}
	for i, v := range vecs {
		batch.Queue(`INSERT INTO search_chunks (repo_id, doc_id, chunk_index, content, embedding)
			VALUES ($1, $2, $3, $4, $5::halfvec)`, repoID, docID, i, docID+" chunk", Literal(v))
	}
	br := pool.SendBatch(ctx, batch)
	defer br.Close()
	for range vecs {
		if _, err := br.Exec(); err != nil {
			t.Fatalf("seed chunk: %v", err)
		}
	}
}
