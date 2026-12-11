package marks

// Postgres marks Store: the production backend. Same predicates as the
// memory store; concurrent claims serialize on the key's unique
// constraint. Self-migrating (relay precedent:
// plugins/relay/store_pg.go): no core schema change ships.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var marksMigrations = []struct {
	version int
	sql     string
}{
	{1, `
CREATE TABLE IF NOT EXISTS plugin_marks_schema_versions (
    version    INTEGER PRIMARY KEY,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS plugin_marks (
    plugin      TEXT NOT NULL,
    ticket_id   UUID NOT NULL,
    state       TEXT NOT NULL,
    generation  INTEGER NOT NULL DEFAULT 0,
    status      TEXT NOT NULL DEFAULT 'claimed',
    attempts    INTEGER NOT NULL DEFAULT 0,
    owner       TEXT NOT NULL DEFAULT '',
    last_error  TEXT NOT NULL DEFAULT '',
    next_run_at TIMESTAMPTZ NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (plugin, ticket_id, state, generation)
);

CREATE INDEX IF NOT EXISTS plugin_marks_open_idx
    ON plugin_marks (ticket_id, state) WHERE status IN ('claimed', 'backing_off');
`},
	{2, `
DROP INDEX IF EXISTS plugin_marks_open_idx;

CREATE INDEX IF NOT EXISTS plugin_marks_open_idx
    ON plugin_marks (ticket_id, state) WHERE status IN ('claimed', 'backing_off', 'deferred');
`},
}

// PGStore is a marks.Store over a plugin-owned postgres database (the
// plugin's own DATABASE_URL, not omni's — same split as relay).
type PGStore struct {
	pool *pgxpool.Pool
}

// OpenPGStore connects, migrates, and returns a ready store.
func OpenPGStore(ctx context.Context, databaseURL string) (*PGStore, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("marks: pool: %w", err)
	}
	s := &PGStore{pool: pool}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

func (s *PGStore) Close() { s.pool.Close() }

func (s *PGStore) migrate(ctx context.Context) error {
	var applied int
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM plugin_marks_schema_versions`).Scan(&applied)
	if err != nil {
		// Versions table itself missing: run migration 1's bootstrap half.
		applied = 0
	}
	for _, m := range marksMigrations {
		if m.version <= applied {
			continue
		}
		if _, err := s.pool.Exec(ctx, m.sql); err != nil {
			return fmt.Errorf("marks: migrate v%d: %w", m.version, err)
		}
		if _, err := s.pool.Exec(ctx, `INSERT INTO plugin_marks_schema_versions(version) VALUES ($1) ON CONFLICT DO NOTHING`, m.version); err != nil {
			return fmt.Errorf("marks: record v%d: %w", m.version, err)
		}
	}
	return nil
}

type pgRow struct {
	generation int
	status     string
	attempts   int
	owner      string
	nextRun    *time.Time
	updated    time.Time
}

func (s *PGStore) latest(ctx context.Context, plugin, ticket, state string) (pgRow, bool, error) {
	var r pgRow
	err := s.pool.QueryRow(ctx, `SELECT generation, status, attempts, owner, next_run_at, updated_at
		FROM plugin_marks WHERE plugin=$1 AND ticket_id=$2 AND state=$3
		ORDER BY generation DESC LIMIT 1`, plugin, ticket, state).Scan(
		&r.generation, &r.status, &r.attempts, &r.owner, &r.nextRun, &r.updated)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return pgRow{}, false, nil
		}
		return pgRow{}, false, fmt.Errorf("marks: latest: %w", err)
	}
	return r, true, nil
}

func freshRow(r pgRow, threshold, now time.Time) bool {
	switch r.status {
	case StatusClaimed:
		return r.updated.After(threshold)
	case StatusBackingOff, StatusDeferred:
		return r.nextRun != nil && r.nextRun.After(now)
	default:
		return false
	}
}

func isUniqueViolation(err error) bool {
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return pgErr.SQLState() == "23505"
	}
	return false
}

func (s *PGStore) Claim(ctx context.Context, plugin, ticket, state, owner string, lease time.Duration) (Claim, bool, error) {
	if plugin == "" || ticket == "" || state == "" {
		return Claim{}, false, fmt.Errorf("marks: claim needs plugin, ticket and state")
	}
	if lease <= 0 {
		return Claim{}, false, fmt.Errorf("marks: lease must be positive")
	}
	now := time.Now().UTC()
	r, ok, err := s.latest(ctx, plugin, ticket, state)
	if err != nil {
		return Claim{}, false, err
	}
	gen := 0
	if ok {
		switch r.status {
		case StatusDone:
			// Completed lineage: the ticket moved on; seeing it back
			// in-state means genuinely new work — next generation.
			gen = r.generation + 1
		case StatusDead:
			// Exhausted lineage parks until Reset on observed exit.
			// Auto-advancing would retry forever across generations.
			return Claim{}, false, nil
		default:
			if freshRow(r, now.Add(-lease), now) {
				return Claim{}, false, nil
			}
			// Adopt the expired generation: compare-and-swap on the
			// exact row so exactly one adopter wins.
			res, err := s.pool.Exec(ctx, `UPDATE plugin_marks
				SET status='claimed', owner=$1, updated_at=now()
				WHERE plugin=$2 AND ticket_id=$3 AND state=$4 AND generation=$5
				AND status=$6 AND updated_at=$7`,
				owner, plugin, ticket, state, r.generation, r.status, r.updated)
			if err != nil {
				return Claim{}, false, fmt.Errorf("marks: adopt: %w", err)
			}
			if res.RowsAffected() == 1 {
				return Claim{Key: Key{plugin, ticket, state, r.generation}, Attempt: r.attempts}, true, nil
			}
			return Claim{}, false, nil
		}
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO plugin_marks(plugin, ticket_id, state, generation, status, owner, updated_at)
		VALUES ($1,$2,$3,$4,'claimed',$5,now())`, plugin, ticket, state, gen, owner)
	if err != nil {
		if isUniqueViolation(err) {
			// Lost the insert race: the winner holds an open claim.
			return Claim{}, false, nil
		}
		return Claim{}, false, fmt.Errorf("marks: insert: %w", err)
	}
	return Claim{Key: Key{plugin, ticket, state, gen}}, true, nil
}

func (s *PGStore) OpenClaim(ctx context.Context, ticket, state string, lease time.Duration) (OpenClaimInfo, bool, error) {
	now := time.Now().UTC()
	var plugin, status, owner string
	var gen, attempts int
	var nextRun *time.Time
	var updated time.Time
	err := s.pool.QueryRow(ctx, `SELECT plugin, generation, status, attempts, owner, next_run_at, updated_at
		FROM plugin_marks WHERE ticket_id=$1 AND state=$2 AND status IN ('claimed','backing_off','deferred')
		ORDER BY updated_at DESC LIMIT 1`, ticket, state).Scan(
		&plugin, &gen, &status, &attempts, &owner, &nextRun, &updated)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return OpenClaimInfo{}, false, nil
		}
		return OpenClaimInfo{}, false, fmt.Errorf("marks: open claim: %w", err)
	}
	fresh := status == StatusClaimed && updated.After(now.Add(-lease)) ||
		status == StatusBackingOff && nextRun != nil && nextRun.After(now) ||
		status == StatusDeferred && nextRun != nil && nextRun.After(now)
	if !fresh {
		return OpenClaimInfo{}, false, nil
	}
	return OpenClaimInfo{
		Claim:    Claim{Key: Key{plugin, ticket, state, gen}, Attempt: attempts},
		Owner:    owner,
		Updated:  updated,
		Deferred: status == StatusDeferred,
	}, true, nil
}

func (s *PGStore) Renew(ctx context.Context, c Claim) (bool, error) {
	res, err := s.pool.Exec(ctx, `UPDATE plugin_marks SET updated_at=now()
		WHERE plugin=$1 AND ticket_id=$2 AND state=$3 AND generation=$4 AND status='claimed'`,
		c.Key.Plugin, c.Key.Ticket, c.Key.State, c.Key.Generation)
	if err != nil {
		return false, fmt.Errorf("marks: renew: %w", err)
	}
	return res.RowsAffected() == 1, nil
}

func (s *PGStore) Defer(ctx context.Context, c Claim, until time.Time, reason string) error {
	if len(reason) > 500 {
		reason = reason[:500]
	}
	_, err := s.pool.Exec(ctx, `UPDATE plugin_marks
		SET status='deferred', next_run_at=$1, last_error=$2, updated_at=now()
		WHERE plugin=$3 AND ticket_id=$4 AND state=$5 AND generation=$6
		AND status NOT IN ('done','dead')`,
		until, reason, c.Key.Plugin, c.Key.Ticket, c.Key.State, c.Key.Generation)
	return err
}

func (s *PGStore) Complete(ctx context.Context, c Claim) error {
	_, err := s.pool.Exec(ctx, `UPDATE plugin_marks SET status='done', updated_at=now()
		WHERE plugin=$1 AND ticket_id=$2 AND state=$3 AND generation=$4 AND status NOT IN ('done','dead')`,
		c.Key.Plugin, c.Key.Ticket, c.Key.State, c.Key.Generation)
	return err
}

func (s *PGStore) Fail(ctx context.Context, c Claim, maxAttempts int, problem error) (bool, error) {
	msg := ""
	if problem != nil {
		msg = problem.Error()
		if len(msg) > 500 {
			msg = msg[:500]
		}
	}
	if maxAttempts > 0 {
		var attempts int
		err := s.pool.QueryRow(ctx, `UPDATE plugin_marks SET attempts=attempts+1, last_error=$1, updated_at=now()
			WHERE plugin=$2 AND ticket_id=$3 AND state=$4 AND generation=$5
			AND status NOT IN ('done','dead') RETURNING attempts`,
			msg, c.Key.Plugin, c.Key.Ticket, c.Key.State, c.Key.Generation).Scan(&attempts)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return true, nil
			}
			return false, fmt.Errorf("marks: fail: %w", err)
		}
		if attempts >= maxAttempts {
			_, err = s.pool.Exec(ctx, `UPDATE plugin_marks SET status='dead', updated_at=now()
				WHERE plugin=$1 AND ticket_id=$2 AND state=$3 AND generation=$4`,
				c.Key.Plugin, c.Key.Ticket, c.Key.State, c.Key.Generation)
			return true, err
		}
		next := time.Now().UTC().Add(ComputeBackoff(attempts))
		_, err = s.pool.Exec(ctx, `UPDATE plugin_marks SET status='backing_off', next_run_at=$1, updated_at=now()
			WHERE plugin=$2 AND ticket_id=$3 AND state=$4 AND generation=$5`,
			next, c.Key.Plugin, c.Key.Ticket, c.Key.State, c.Key.Generation)
		return false, err
	}
	_, err := s.pool.Exec(ctx, `UPDATE plugin_marks SET attempts=attempts+1, last_error=$1,
		status='backing_off', next_run_at=$2, updated_at=now()
		WHERE plugin=$3 AND ticket_id=$4 AND state=$5 AND generation=$6
		AND status NOT IN ('done','dead')`,
		msg, time.Now().UTC().Add(ComputeBackoff(1)),
		c.Key.Plugin, c.Key.Ticket, c.Key.State, c.Key.Generation)
	return false, err
}

func (s *PGStore) Prune(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.pool.Exec(ctx, `DELETE FROM plugin_marks
		WHERE status IN ('done','dead') AND updated_at < $1`, before)
	if err != nil {
		return 0, fmt.Errorf("marks: prune: %w", err)
	}
	return res.RowsAffected(), nil
}

// Reset drops all lineage for (plugin, ticket, state): exits abandon
// lineages, so dead rows never veto genuinely new work on re-entry.
func (s *PGStore) Reset(ctx context.Context, plugin, ticket, state string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM plugin_marks
		WHERE plugin=$1 AND ticket_id=$2 AND state=$3`, plugin, ticket, state)
	return err
}
