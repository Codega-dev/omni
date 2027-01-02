package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni/plugin"
)

// fakeSchedules is WikiSchedules in memory.
type fakeSchedules struct {
	mu      sync.Mutex
	rows    []scheduleRow
	missing bool
}

func (f *fakeSchedules) All(context.Context) ([]scheduleRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.missing {
		return nil, errSchedulesUnavailable
	}
	return slices.Clone(f.rows), nil
}

func (f *fakeSchedules) Of(ctx context.Context, draft string) (*scheduleRow, error) {
	rows, err := f.All(ctx)
	for i := range rows {
		if rows[i].Draft == draft {
			return &rows[i], nil
		}
	}
	return nil, err
}

func (f *fakeSchedules) Put(_ context.Context, row scheduleRow) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.rows {
		if f.rows[i].ID == row.ID {
			f.rows[i] = row
			return nil
		}
		if f.rows[i].Draft == row.Draft {
			return errors.New("unique violation on WikiSchedules")
		}
	}
	row.ID = newUUID()
	f.rows = append(f.rows, row)
	return nil
}

func (f *fakeSchedules) Drop(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows = slices.DeleteFunc(f.rows, func(r scheduleRow) bool { return r.ID == id })
	return nil
}

// fakeGrants answers mayPublish: by user id, true for everybody else.
type fakeGrants struct {
	no   map[string]bool
	down bool
}

func (f *fakeGrants) Execute(_ context.Context, query string, vars map[string]any) (json.RawMessage, error) {
	if f.down {
		return nil, errors.New("server 503")
	}
	if vars == nil {
		return answerWhoMay(query, func(id, _, _ string) bool { return !f.no[id] })
	}
	id, _ := vars["user"].(string)
	return json.Marshal(map[string]bool{"publish": !f.no[id]})
}

// scheduleRig is a gitRig with scheduled publishes and a clock the test moves.
type scheduleRig struct {
	*gitRig
	rows   *fakeSchedules
	grants *fakeGrants
	now    time.Time
}

func newScheduleRig(t *testing.T, files map[string]string) *scheduleRig {
	t.Helper()
	r := &scheduleRig{gitRig: newGitRig(t, files), rows: &fakeSchedules{}, grants: &fakeGrants{no: map[string]bool{}},
		now: time.Date(2027, 1, 4, 8, 0, 0, 0, time.UTC)}
	r.s.schedules, r.s.graph, r.s.now = r.rows, r.grants, func() time.Time { return r.now }
	return r
}

// schedule has Cam schedule the draft for an hour from now.
func (r *scheduleRig) schedule(t *testing.T) {
	t.Helper()
	var out struct {
		Status   string
		Schedule *scheduleOut
	}
	req := map[string]any{"draft": "sop", "publish_at": r.now.Add(time.Hour), "message": "On Monday"}
	if err := call(as(cam), r.s.draftSchedule, req, &out); err != nil || out.Status != statusScheduled || out.Schedule == nil {
		t.Fatalf("schedule = %+v, %v", out, err)
	}
}

// tend moves the clock and looks after the schedules once.
func (r *scheduleRig) tend(t *testing.T, later time.Duration) {
	t.Helper()
	r.now = r.now.Add(later)
	if err := r.s.tendSchedules(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// shown is the draft's schedule as its details answer it, and its last comment.
func (r *scheduleRig) shown(t *testing.T) (*scheduleOut, string) {
	t.Helper()
	var out draftDetailsOut
	if err := call(as(cam), r.s.draftDetails, map[string]any{"draft": "sop"}, &out); err != nil {
		t.Fatal(err)
	}
	last := ""
	if n := len(out.Comments); n > 0 {
		last = out.Comments[n-1].Author + ": " + out.Comments[n-1].Text
	}
	return out.Schedule, last
}

// TestE2E_ScheduledPublish proves a scheduled draft is published once its time has
// come, not before, by the person who scheduled it.
func TestE2E_ScheduledPublish(t *testing.T) {
	t.Parallel()
	r := newScheduleRig(t, plainFiles())
	r.draft(t, map[string]string{"plan.md": with(plainFiles()["plan.md"], "One.", "One, later.")})
	main := r.main(t)
	r.schedule(t)
	if got, _ := r.shown(t); got == nil || got.State != scheduleWaiting || got.Message != "On Monday" || got.By != cam.Email || got.PublishAt != "2027-01-04T09:00:00Z" {
		t.Fatalf("shown = %+v", got)
	}
	r.tend(t, 59*time.Minute)
	if r.main(t) != main {
		t.Fatal("published early")
	}
	r.tend(t, time.Minute)
	if got := r.show("main", "plan.md"); !strings.Contains(got, "One, later.") {
		t.Fatalf("main has %q", got)
	}
	if by := r.run(t, r.origin, "log", "-1", "--format=%ae %s", "main"); by != cam.Email+" On Monday" {
		t.Errorf("the merge is %q", by)
	}
	if len(r.rows.rows) > 0 {
		t.Errorf("the row is left: %+v", r.rows.rows)
	}
}

// TestE2E_ScheduleRefused proves what a schedule refuses: a time out of bounds, a
// draft with errors, one that moved, no table, and nobody.
func TestE2E_ScheduleRefused(t *testing.T) {
	t.Parallel()
	r := newScheduleRig(t, plainFiles())
	r.draft(t, map[string]string{"plan.md": with(plainFiles()["plan.md"], "One.", "One, later.")})
	try := func(who plugin.Identity, req map[string]any) (publishOutcome, error) {
		var out publishOutcome
		req["draft"] = "sop"
		err := call(as(who), r.s.draftSchedule, req, &out)
		return out, err
	}
	for _, in := range []time.Duration{-time.Hour, 30 * time.Second, 91 * 24 * time.Hour} {
		if _, err := try(cam, map[string]any{"publish_at": r.now.Add(in)}); err == nil {
			t.Errorf("in %v was taken", in)
		}
	}
	soon := r.now.Add(time.Hour)
	if _, err := try(plugin.Identity{}, map[string]any{"publish_at": soon}); err == nil {
		t.Error("nobody scheduled it")
	}
	if out, err := try(cam, map[string]any{"publish_at": soon, "head": "0123"}); err != nil || out.Status != statusMoved {
		t.Errorf("another head = %+v, %v", out, err)
	}
	r.rows.missing = true
	if _, err := try(cam, map[string]any{"publish_at": soon}); !errors.Is(err, errSchedulesUnavailable) {
		t.Errorf("without the table: %v", err)
	}
	if got, _ := r.shown(t); got != nil {
		t.Errorf("without the table the details have %+v", got)
	}
	r.rows.missing = false
	// An error that reached the draft by git.
	r.gitDraft(t, map[string]string{"plan.md": "---\ntitle: Plan\n---\n\n[gone](nowhere.md)\n"})
	if out, err := try(cam, map[string]any{"publish_at": soon}); err != nil || out.Status != statusInvalid || len(out.NewErrors) == 0 {
		t.Errorf("with errors = %+v, %v", out, err)
	}
	if len(r.rows.rows) > 0 {
		t.Errorf("rows = %+v", r.rows.rows)
	}
}

// gitDraft commits files to the draft behind the wiki's back, as somebody at a
// terminal does.
func (g *gitRig) gitDraft(t *testing.T, files map[string]string) {
	t.Helper()
	var ops []backend.CommitOp
	for p, c := range files {
		ops = append(ops, backend.CommitOp{Op: backend.OpWrite, Path: p, Content: []byte(c)})
	}
	res, err := g.s.commit(as(cam), backend.CommitRequest{Worktree: "sop", Message: "By hand", Ops: ops})
	if err != nil || res.Status != backend.StatusCommitted {
		t.Fatalf("commit = %+v, %v", res, err)
	}
}

// TestE2E_ScheduleCancelled proves a change of the draft cancels its schedule,
// whichever way it was made, with a comment; that cancelling by hand works; and
// that a merge of published changes nobody had to decide on does neither.
func TestE2E_ScheduleCancelled(t *testing.T) {
	t.Parallel()
	r := newScheduleRig(t, plainFiles())
	plan := plainFiles()["plan.md"]
	r.draft(t, map[string]string{"plan.md": with(plan, "One.", "One, later.")})
	main := r.main(t)

	r.schedule(t)
	r.draft(t, map[string]string{"plan.md": with(plan, "One.", "One, changed.")})
	if got, _ := r.shown(t); got != nil {
		t.Errorf("after a save the details still have %+v", got)
	}
	r.tend(t, 2*time.Hour)
	if _, last := r.shown(t); len(r.rows.rows) > 0 || r.main(t) != main || !strings.Contains(last, scheduledBy+": The scheduled publish was cancelled") {
		t.Fatalf("after a save: rows %+v, comment %q", r.rows.rows, last)
	}

	r.schedule(t)
	var out struct{ Cancelled bool }
	if err := call(as(cam), r.s.draftUnschedule, map[string]any{"draft": "sop"}, &out); err != nil || !out.Cancelled || len(r.rows.rows) > 0 {
		t.Fatalf("cancel = %+v, %v", out, err)
	}
	if err := call(as(cam), r.s.draftUnschedule, map[string]any{"draft": "sop"}, &out); err != nil || out.Cancelled {
		t.Errorf("cancel nothing = %+v, %v", out, err)
	}

	r.schedule(t)
	r.push(t, "Publish", map[string]string{"new.md": page("New", "")})
	r.pull(t)
	if got := r.sync(t, nil); got.Status != statusSynced {
		t.Fatalf("sync = %+v", got)
	}
	r.tend(t, 2*time.Hour)
	if got := r.show("main", "plan.md"); !strings.Contains(got, "One, changed.") {
		t.Errorf("after a clean sync main has %q", got)
	}
}

// TestE2E_ScheduleFails proves a scheduled publish that may not happen does not,
// and says why: the person lost the right, or the gate refused; and that one that
// broke off is tried three times.
func TestE2E_ScheduleFails(t *testing.T) {
	t.Parallel()
	r := newScheduleRig(t, plainFiles())
	r.draft(t, map[string]string{"plan.md": with(plainFiles()["plan.md"], "One.", "One, drafted.")})
	main := r.main(t)
	failed := func(why string) {
		t.Helper()
		got, last := r.shown(t)
		if got == nil || got.State != scheduleFailed || !strings.Contains(got.Error, why) || !strings.Contains(last, why) || r.main(t) != main {
			t.Errorf("shown = %+v, comment %q, want %q", got, last, why)
		}
	}
	r.schedule(t)
	r.grants.no[cam.UserID] = true
	r.tend(t, 2*time.Hour)
	failed("may no longer publish")
	r.grants.no = map[string]bool{}
	r.tend(t, 2*time.Hour) // failed for good
	failed("may no longer publish")

	r.schedule(t) // in its place
	r.grants.down = true
	for i := range 3 {
		if got, _ := r.shown(t); got == nil || got.State != scheduleWaiting {
			t.Fatalf("before try %d: %+v", i+1, got)
		}
		r.tend(t, time.Hour)
	}
	failed("server 503")
	r.grants.down = false

	r.schedule(t)
	r.push(t, "Publish", map[string]string{"plan.md": with(plainFiles()["plan.md"], "One.", "One, published.")})
	r.pull(t)
	main = r.main(t)
	r.tend(t, 2*time.Hour)
	failed("both changed plan.md")
}

// TestE2E_ScheduleSigned proves the gate's own commits do not cancel the schedule
// they serve: a page that needs signatures is published with them, though the
// first try broke off after they were written to it.
func TestE2E_ScheduleSigned(t *testing.T) {
	t.Parallel()
	files := map[string]string{"home.md": page("Home", ""), "sop.md": signed("SOP", "Old.", ana.Email, ben.Email)}
	r := newScheduleRig(t, files)
	r.draft(t, map[string]string{"sop.md": signed("SOP", "New.", ana.Email, ben.Email)})
	r.schedule(t)
	r.signAll(t, "sop.md")
	r.failOnce("git.publish", 1, false)
	r.tend(t, 2*time.Hour)
	if len(r.rows.rows) != 1 || r.rows.rows[0].Attempts != 1 || r.rows.rows[0].State != scheduleWaiting {
		t.Fatalf("after the first try: %+v", r.rows.rows)
	}
	r.tend(t, time.Minute)
	if got := r.show("main", "sop.md"); !strings.Contains(got, "New.") || !strings.Contains(got, "signed:") {
		t.Errorf("main has %q; rows %+v", got, r.rows.rows)
	}
}

// groupGrants answers mayPublish for a repository of a group: only Cam, and only
// when the question names the group.
type groupGrants struct{}

func (groupGrants) Execute(_ context.Context, q string, vars map[string]any) (json.RawMessage, error) {
	return json.Marshal(map[string]bool{"publish": strings.Contains(q, "groupId: $group") && vars["group"] == "g-crew" && vars["user"] == camID})
}

// In a repository of a group, a role held elsewhere does not publish at the set time.
func TestMayPublish_group(t *testing.T) {
	s := &server{graph: groupGrants{}, group: "g-crew"}
	for user, want := range map[string]bool{camID: true, "somebody": false} {
		if got, err := s.mayPublish(context.Background(), user); err != nil || got != want {
			t.Errorf("%s: %v, %v", user, got, err)
		}
	}
	if got, _ := (&server{graph: groupGrants{}, group: "g-other"}).mayPublish(context.Background(), camID); got {
		t.Error("a role in one group publishes in another")
	}
}
