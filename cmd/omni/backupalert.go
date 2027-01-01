package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/eventbus"
)

const (
	backupAlertInterval = time.Minute
	backupAlertFirst    = 5 * time.Minute

	backupAlertSource       = "system"
	backupAlertResourceType = "backups"

	backupErrorTitle    = "Backups have stopped"
	backupSuccessTitle  = "Backups are running again"
	backupErrorBodyNone = "No backup has succeeded yet. New data is not being backed up."
)

type backupAlertDB interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

type backupAlerter struct {
	db        backupAlertDB
	stateFile string
	log       *slog.Logger
	now       func() time.Time
}

func newBackupAlerter(pool *pgxpool.Pool, stateFile string, log *slog.Logger) *backupAlerter {
	if stateFile == "" {
		stateFile = defaultBackupStateFile
	}
	if log == nil {
		log = slog.Default()
	}
	return &backupAlerter{db: pool, stateFile: stateFile, log: log, now: time.Now}
}

func (a *backupAlerter) Run(ctx context.Context) {
	timer := time.NewTimer(backupAlertFirst)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		a.check(ctx)
		timer.Reset(backupAlertInterval)
	}
}

func (a *backupAlerter) check(ctx context.Context) {
	if _, err := os.Stat(a.stateFile); errors.Is(err, os.ErrNotExist) {
		return
	} else if err != nil {
		a.log.Warn("backup alert: state file stat", "err", err)
		return
	}
	result, err := evaluateBackupResult(a.stateFile, a.now())
	if err != nil {
		a.log.Warn("backup alert: evaluate", "err", err)
	}
	if result.stale {
		if result.ok || err != nil {
			// ok means we know the last success; err means we cannot tell
			// (unreadable file) and there is nothing fresher to quote.
			a.alertStale(ctx, result, err != nil)
		} else {
			a.alertStale(ctx, backupResult{}, false)
		}
		return
	}
	a.alertFresh(ctx, result.newest)
}

func (a *backupAlerter) recipients(ctx context.Context) ([]string, error) {
	rows, err := a.db.Query(ctx, `
		SELECT DISTINCT u.id::text
		FROM users u
		JOIN memberships m ON m.user_id = u.id
		JOIN grouproles gr ON gr.id = m.group_role_id
		JOIN groups g ON g.id = m.group_id
		WHERE g.path = 'system'::ltree AND gr.name = $1
		  AND u.kind = 'human' AND u.disabled = false
		ORDER BY u.id::text`, rootAdminRole)
	if err != nil {
		return nil, fmt.Errorf("recipients: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("recipients: scan: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("recipients: %w", err)
	}
	return ids, nil
}

func (a *backupAlerter) latestNotice(ctx context.Context, severity string) (time.Time, bool, error) {
	var ts *time.Time
	err := a.db.QueryRow(ctx, `
		SELECT max(created_at) FROM notifications
		WHERE source = $1 AND resource_type = $2 AND severity = $3`,
		backupAlertSource, backupAlertResourceType, severity).Scan(&ts)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, fmt.Errorf("latest %s notice: %w", severity, err)
	}
	if ts == nil {
		return time.Time{}, false, nil
	}
	return *ts, true, nil
}

// alertStale writes one notice per outage. A backup newer than the last notice
// means a new outage only when it is of the kind the decision went by
// (backupResult.judged): the hourly copies taken during an outage are not.
func (a *backupAlerter) alertStale(ctx context.Context, res backupResult, unreadable bool) {
	newest, known, reason := res.newest, res.ok, res.reason
	var lastErr time.Time
	var hasErr bool
	if t, found, err := a.latestNotice(ctx, "error"); err != nil {
		a.log.Warn("backup alert: lookup error notice", "err", err)
		return
	} else if found {
		lastErr, hasErr = t, true
	}
	if hasErr && (!known || lastErr.After(res.judged)) {
		// This outage already has its notice unless a recovery
		// (a success notice) was written after it.
		if lastSuccess, hasSuccess, err := a.latestNotice(ctx, "success"); err != nil {
			a.log.Warn("backup alert: lookup success notice", "err", err)
			return
		} else if !hasSuccess || lastErr.After(lastSuccess) {
			return
		}
	}
	ids, err := a.recipients(ctx)
	if err != nil {
		a.log.Warn("backup alert: recipients", "err", err)
		return
	}
	if len(ids) == 0 {
		return
	}
	title := backupErrorTitle
	body := backupErrorBodyNone
	if res.standIn {
		body = fmt.Sprintf("%s A full copy is taken every hour until it is; the last one is from %s UTC.",
			reason, newest.UTC().Format("2006-01-02 15:04"))
	} else if reason != "" {
		// Same sentence the health route reports, so the notice and
		// the route tell the same story (a stopped change log vs. an
		// old base backup vs. a missing dump).
		body = fmt.Sprintf("%s The last good backup was taken on %s UTC. New data is not being backed up.",
			reason, newest.UTC().Format("2006-01-02 15:04"))
	} else if known && !unreadable {
		body = fmt.Sprintf("The last good backup was taken on %s UTC. New data is not being backed up.",
			newest.UTC().Format("2006-01-02 15:04"))
	}
	a.writeNotice(ctx, ids, "error", title, body)
}

func (a *backupAlerter) alertFresh(ctx context.Context, newest time.Time) {
	lastErr, hasErr, err := a.latestNotice(ctx, "error")
	if err != nil {
		a.log.Warn("backup alert: lookup error notice", "err", err)
		return
	}
	if !hasErr {
		return
	}
	lastSuccess, hasSuccess, err := a.latestNotice(ctx, "success")
	if err != nil {
		a.log.Warn("backup alert: lookup success notice", "err", err)
		return
	}
	if hasSuccess && !lastErr.After(lastSuccess) {
		return
	}
	if err := a.dismissOpenErrors(ctx); err != nil {
		a.log.Warn("backup alert: dismiss error notices", "err", err)
		return
	}
	ids, err := a.recipients(ctx)
	if err != nil {
		a.log.Warn("backup alert: recipients", "err", err)
		return
	}
	if len(ids) == 0 {
		return
	}
	body := fmt.Sprintf("The newest backup is from %s UTC.", newest.UTC().Format("2006-01-02 15:04"))
	a.writeNotice(ctx, ids, "success", backupSuccessTitle, body)
}

func (a *backupAlerter) dismissOpenErrors(ctx context.Context) error {
	rows, err := a.db.Query(ctx, `
		SELECT id::text, recipient_id::text FROM notifications
		WHERE source = $1 AND resource_type = $2 AND severity = 'error'
		  AND dismissed_at IS NULL`,
		backupAlertSource, backupAlertResourceType)
	if err != nil {
		return fmt.Errorf("dismiss: %w", err)
	}
	type row struct{ id, recipient string }
	var found []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.recipient); err != nil {
			rows.Close()
			return fmt.Errorf("dismiss: scan: %w", err)
		}
		found = append(found, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("dismiss: %w", err)
	}
	rows.Close()
	for _, r := range found {
		if _, err := a.db.Exec(ctx, `
			UPDATE notifications SET dismissed_at = now() WHERE id = $1::uuid AND dismissed_at IS NULL`, r.id); err != nil {
			return fmt.Errorf("dismiss %s: %w", r.id, err)
		}
		a.publish(ctx, "updated", r.id, r.recipient)
	}
	return nil
}

func (a *backupAlerter) writeNotice(ctx context.Context, ids []string, severity, title, body string) {
	broadcastID := uuid.NewString()
	for _, id := range ids {
		var rowID string
		err := a.db.QueryRow(ctx, `
			INSERT INTO notifications
			  (recipient_id, scope, broadcast_id, severity, title, body,
			   source, resource_type)
			VALUES ($1::uuid, 'user', $2::uuid, $3, $4, $5, $6, $7)
			RETURNING id::text`,
			id, broadcastID, severity, title, body,
			backupAlertSource, backupAlertResourceType).Scan(&rowID)
		if err != nil {
			a.log.Warn("backup alert: insert notice", "recipient", id, "err", err)
			continue
		}
		a.publish(ctx, "inserted", rowID, id)
	}
}

func (a *backupAlerter) publish(ctx context.Context, action, id, recipient string) {
	if err := eventbus.Notify(ctx, a.db, eventbus.Event{
		EventType:    "notifications." + action,
		ResourceType: "notifications",
		ResourceID:   id,
		OwnerID:      recipient,
	}); err != nil {
		a.log.Warn("backup alert: publish event", "action", action, "err", err)
	}
}
