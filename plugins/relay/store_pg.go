package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pgStore is the Postgres-backed Store. Relay's tables live beside
// RELAY_DATABASE_URL (search pattern): own database, forward-only
// migrations, nothing in the engine to change. The database is created
// automatically when missing, like search's.
//
// **invariant:** after openPGStore returns, the database exists and all
// migrations are applied. Enqueue/UpsertSchedule serialize on mu: the
// plugin is ModeExclusive (one process), so an in-process mutex closes
// the select-then-insert race that ON CONFLICT on a partial index cannot
// express (terminal rows must win the conflict by doing nothing).
type pgStore struct {
	pool *pgxpool.Pool
	mu   sync.Mutex
}

func openPGStore(ctx context.Context, connURL string) (*pgStore, error) {
	if err := ensureRelayDatabase(ctx, connURL); err != nil {
		return nil, err
	}
	pool, err := pgxpool.New(ctx, connURL)
	if err != nil {
		return nil, fmt.Errorf("relay: db: connect: %w", err)
	}
	s := &pgStore{pool: pool}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

// Close releases the connection pool.
func (s *pgStore) Close() { s.pool.Close() }

// ensureRelayDatabase connects to the `postgres` maintenance database on
// the same host and creates the target database when missing (search
// pattern; requires CREATEDB on the configured user).
func ensureRelayDatabase(ctx context.Context, connURL string) error {
	u, err := url.Parse(connURL)
	if err != nil {
		return fmt.Errorf("relay: db: parse URL: %w", err)
	}
	targetDB := strings.TrimPrefix(u.Path, "/")
	if targetDB == "" {
		return fmt.Errorf("relay: db: URL has no database path component")
	}
	pool, err := pgxpool.New(ctx, connURL)
	if err == nil {
		pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		perr := pool.Ping(pingCtx)
		cancel()
		pool.Close()
		if perr == nil {
			return nil
		}
	}
	maintURL := *u
	maintURL.Path = "/postgres"
	maintConn, err := pgx.Connect(ctx, maintURL.String())
	if err != nil {
		return fmt.Errorf("relay: db: connect to maintenance DB: %w", err)
	}
	defer maintConn.Close(ctx)
	// CREATE DATABASE cannot take a parameter or run conditionally in one
	// statement; the SELECT 'CREATE DATABASE ...' WHERE NOT EXISTS form is
	// psql's \gexec idiom, which over pgx only returns the text and never
	// creates anything — the per-project omni_<project>_relay database was
	// never made and relay crash-looped. Create it and accept "already
	// exists" (42P04) from a concurrent start.
	if _, err := maintConn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{targetDB}.Sanitize()); err != nil {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42P04" {
			return fmt.Errorf("relay: db: create database %q: %w", targetDB, err)
		}
	}
	// Re-connect through the pool path; a second attempt surfaces the
	// real error when creation was impossible.
	pool2, err := pgxpool.New(ctx, connURL)
	if err != nil {
		return fmt.Errorf("relay: db: connect: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if perr := pool2.Ping(pingCtx); perr != nil {
		pool2.Close()
		return fmt.Errorf("relay: db: target database %q unreachable: %w", targetDB, perr)
	}
	pool2.Close()
	return nil
}

var relayMigrations = []struct {
	version int
	sql     string
}{
	{1, `
CREATE TABLE IF NOT EXISTS relay_schema_versions (
    version    INTEGER PRIMARY KEY,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS relay_jobs (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    handler         TEXT NOT NULL,
    body            JSONB NOT NULL DEFAULT '{}',
    run_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    status          TEXT NOT NULL DEFAULT 'queued',
    attempts        INTEGER NOT NULL DEFAULT 0,
    max_attempts    INTEGER NOT NULL DEFAULT 5,
    idempotency_key TEXT NOT NULL DEFAULT '',
    ticket_id       UUID NULL,
    quiet           BOOLEAN NOT NULL DEFAULT false,
    last_error      TEXT NOT NULL DEFAULT '',
    next_run_at     TIMESTAMPTZ NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS relay_jobs_key_uniq
    ON relay_jobs (idempotency_key) WHERE idempotency_key <> '';
CREATE INDEX IF NOT EXISTS relay_jobs_drain_idx
    ON relay_jobs (status, run_at, next_run_at, updated_at);

CREATE TABLE IF NOT EXISTS relay_schedules (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name          TEXT NOT NULL UNIQUE,
    handler       TEXT NOT NULL,
    body          JSONB NOT NULL DEFAULT '{}',
    cron          TEXT NOT NULL,
    origin        TEXT NOT NULL DEFAULT 'api',
    enabled       BOOLEAN NOT NULL DEFAULT true,
    last_fired_at TIMESTAMPTZ NULL,
    next_fire_at  TIMESTAMPTZ NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
`},
}

func (s *pgStore) migrate(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS relay_schema_versions (
		    version    INTEGER PRIMARY KEY,
		    applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`); err != nil {
		return fmt.Errorf("relay: db: bootstrap versions table: %w", err)
	}
	var current int
	_ = s.pool.QueryRow(ctx,
		`SELECT COALESCE(MAX(version), 0) FROM relay_schema_versions`).Scan(&current)
	for _, m := range relayMigrations {
		if m.version <= current {
			continue
		}
		if _, err := s.pool.Exec(ctx, m.sql); err != nil {
			return fmt.Errorf("relay: db: migration %d: %w", m.version, err)
		}
		if _, err := s.pool.Exec(ctx,
			`INSERT INTO relay_schema_versions (version) VALUES ($1)`, m.version); err != nil {
			return fmt.Errorf("relay: db: record migration %d: %w", m.version, err)
		}
	}
	return nil
}

const jobColumns = `id::text, handler, body, run_at, status, attempts, max_attempts,
	idempotency_key, COALESCE(ticket_id::text, ''), quiet, last_error, next_run_at,
	created_at, updated_at`

func scanJob(row pgx.Row) (Job, error) {
	var j Job
	var status string
	var body []byte
	var ticket string
	err := row.Scan(&j.ID, &j.Handler, &body, &j.RunAt, &status,
		&j.Attempts, &j.MaxMoves, &j.Key, &ticket, &j.Quiet,
		&j.LastError, &j.NextRunAt, &j.CreatedAt, &j.UpdatedAt)
	if err != nil {
		return Job{}, err
	}
	j.Status = JobStatus(status)
	j.Body = json.RawMessage(body)
	j.TicketID = ticket
	return j, nil
}

// Enqueue inserts a job, converging on the idempotency key: re-enqueueing
// an already-queued key is a no-op update (never a duplicate), and
// re-enqueueing a terminal key returns the finished row and creates
// nothing — the machinery that kills self-retriggering loops loudly.
func (s *pgStore) Enqueue(ctx context.Context, p EnqueueParams, now time.Time) (Job, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.Key != "" {
		row := s.pool.QueryRow(ctx,
			`SELECT `+jobColumns+` FROM relay_jobs WHERE idempotency_key = $1`, p.Key)
		existing, err := scanJob(row)
		if err == nil {
			if existing.Status.Terminal() {
				return existing, true, nil
			}
			runAt := existing.RunAt
			if existing.Status == JobQueued && !p.RunAt.IsZero() {
				runAt = p.RunAt
			}
			maxMoves := p.MaxMoves
			if maxMoves < 1 {
				maxMoves = existing.MaxMoves
			}
			updated, err := s.updateConverged(ctx, existing.ID, p.Body, runAt, maxMoves, p.TicketID, p.Quiet, now)
			if err != nil {
				return Job{}, false, err
			}
			return updated, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return Job{}, false, fmt.Errorf("relay: enqueue: %w", err)
		}
	}
	var ticket any
	if p.TicketID != "" {
		ticket = p.TicketID
	}
	runAt := p.RunAt
	if runAt.IsZero() {
		runAt = now
	}
	maxMoves := p.MaxMoves
	if maxMoves < 1 {
		maxMoves = defaultMaxAttempts
	}
	row := s.pool.QueryRow(ctx, `
		INSERT INTO relay_jobs (handler, body, run_at, max_attempts, idempotency_key, ticket_id, quiet, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8)
		RETURNING `+jobColumns,
		p.Handler, string(p.Body), runAt, maxMoves, p.Key, ticket, p.Quiet, now)
	j, err := scanJob(row)
	if err != nil {
		return Job{}, false, fmt.Errorf("relay: enqueue: %w", err)
	}
	return j, false, nil
}

func (s *pgStore) updateConverged(ctx context.Context, id string, body json.RawMessage, runAt time.Time, maxMoves int, ticketID string, quiet bool, now time.Time) (Job, error) {
	var ticket any
	if ticketID != "" {
		ticket = ticketID
	}
	row := s.pool.QueryRow(ctx, `
		UPDATE relay_jobs SET body = $2, run_at = $3, max_attempts = $4,
		    ticket_id = $5, quiet = $6, updated_at = $7
		WHERE id = $1::uuid RETURNING `+jobColumns,
		id, string(body), runAt, maxMoves, ticket, quiet, now)
	return scanJob(row)
}

// Cancel marks a live job cancelled, by id or by key. Terminal rows are
// left alone; cancelling one reports ok=false rather than failing.
func (s *pgStore) Cancel(ctx context.Context, idOrKey string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	tag, err := s.pool.Exec(ctx, `
		UPDATE relay_jobs SET status = 'cancelled', updated_at = $2
		WHERE (id::text = $1 OR (idempotency_key = $1 AND idempotency_key <> ''))
		  AND status IN ('queued', 'claimed', 'backing_off')`, idOrKey, now)
	if err != nil {
		return false, fmt.Errorf("relay: cancel: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// List is read-only: it never mutates, so a readout cannot lose work.
func (s *pgStore) List(ctx context.Context, f ListFilter) ([]Job, error) {
	q := `SELECT ` + jobColumns + ` FROM relay_jobs WHERE 1=1`
	var args []any
	if f.Status != "" {
		args = append(args, f.Status)
		q += fmt.Sprintf(` AND status = $%d`, len(args))
	}
	if f.Handler != "" {
		args = append(args, f.Handler)
		q += fmt.Sprintf(` AND handler = $%d`, len(args))
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	args = append(args, limit)
	q += fmt.Sprintf(` ORDER BY updated_at DESC LIMIT $%d`, len(args))
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("relay: list: %w", err)
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("relay: list: %w", err)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ClaimDue atomically claims due jobs with SELECT … FOR UPDATE SKIP
// LOCKED: concurrent claimants never double-claim, and a crash between
// claim and completion leaves the row claimed with a stale updated_at —
// which re-fires on the next sweep (at-least-once, always).
func (s *pgStore) ClaimDue(ctx context.Context, now time.Time, limit int) ([]Job, error) {
	if limit < 1 {
		limit = 1
	}
	lease := now.Add(-claimLease)
	rows, err := s.pool.Query(ctx, `
		WITH due AS (
		    SELECT id AS due_id FROM relay_jobs
		    WHERE (status = 'queued' AND run_at <= $1)
		       OR (status = 'backing_off' AND next_run_at IS NOT NULL AND next_run_at <= $1)
		       OR (status = 'claimed' AND updated_at <= $2)
		    ORDER BY COALESCE(next_run_at, run_at) ASC
		    LIMIT $3
		    FOR UPDATE SKIP LOCKED
		)
		UPDATE relay_jobs j SET status = 'claimed', updated_at = $1
		FROM due WHERE j.id = due.due_id
		RETURNING `+jobColumns, now, lease, limit)
	if err != nil {
		return nil, fmt.Errorf("relay: claim: %w", err)
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("relay: claim: %w", err)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// Complete moves a claimed job to done.
func (s *pgStore) Complete(ctx context.Context, id string, now time.Time) (Job, error) {
	row := s.pool.QueryRow(ctx, `
		UPDATE relay_jobs SET status = 'done', updated_at = $2
		WHERE id = $1::uuid AND status = 'claimed'
		RETURNING `+jobColumns, id, now)
	j, err := scanJob(row)
	if err != nil {
		return Job{}, fmt.Errorf("relay: complete %s: %w", id, err)
	}
	return j, nil
}

// Fail applies the attempt budget: dead when exhausted, else parked out
// of the drain path with next_run_at set.
func (s *pgStore) Fail(ctx context.Context, id, lastErr string, now time.Time) (Job, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT `+jobColumns+` FROM relay_jobs WHERE id = $1::uuid`, id)
	j, err := scanJob(row)
	if err != nil {
		return Job{}, fmt.Errorf("relay: fail %s: %w", id, err)
	}
	j = applyFailure(j, lastErr, now)
	var next any
	if j.NextRunAt != nil {
		next = *j.NextRunAt
	}
	row = s.pool.QueryRow(ctx, `
		UPDATE relay_jobs SET status = $2, attempts = $3, last_error = $4,
		    next_run_at = $5, updated_at = $6
		WHERE id = $1::uuid RETURNING `+jobColumns,
		id, string(j.Status), j.Attempts, j.LastError, next, now)
	return scanJob(row)
}

// Kill dead-letters a job at once, regardless of remaining budget.
func (s *pgStore) Kill(ctx context.Context, id, lastErr string, now time.Time) (Job, error) {
	row := s.pool.QueryRow(ctx, `
		UPDATE relay_jobs SET status = 'dead', last_error = $2,
		    next_run_at = NULL, updated_at = $3
		WHERE id = $1::uuid AND status NOT IN ('done', 'dead', 'cancelled')
		RETURNING `+jobColumns, id, lastErr, now)
	j, err := scanJob(row)
	if err != nil {
		return Job{}, fmt.Errorf("relay: dead-letter %s: %w", id, err)
	}
	return j, nil
}

func scanSchedule(row pgx.Row) (Schedule, error) {
	var s Schedule
	var body []byte
	err := row.Scan(&s.Name, &s.Handler, &body, &s.Cron, &s.Origin,
		&s.Enabled, &s.LastFired, &s.NextFire, &s.CreatedAt, &s.UpdatedAt)
	if err != nil {
		return Schedule{}, err
	}
	s.Body = json.RawMessage(body)
	return s, nil
}

const scheduleColumns = `name, handler, body, cron, origin, enabled,
	last_fired_at, next_fire_at, created_at, updated_at`

// UpsertSchedule converges by natural key (name): file-declared rows and
// API rows share the path; last_fired_at is preserved when the caller
// did not set it (converge passes none, so a re-converge never loses
// the last/next readout).
func (s *pgStore) UpsertSchedule(ctx context.Context, sched Schedule, now time.Time) (Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	body := sched.Body
	if len(body) == 0 {
		body = json.RawMessage("{}")
	}
	origin := sched.Origin
	if origin == "" {
		origin = OriginAPI
	}
	row := s.pool.QueryRow(ctx, `
		INSERT INTO relay_schedules (name, handler, body, cron, origin, enabled, last_fired_at, next_fire_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9)
		ON CONFLICT (name) DO UPDATE SET
		    handler = EXCLUDED.handler, body = EXCLUDED.body, cron = EXCLUDED.cron,
		    origin = EXCLUDED.origin, enabled = EXCLUDED.enabled,
		    last_fired_at = COALESCE(EXCLUDED.last_fired_at, relay_schedules.last_fired_at),
		    next_fire_at = EXCLUDED.next_fire_at, updated_at = EXCLUDED.updated_at
		RETURNING `+scheduleColumns,
		sched.Name, sched.Handler, string(body), sched.Cron, origin,
		sched.Enabled, sched.LastFired, sched.NextFire, now)
	out, err := scanSchedule(row)
	if err != nil {
		return Schedule{}, fmt.Errorf("relay: upsert schedule %q: %w", sched.Name, err)
	}
	return out, nil
}

func (s *pgStore) DeleteSchedule(ctx context.Context, name string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM relay_schedules WHERE name = $1`, name)
	if err != nil {
		return false, fmt.Errorf("relay: delete schedule %q: %w", name, err)
	}
	return tag.RowsAffected() > 0, nil
}

func (s *pgStore) ListSchedules(ctx context.Context) ([]Schedule, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+scheduleColumns+` FROM relay_schedules ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("relay: list schedules: %w", err)
	}
	defer rows.Close()
	var out []Schedule
	for rows.Next() {
		sched, err := scanSchedule(rows)
		if err != nil {
			return nil, fmt.Errorf("relay: list schedules: %w", err)
		}
		out = append(out, sched)
	}
	return out, rows.Err()
}

func (s *pgStore) GetSchedule(ctx context.Context, name string) (Schedule, bool, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT `+scheduleColumns+` FROM relay_schedules WHERE name = $1`, name)
	sched, err := scanSchedule(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Schedule{}, false, nil
		}
		return Schedule{}, false, fmt.Errorf("relay: get schedule %q: %w", name, err)
	}
	return sched, true, nil
}

// RecordScheduleFire advances a schedule's last/next fire after a fire.
func (s *pgStore) RecordScheduleFire(ctx context.Context, name string, firedAt, nextFire time.Time) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE relay_schedules SET last_fired_at = $2, next_fire_at = $3, updated_at = $2
		WHERE name = $1`, name, firedAt, nextFire)
	if err != nil {
		return fmt.Errorf("relay: record fire %q: %w", name, err)
	}
	return nil
}

// Prune drops terminal job history older than the horizon. Live rows
// (queued/claimed/backing_off) are never pruned.
func (s *pgStore) Prune(ctx context.Context, before time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM relay_jobs
		WHERE status IN ('done', 'dead', 'cancelled') AND updated_at < $1`, before)
	if err != nil {
		return 0, fmt.Errorf("relay: prune: %w", err)
	}
	return tag.RowsAffected(), nil
}
