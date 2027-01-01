package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

type alertRow struct {
	id, recipient, scope, broadcastID, severity, title, body, source, resourceType, resourceID string
	createdAt                                                                                  time.Time
	dismissedAt                                                                                *time.Time
}

type alertFake struct {
	users     []string
	rows      []alertRow
	events    []string
	now       time.Time
	lastQuery string
}

func (f *alertFake) clock() time.Time {
	if !f.now.IsZero() {
		return f.now
	}
	return time.Now().UTC()
}

func (f *alertFake) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	f.lastQuery = sql
	switch {
	case strings.Contains(sql, "FROM users"):
		rows := make([][]any, 0, len(f.users))
		for _, id := range f.users {
			rows = append(rows, []any{id})
		}
		return &alertRows{data: rows}, nil
	case strings.Contains(sql, "FROM notifications"):
		rows := make([][]any, 0)
		for _, r := range f.rows {
			if r.source == "system" && r.resourceType == "backups" && r.severity == "error" &&
				r.dismissedAt == nil {
				rows = append(rows, []any{r.id, r.recipient})
			}
		}
		return &alertRows{data: rows}, nil
	}
	return nil, errors.New("unhandled query: " + sql)
}

func (f *alertFake) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	return fakeRow{scan: func(dst ...any) error {
		switch {
		case strings.Contains(sql, "SELECT max(created_at)"):
			severity := args[2].(string)
			var latest time.Time
			found := false
			for _, r := range f.rows {
				if r.source == "system" && r.resourceType == "backups" && r.severity == severity {
					if !found || r.createdAt.After(latest) {
						latest = r.createdAt
						found = true
					}
				}
			}
			if !found {
				return scanNullTime(dst[0])
			}
			return scanTime(dst[0], latest)
		case strings.Contains(sql, "ORDER BY") && strings.Contains(sql, "LIMIT 1"):
			severity := ""
			if len(args) >= 3 {
				severity = args[2].(string)
			}
			var latest time.Time
			found := false
			for _, r := range f.rows {
				if r.source == "system" && r.resourceType == "backups" && r.severity == severity {
					if !found || r.createdAt.After(latest) {
						latest = r.createdAt
						found = true
					}
				}
			}
			if !found {
				return pgx.ErrNoRows
			}
			return scanTime(dst[0], latest)
		case strings.Contains(sql, "INSERT INTO notifications"):
			row := alertRow{
				id:           uuid.NewString(),
				recipient:    args[0].(string),
				scope:        "user",
				broadcastID:  args[1].(string),
				severity:     args[2].(string),
				title:        args[3].(string),
				body:         args[4].(string),
				source:       args[5].(string),
				resourceType: args[6].(string),
				createdAt:    f.clock(),
			}
			f.rows = append(f.rows, row)
			*dst[0].(*string) = row.id
			return nil
		}
		return errors.New("unhandled queryrow: " + sql)
	}}
}

func scanTime(dst any, t time.Time) error {
	switch d := dst.(type) {
	case **time.Time:
		tmp := t
		*d = &tmp
	case *pgtype.Timestamptz:
		d.Time = t
		d.Valid = true
	case *time.Time:
		*d = t
	default:
		return errors.New("unhandled destination type")
	}
	return nil
}

func scanNullTime(dst any) error {
	switch d := dst.(type) {
	case **time.Time:
		*d = nil
		return nil
	case *pgtype.Timestamptz:
		d.Valid = false
		d.Time = time.Time{}
		return nil
	case *time.Time:
		return errors.New("cannot scan NULL into *time.Time")
	default:
		return errors.New("unhandled destination type")
	}
}

func (f *alertFake) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "select pg_notify") {
		var ev struct {
			EventType string `json:"event_type"`
		}
		if err := json.Unmarshal([]byte(args[1].(string)), &ev); err == nil {
			f.events = append(f.events, ev.EventType)
		}
		return pgconn.NewCommandTag("SELECT 1"), nil
	}
	if strings.Contains(sql, "UPDATE notifications SET dismissed_at") {
		id := args[0].(string)
		for i := range f.rows {
			if f.rows[i].id == id && f.rows[i].dismissedAt == nil {
				now := time.Now().UTC()
				f.rows[i].dismissedAt = &now
			}
		}
		return pgconn.NewCommandTag("UPDATE 1"), nil
	}
	return pgconn.CommandTag{}, errors.New("unhandled exec: " + sql)
}

type alertRows struct {
	data [][]any
	idx  int
}

func (r *alertRows) Close()                                       {}
func (r *alertRows) Err() error                                   { return nil }
func (r *alertRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *alertRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *alertRows) Next() bool {
	if r.idx >= len(r.data) {
		return false
	}
	r.idx++
	return true
}
func (r *alertRows) Scan(dst ...any) error {
	row := r.data[r.idx-1]
	for i, v := range row {
		switch d := dst[i].(type) {
		case *string:
			*d = v.(string)
		case *time.Time:
			*d = v.(time.Time)
		}
	}
	return nil
}
func (r *alertRows) Values() ([]any, error) { return r.data[r.idx-1], nil }
func (r *alertRows) RawValues() [][]byte    { return nil }
func (r *alertRows) Conn() *pgx.Conn        { panic("unimplemented") }

func writeState(t *testing.T, dir, body string) string {
	t.Helper()
	p := filepath.Join(dir, "state.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func newAlerter(f *alertFake, state string, now time.Time) *backupAlerter {
	f.now = now
	return &backupAlerter{db: f, stateFile: state, log: slog.New(slog.NewTextHandler(os.Stderr, nil)), now: func() time.Time { return now }}
}

func TestBackupAlert_OneNoticePerOutage(t *testing.T) {
	now := time.Date(2026, 6, 20, 14, 30, 0, 0, time.UTC)
	state := writeState(t, t.TempDir(), `{"lastBackupAt":{"5min":"2026-06-20T14:00:00Z"}}`)
	f := &alertFake{users: []string{"u1", "u2"}}
	a := newAlerter(f, state, now)
	a.check(context.Background())
	a.check(context.Background())
	if len(f.rows) != 2 {
		t.Fatalf("rows = %d, want 2 (one per admin)", len(f.rows))
	}
	for _, r := range f.rows {
		if r.severity != "error" || r.title != "Backups have stopped" || r.source != "system" ||
			r.resourceType != "backups" || r.scope != "user" || r.resourceID != "" || r.broadcastID == "" {
			t.Fatalf("bad error row: %+v", r)
		}
		if r.body != "The newest backup is over 15 minutes old. The last good backup was taken on 2026-06-20 14:00 UTC. New data is not being backed up." {
			t.Fatalf("body = %q", r.body)
		}
	}
	if f.rows[0].broadcastID != f.rows[1].broadcastID {
		t.Fatal("copies do not share broadcast_id")
	}
	// A restart (new alerter, same rows) writes nothing.
	a2 := newAlerter(f, state, now)
	a2.check(context.Background())
	if len(f.rows) != 2 {
		t.Fatalf("restart wrote more rows: %d", len(f.rows))
	}
	// Dismissing a copy does not bring it back.
	f.rows[0].dismissedAt = &now
	a.check(context.Background())
	if len(f.rows) != 2 {
		t.Fatalf("dismissal re-alerted: %d rows", len(f.rows))
	}
}

func TestBackupAlert_RecipientsAreEnabledHumanSystemAdmins(t *testing.T) {
	// Recipients are selected by SQL, so the query itself must carry
	// the human / enabled / root-group / system_admin conditions.
	f := &alertFake{users: []string{"u-admin"}}
	ids, err := (&backupAlerter{db: f, log: slog.Default()}).recipients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != "u-admin" {
		t.Fatalf("ids = %v", ids)
	}
	for _, want := range []string{"g.path = 'system'", "gr.name", "u.kind = 'human'", "u.disabled = false"} {
		if !strings.Contains(f.lastQuery, want) {
			t.Fatalf("recipient query missing %q:\n%s", want, f.lastQuery)
		}
	}
}

func TestBackupAlert_RecoveryRetiresTheNotice(t *testing.T) {
	now := time.Date(2026, 6, 20, 14, 30, 0, 0, time.UTC)
	dir := t.TempDir()
	stale := writeState(t, dir, `{"lastBackupAt":{"5min":"2026-06-20T14:00:00Z"}}`)
	f := &alertFake{users: []string{"u1", "u2"}}
	a := newAlerter(f, stale, now)
	a.check(context.Background())
	if len(f.rows) != 2 {
		t.Fatalf("want 2 error rows, got %d", len(f.rows))
	}
	// Fresh backup.
	state := writeState(t, dir, `{"lastBackupAt":{"5min":"2026-06-20T14:29:00Z"}}`)
	a.stateFile = state
	a.check(context.Background())
	for _, r := range f.rows {
		if r.severity == "error" && r.dismissedAt == nil {
			t.Fatal("open error row not dismissed")
		}
	}
	var successes []alertRow
	for _, r := range f.rows {
		if r.severity == "success" {
			successes = append(successes, r)
		}
	}
	if len(successes) != 2 {
		t.Fatalf("success rows = %d, want 2", len(successes))
	}
	for _, r := range successes {
		if r.title != "Backups are running again" ||
			r.body != "The newest backup is from 2026-06-20 14:29 UTC." {
			t.Fatalf("bad success row: %+v", r)
		}
	}
	// Further checks write nothing.
	before := len(f.rows)
	a.check(context.Background())
	if len(f.rows) != before {
		t.Fatal("further checks wrote rows")
	}
	// A second outage (a backup newer than the success notice) raises a new error.
	stale2 := writeState(t, dir, `{"lastBackupAt":{"5min":"2026-06-20T14:25:00Z"}}`)
	a.stateFile = stale2
	a.now = func() time.Time { return now.Add(time.Hour) }
	a.check(context.Background())
	if len(f.rows) != before+2 {
		t.Fatalf("second outage rows = %d, want %d", len(f.rows), before+2)
	}
}

func TestBackupAlert_NoStateFileIsSilent(t *testing.T) {
	f := &alertFake{users: []string{"u1"}}
	a := newAlerter(f, filepath.Join(t.TempDir(), "absent.json"), time.Now())
	a.check(context.Background())
	if len(f.rows) != 0 {
		t.Fatal("missing state file wrote rows")
	}
}

func TestBackupAlert_NeverSucceeded(t *testing.T) {
	now := time.Date(2026, 6, 20, 14, 30, 0, 0, time.UTC)
	state := writeState(t, t.TempDir(), `{"lastBackupAt":{}}`)
	f := &alertFake{users: []string{"u1"}}
	a := newAlerter(f, state, now)
	a.check(context.Background())
	if len(f.rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(f.rows))
	}
	if f.rows[0].body != "No backup has succeeded yet. New data is not being backed up." {
		t.Fatalf("body = %q", f.rows[0].body)
	}
	a.check(context.Background())
	if len(f.rows) != 1 {
		t.Fatal("never-succeeded alert repeated")
	}
}

func TestBackupAlert_FirstNoticeWithNoEarlierNotices(t *testing.T) {
	now := time.Date(2026, 6, 20, 14, 30, 0, 0, time.UTC)
	state := writeState(t, t.TempDir(), `{"lastBackupAt":{"5min":"2026-06-20T14:00:00Z"}}`)
	f := &alertFake{users: []string{"u1", "u2"}}
	a := newAlerter(f, state, now)
	a.check(context.Background())
	if len(f.rows) != 2 {
		t.Fatalf("rows = %d, want 2 (one per recipient)", len(f.rows))
	}
	for _, r := range f.rows {
		if r.severity != "error" {
			t.Fatalf("bad row: %+v", r)
		}
	}
}
func TestBackupAlert_PublishesInsertedAndUpdated(t *testing.T) {
	now := time.Date(2026, 6, 20, 14, 30, 0, 0, time.UTC)
	dir := t.TempDir()
	stale := writeState(t, dir, `{"lastBackupAt":{"5min":"2026-06-20T14:00:00Z"}}`)
	f := &alertFake{users: []string{"u1"}}
	a := newAlerter(f, stale, now)
	a.check(context.Background())
	fresh := writeState(t, dir, `{"lastBackupAt":{"5min":"2026-06-20T14:29:00Z"}}`)
	a.stateFile = fresh
	a.check(context.Background())
	var inserted, updated bool
	for _, e := range f.events {
		switch e {
		case "notifications.inserted":
			inserted = true
		case "notifications.updated":
			updated = true
		}
	}
	if !inserted || !updated {
		t.Fatalf("events = %v, want inserted and updated", f.events)
	}
}

func TestBackupAlert_ReasonDiffersByCause(t *testing.T) {
	now := time.Date(2026, 6, 20, 14, 30, 0, 0, time.UTC)
	// Stopped change log: wal 16 minutes old, daily dump one minute old.
	walState := writeState(t, t.TempDir(), `{"lastBackupAt":{"wal":"2026-06-20T14:14:00Z","daily":"2026-06-20T14:29:00Z"}}`)
	f := &alertFake{users: []string{"u1"}}
	a := newAlerter(f, walState, now)
	a.check(context.Background())
	a.check(context.Background()) // one outage, one notice
	if len(f.rows) != 1 {
		t.Fatalf("wal outage rows = %d, want 1", len(f.rows))
	}
	if !strings.Contains(f.rows[0].body, "The change log has not been archived for over 15 minutes.") {
		t.Fatalf("wal notice body = %q", f.rows[0].body)
	}
	// Old base backup: wal fresh, base 49 hours old.
	baseState := writeState(t, t.TempDir(), `{"lastBackupAt":{"wal":"2026-06-20T14:29:00Z","base":"2026-06-18T13:30:00Z"}}`)
	f2 := &alertFake{users: []string{"u1"}}
	a2 := newAlerter(f2, baseState, now)
	a2.check(context.Background())
	a2.check(context.Background())
	if len(f2.rows) != 1 {
		t.Fatalf("base outage rows = %d, want 1", len(f2.rows))
	}
	if !strings.Contains(f2.rows[0].body, "The newest full or incremental backup is over 48 hours old.") {
		t.Fatalf("base notice body = %q", f2.rows[0].body)
	}
	if f.rows[0].body == f2.rows[0].body {
		t.Fatal("wal and base notices have the same body")
	}
}

// TestBackupAlert_StandInCopiesAreNotARecovery: on 2027-01-01 the change log
// was stopped for 18 hours, and every full copy that stood in for it wrote a
// "running again" notice and a new "stopped" one after it, 15 minutes apart.
func TestBackupAlert_StandInCopiesAreNotARecovery(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2027, 1, 1, 6, 0, 0, 0, time.UTC)
	f := &alertFake{users: []string{uuid.NewString()}}
	titles := func() []string {
		var out []string
		for _, r := range f.rows {
			out = append(out, r.title)
		}
		return out
	}
	check := func(now, wal time.Time) {
		f.now = now
		hourly := now.Truncate(time.Hour).Format(time.RFC3339)
		state := writeState(t, dir, `{"lastBackupAt":{"wal":"`+wal.Format(time.RFC3339)+`","hourly":"`+hourly+`"}}`)
		newAlerter(f, state, now).check(context.Background())
	}
	for m := 0; m < 18*60; m++ {
		check(start.Add(time.Duration(m)*time.Minute), start)
	}
	if got := titles(); len(got) != 1 || got[0] != backupErrorTitle {
		t.Fatalf("notices during the outage = %q, want one that it stopped", got)
	}
	if body := f.rows[0].body; !strings.Contains(body, "change log") || !strings.Contains(body, "every hour") {
		t.Errorf("body = %q, want the change log and the hourly copies named", body)
	}
	back := start.Add(18 * time.Hour)
	check(back, back)
	check(back.Add(time.Minute), back)
	if got := titles(); len(got) != 2 || got[1] != backupSuccessTitle {
		t.Fatalf("notices after it came back = %q, want one more, that it runs", got)
	}
	// A second outage is told again.
	check(back.Add(time.Hour), back)
	if got := titles(); len(got) != 3 || got[2] != backupErrorTitle {
		t.Errorf("notices at the second outage = %q, want a new one", got)
	}
}
