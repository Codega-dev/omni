package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni/plugin"
)

// Publishing a draft at a set time.
//
// **invariant:** a scheduled publish is the publish gate's (publishLocked), with
// nothing left out, in the name of the person who scheduled it, who is asked
// about again at that time: someone who may no longer publish does not.
// **invariant:** what is published is what was scheduled. The schedule names a
// commit of the draft; when the draft is at another, whoever changed it and by
// whatever way, the schedule is cancelled. The commits of the gate itself and a
// merge of published changes that needed no decision move the schedule along
// (moveSchedule).
// **invariant:** publishing twice is publishing once (settlePublish), so no
// crash needs a mark that a publish was under way.

const (
	statusScheduled = "scheduled"

	// scheduleTick is how often the schedules are looked at.
	scheduleTick = 30 * time.Second
	// scheduleLead and scheduleSpan bound how far ahead a publish is set.
	scheduleLead = time.Minute
	scheduleSpan = 90 * 24 * time.Hour
	// maxScheduleAttempts is how often a publish that broke off is tried.
	maxScheduleAttempts = 3

	// scheduledBy is who the comments about a scheduled publish are by; no user
	// id, so a client shows it as it is.
	scheduledBy = "Scheduled publish"
)

// scheduleOut is a draft's scheduled publish as the handlers answer it.
type scheduleOut struct {
	PublishAt       string        `json:"publish_at"`
	By              string        `json:"by"`
	ByName          string        `json:"by_name"`
	Message         string        `json:"message,omitempty"`
	MinorCorrection bool          `json:"minor_correction,omitempty"`
	State           scheduleState `json:"state"`
	// Error is why a failed one was not published.
	Error string `json:"error,omitempty"`
}

// scheduleOutOf is row for a draft at head: nil without one, or when the draft
// has changed since and the schedule is only still to be cleared away.
func (s *server) scheduleOutOf(ctx context.Context, row *scheduleRow, head string) *scheduleOut {
	if row == nil || row.Head != head {
		return nil
	}
	who := row.UserID
	if row.Email != "" {
		who = row.Email
	}
	return &scheduleOut{
		PublishAt: row.PublishAt.UTC().Format(time.RFC3339), By: who, ByName: nameOr(s.peopleNamed(ctx, []string{row.UserID, row.Email}), who),
		Message: row.Message, MinorCorrection: row.MinorCorrection, State: row.State, Error: row.LastError,
	}
}

// scheduleOf is the draft's scheduled publish. A server without the table has
// none.
func (s *server) scheduleOf(ctx context.Context, draft string) (*scheduleRow, error) {
	if s.schedules == nil {
		return nil, nil
	}
	row, err := s.schedules.Of(ctx, draft)
	if errors.Is(err, errSchedulesUnavailable) {
		return nil, nil
	}
	return row, err
}

// addSchedules sets Schedule on the rows whose draft has one. One that cannot be
// read is left out.
func (s *server) addSchedules(ctx context.Context, rows []draftRow) {
	if s.schedules == nil || len(rows) == 0 {
		return
	}
	all, err := s.schedules.All(ctx)
	if err != nil {
		if !errors.Is(err, errSchedulesUnavailable) {
			log.Print(err)
		}
		return
	}
	for i := range rows {
		for j := range all {
			if all[j].Draft == rows[i].ID {
				rows[i].Schedule = s.scheduleOutOf(ctx, &all[j], rows[i].Head)
			}
		}
	}
}

// draftSchedule is wiki.draft.schedule: a publisher has a draft published at a
// set time, in place of an earlier schedule.
//
// Request: { draft, publish_at, head?, message?, minor_correction?, skip_change_logs? }. publish_at
// is RFC 3339, from a minute to 90 days ahead. head is the commit the caller
// looked at.
//
// Answers, always as data: {status: "scheduled", draft, head, schedule},
// {status: "invalid", new_errors, diagnostics, counts}, {status: "unresolved",
// suggestions, message}, {status: "change_log", change_logs, message} (as
// wiki.draft.publish answers them), or {status:
// "moved", head}. Signatures are looked at when the time comes: people may sign
// until then.
//
// **Requires:** draft existing; the caller a person or account with an id.
// **On a time out of bounds, or no table:** NOT_ALLOWED, or an error saying so.
func (s *server) draftSchedule(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft           string    `json:"draft"`
		PublishAt       time.Time `json:"publish_at"`
		Head            string    `json:"head"`
		Message         string    `json:"message"`
		MinorCorrection bool      `json:"minor_correction"`
		SkipChangeLogs  bool      `json:"skip_change_logs"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("wiki: schedule: %w", err)
	}
	draft := strings.TrimSpace(req.Draft)
	if draft == "" {
		return nil, errors.New("wiki: draft is required")
	}
	if _, err := s.publisher(); err != nil {
		return nil, err
	}
	if err := s.needDrafts(); err != nil {
		return nil, err
	}
	if s.schedules == nil {
		return nil, errSchedulesUnavailable
	}
	id, _ := plugin.IdentityFromContext(ctx)
	if id.UserID == "" {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: only somebody with an account can schedule a publish")
	}
	switch in := req.PublishAt.Sub(s.clock()); {
	case in < scheduleLead:
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: choose a time at least a minute from now")
	case in > scheduleSpan:
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: choose a time within the next 90 days")
	}
	defer s.signs.lock(draft, "\x00publish")()
	fail := func(err error) ([]byte, error) { return nil, fmt.Errorf("wiki: schedule draft %s: %w", draft, err) }
	if out, err := s.suggestionsGate(ctx, draft); err != nil {
		return fail(err)
	} else if out != nil {
		return json.Marshal(out)
	}
	if err := s.moveLegacyComments(ctx, draft); err != nil {
		return fail(err)
	}
	chk, err := s.checkDraft(ctx, draft, nil, nil)
	if err != nil {
		return fail(err)
	}
	if req.Head != "" && req.Head != chk.head {
		return json.Marshal(publishOutcome{Status: statusMoved, Draft: draft, Head: chk.head})
	}
	if chk.result.Counts.NewErrors > 0 {
		return json.Marshal(publishOutcome{
			Status: statusInvalid, Draft: draft, Head: chk.head, Trunk: chk.trunk,
			NewErrors: newErrors(chk.result), Diagnostics: chk.result.Files, Counts: &chk.result.Counts,
		})
	}
	if out, err := s.changeLogGate(ctx, publishRun{draft: draft, minor: req.MinorCorrection, skipLogs: req.SkipChangeLogs}, chk); err != nil {
		return fail(err)
	} else if out != nil {
		return json.Marshal(out)
	}
	row := scheduleRow{
		Draft: draft, Head: chk.head, PublishAt: req.PublishAt.UTC(), Message: strings.TrimSpace(req.Message),
		MinorCorrection: req.MinorCorrection, SkipChangeLogs: req.SkipChangeLogs, UserID: id.UserID, Email: id.Email, State: scheduleWaiting,
	}
	was, err := s.schedules.Of(ctx, draft)
	if err != nil {
		return fail(err)
	}
	if was != nil {
		row.ID = was.ID
	}
	if err := s.schedules.Put(ctx, row); err != nil {
		return fail(err)
	}
	s.announce(draft, "", nil)
	return json.Marshal(struct {
		Status   string       `json:"status"`
		Draft    string       `json:"draft"`
		Head     string       `json:"head"`
		Schedule *scheduleOut `json:"schedule"`
	}{statusScheduled, draft, chk.head, s.scheduleOutOf(ctx, &row, chk.head)})
}

// draftUnschedule is wiki.draft.unschedule: an editor cancels a draft's
// scheduled publish, or clears away a failed one. Request: { draft }. Answer:
// { ok: true, cancelled }, cancelled false when there was none.
//
// **Ensures:** once it answers, no publish of that schedule happens or is under
// way.
func (s *server) draftUnschedule(ctx context.Context, body []byte) ([]byte, error) {
	draft, err := draftArg(body)
	if err != nil {
		return nil, err
	}
	defer s.signs.lock(draft, "\x00publish")()
	row, err := s.scheduleOf(ctx, draft)
	if err != nil {
		return nil, err
	}
	if row != nil {
		if err := s.schedules.Drop(ctx, row.ID); err != nil {
			return nil, err
		}
		s.announce(draft, "", nil)
	}
	return json.Marshal(struct {
		OK        bool `json:"ok"`
		Cancelled bool `json:"cancelled"`
	}{true, row != nil})
}

// moveSchedule makes a schedule of the draft at commit from one of commit to,
// which says the same. One that cannot be moved is cancelled by the next look at
// it, never published.
func (s *server) moveSchedule(ctx context.Context, draft, from, to string) {
	ctx = context.WithoutCancel(ctx)
	row, err := s.scheduleOf(ctx, draft)
	if err == nil && row != nil && row.Head == from {
		row.Head = to
		err = s.schedules.Put(ctx, *row)
	}
	if err != nil {
		log.Printf("wiki: draft %s: keep its schedule: %v", draft, err)
	}
}

// runSchedules looks after the scheduled publishes until ctx ends. One whose
// time passed while the plugin was down is published when it is back.
func (s *server) runSchedules(ctx context.Context) {
	if s.group != "" {
		ctx = withRepoGroup(ctx, s.group) // as a call from outside has it
	}
	for {
		if err := s.tendSchedules(ctx); err != nil && ctx.Err() == nil && !errors.Is(err, errSchedulesUnavailable) {
			log.Printf("wiki plugin: scheduled publishes: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(scheduleTick):
		}
	}
}

// tendSchedules publishes what is due and clears away the schedules of drafts
// that are gone or have changed.
func (s *server) tendSchedules(ctx context.Context) error {
	rows, err := s.schedules.All(ctx)
	if err != nil || len(rows) == 0 {
		return err
	}
	infos, err := s.draftRows(ctx)
	if err != nil {
		return err
	}
	heads := map[string]string{}
	for _, d := range infos {
		heads[d.ID] = d.Head
	}
	var errs []error
	for _, row := range rows {
		head, ok := heads[row.Draft]
		if !ok {
			errs = append(errs, s.schedules.Drop(ctx, row.ID)) // published or discarded
			continue
		}
		if head != row.Head || row.State == scheduleWaiting && !s.clock().Before(row.PublishAt) {
			errs = append(errs, s.tendSchedule(ctx, row.Draft))
		}
	}
	return errors.Join(errs...)
}

// tendSchedule does what is to be done now about one draft's schedule, read
// again while nothing else can publish, sync or reschedule the draft.
func (s *server) tendSchedule(ctx context.Context, draft string) error {
	defer s.signs.lock(draft, "\x00publish")()
	row, err := s.schedules.Of(ctx, draft)
	if err != nil || row == nil {
		return err
	}
	ch, err := s.changes(ctx, draft)
	if err != nil {
		return err
	}
	if ch.Head != row.Head {
		if err := s.schedules.Drop(ctx, row.ID); err != nil {
			return err
		}
		if row.State == scheduleWaiting {
			s.noteSchedule(ctx, draft, "The scheduled publish was cancelled, because the draft changed after it was scheduled.")
		}
		s.announce(draft, "", nil)
		return nil
	}
	if row.State != scheduleWaiting || s.clock().Before(row.PublishAt) {
		return nil
	}
	return s.publishScheduled(ctx, *row)
}

// publishScheduled publishes a draft whose time has come. A refusal stops it for
// good; a publish that broke off is tried again at the next looks.
//
// **Requires:** the caller holds the draft's publish lock.
func (s *server) publishScheduled(ctx context.Context, row scheduleRow) error {
	may, err := s.mayPublish(ctx, row.UserID)
	if err != nil {
		return s.scheduleBroke(ctx, row, err)
	}
	if !may {
		return s.scheduleFailed(ctx, row, "The person who scheduled it may no longer publish.")
	}
	asThem := plugin.WithIdentity(plugin.AsSelf(ctx), plugin.Identity{UserID: row.UserID, Email: row.Email, Kind: "human"})
	// Gathered first: a published draft is gone.
	published := s.publishNotice(asThem, row.Draft)
	out, err := s.publishLocked(asThem, publishRun{draft: row.Draft, message: row.Message, minor: row.MinorCorrection, skipLogs: row.SkipChangeLogs, head: row.Head})
	// The gate may have committed to the draft, and moved the row along.
	if now, rerr := s.schedules.Of(ctx, row.Draft); rerr == nil && now != nil {
		row = *now
	}
	var refused *plugin.CodedError
	switch {
	case errors.As(err, &refused):
		return s.scheduleFailed(ctx, row, strings.TrimPrefix(err.Error(), "wiki: "))
	case err != nil:
		return s.scheduleBroke(ctx, row, err)
	case out.Status == statusPublished:
		if out.Unrecorded {
			return s.scheduleBroke(ctx, row, errors.New(out.Message))
		}
		published()
		return s.schedules.Drop(ctx, row.ID)
	case out.Status == statusTrunkMoved:
		return s.scheduleBroke(ctx, row, errors.New("the published pages kept changing"))
	case out.Status == statusMoved:
		return nil // the next look cancels it
	}
	return s.scheduleFailed(ctx, row, scheduleRefusal(out))
}

// scheduleRefusal says why the gate refused, to people.
func scheduleRefusal(out publishOutcome) string {
	switch out.Status {
	case statusInvalid:
		if out.Message != "" {
			return out.Message
		}
		return "The draft has errors: " + describeNewErrors(out.NewErrors) + "."
	case statusUnsigned:
		return "Signatures are missing: " + describeUnsigned(out.Unsigned)
	case statusUnresolved:
		return "Suggested edits wait to be accepted or declined: " + out.Message
	case statusChangeLog:
		return out.Message
	case statusConflict:
		var paths []string
		for _, f := range out.Files {
			paths = append(paths, f.Path)
		}
		return "The published pages and the draft both changed " + strings.Join(paths, ", ") + ". Bring the published changes into the draft first."
	}
	return "The publish was refused: " + out.Status + "."
}

// scheduleBroke notes a publish that broke off, and gives up after the last try.
func (s *server) scheduleBroke(ctx context.Context, row scheduleRow, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err() // the plugin is stopping: not a try
	}
	row.Attempts++
	row.LastError = strings.TrimPrefix(cause.Error(), "wiki: ")
	if row.Attempts >= maxScheduleAttempts {
		return s.scheduleFailed(ctx, row, row.LastError)
	}
	log.Printf("wiki: scheduled publish of draft %s, try %d: %v", row.Draft, row.Attempts, cause)
	return s.schedules.Put(ctx, row)
}

// scheduleFailed ends a schedule that was not published, and says so in the
// draft's comments.
func (s *server) scheduleFailed(ctx context.Context, row scheduleRow, why string) error {
	row.State, row.LastError = scheduleFailed, why
	if err := s.schedules.Put(ctx, row); err != nil {
		return err
	}
	s.noteSchedule(ctx, row.Draft, "The scheduled publish did not happen. "+why)
	s.announce(row.Draft, "", nil)
	return nil
}

// noteSchedule adds a comment to the draft. One that cannot be written is logged.
func (s *server) noteSchedule(ctx context.Context, draft, text string) {
	line, err := encodeComments([]commentLine{{At: s.clock().UTC().Format(time.RFC3339), Author: scheduledBy, Text: text}})
	if err == nil {
		var res backend.MetaWriteResult
		res, err = s.writeMeta(ctx, draft, nil, []backend.MetaOp{{Op: backend.MetaAppend, Name: commentsFile, Content: line}})
		if err == nil && res.Status != backend.MetaWritten {
			err = fmt.Errorf("the git plugin answered %q", res.Status)
		}
	}
	if err != nil {
		log.Printf("wiki: draft %s: comment on its schedule: %v", draft, err)
	}
}

// mayPublishQuery asks about a person who is not there, which the server answers
// only to the plugin that serves the handler.
const mayPublishQuery = `query($user: ID!) { publish: canPerform(resource: "handler:wiki.draft.publish", action: "invoke", user: $user) }`

// mayPublishInGroupQuery is mayPublishQuery for a repository that belongs to a
// group, where the person's grant has to reach it.
const mayPublishInGroupQuery = `query($user: ID!, $group: ID!) { publish: canPerform(resource: "handler:wiki.draft.publish", action: "invoke", user: $user, groupId: $group) }`

// mayPublish reports whether a person may publish in this repository now.
//
// **On no answer:** an error, never a guess.
func (s *server) mayPublish(ctx context.Context, userID string) (bool, error) {
	if s.graph == nil {
		return false, errors.New("wiki: nobody to ask who may publish")
	}
	doc, vars := mayPublishQuery, map[string]any{"user": userID}
	if s.group != "" {
		doc, vars["group"] = mayPublishInGroupQuery, s.group
	}
	raw, err := s.graph.Execute(plugin.AsSelf(ctx), doc, vars)
	if err != nil {
		return false, fmt.Errorf("wiki: ask whether %s may publish: %w", userID, err)
	}
	var got struct {
		Publish *bool `json:"publish"`
	}
	if err := json.Unmarshal(raw, &got); err != nil || got.Publish == nil {
		return false, fmt.Errorf("wiki: the server did not say whether %s may publish", userID)
	}
	return *got.Publish, nil
}
