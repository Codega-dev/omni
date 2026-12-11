package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Handler API (v1). Every handler speaks JSON over the reverse-RPC shim;
// errors are plain fmt.Errorf so the server surfaces the message.

// enqueueWithStore is the shared enqueue path for the jobs.enqueue
// handler and event-triggered enqueues: validate, default, store.
// Returns the job and whether an existing key was converged (deduped).
func enqueueWithStore(ctx context.Context, store Store, p EnqueueParams, now time.Time) (Job, bool, error) {
	body := p.Body
	if len(body) == 0 {
		body = json.RawMessage("{}")
	}
	p.Body = body
	if p.RunAt.IsZero() {
		p.RunAt = now
	}
	return store.Enqueue(ctx, p, now)
}

type enqueueRequest struct {
	Handler  string          `json:"handler"`
	Body     json.RawMessage `json:"body"`
	RunAt    string          `json:"run_at,omitempty"`
	Key      string          `json:"key,omitempty"`
	Retries  *int            `json:"retries,omitempty"`
	TicketID string          `json:"ticket_id,omitempty"`
	Quiet    bool            `json:"quiet,omitempty"`
}

func (e *engine) jobsEnqueue(ctx context.Context, body []byte) ([]byte, error) {
	var req enqueueRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("relay.jobs.enqueue: malformed request: %w", err)
	}
	params := EnqueueParams{
		Handler:  strings.TrimSpace(req.Handler),
		Body:     req.Body,
		Key:      strings.TrimSpace(req.Key),
		TicketID: strings.TrimSpace(req.TicketID),
		Quiet:    req.Quiet,
	}
	if req.RunAt != "" {
		t, err := time.Parse(time.RFC3339, req.RunAt)
		if err != nil {
			return nil, fmt.Errorf("relay.jobs.enqueue: bad run_at: want RFC3339: %w", err)
		}
		params.RunAt = t
	}
	if req.Retries != nil {
		if *req.Retries < 0 {
			return nil, fmt.Errorf("relay.jobs.enqueue: retries must be >= 0")
		}
		params.MaxMoves = *req.Retries + 1
	} else {
		params.MaxMoves = e.cfg.MaxAttempts
	}
	if err := ValidateEnqueue(params, e.cfg.MaxAttempts); err != nil {
		return nil, err
	}
	job, deduped, err := enqueueWithStore(ctx, e.store, params, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"job_id": job.ID, "deduped": deduped})
}

type cancelRequest struct {
	JobID string `json:"job_id,omitempty"`
	Key   string `json:"key,omitempty"`
}

func (e *engine) jobsCancel(ctx context.Context, body []byte) ([]byte, error) {
	var req cancelRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("relay.jobs.cancel: malformed request: %w", err)
	}
	idOrKey := strings.TrimSpace(req.JobID)
	if idOrKey == "" {
		idOrKey = strings.TrimSpace(req.Key)
	}
	if idOrKey == "" {
		return nil, fmt.Errorf("relay.jobs.cancel: job_id or key is required")
	}
	ok, err := e.store.Cancel(ctx, idOrKey)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"ok": ok})
}

type listRequest struct {
	Status  string `json:"status,omitempty"`
	Handler string `json:"handler,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

// jobsList is read-only: a readout that consumes what it inspects loses
// work, so status reads never mutate. Limit caps the readout, default 100.
func (e *engine) jobsList(ctx context.Context, body []byte) ([]byte, error) {
	var req listRequest
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, fmt.Errorf("relay.jobs.list: malformed request: %w", err)
		}
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	jobs, err := e.store.List(ctx, ListFilter{
		Status:  strings.TrimSpace(req.Status),
		Handler: strings.TrimSpace(req.Handler),
		Limit:   limit,
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"jobs": jobViews(jobs)})
}

func jobViews(jobs []Job) []map[string]any {
	out := make([]map[string]any, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, jobView(j))
	}
	return out
}

func jobView(j Job) map[string]any {
	var next any
	if j.NextRunAt != nil {
		next = j.NextRunAt.UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"job_id":          j.ID,
		"handler":         j.Handler,
		"body":            j.Body,
		"run_at":          j.RunAt.UTC().Format(time.RFC3339),
		"status":          string(j.Status),
		"attempts":        j.Attempts,
		"max_attempts":    j.MaxMoves,
		"idempotency_key": j.Key,
		"ticket_id":       j.TicketID,
		"quiet":           j.Quiet,
		"last_error":      j.LastError,
		"next_run_at":     next,
	}
}

type scheduleRequest struct {
	Name    string          `json:"name"`
	Handler string          `json:"handler,omitempty"`
	Body    json.RawMessage `json:"body,omitempty"`
	Cron    string          `json:"cron,omitempty"`
	Enabled *bool           `json:"enabled,omitempty"`
}

func (e *engine) schedulesCreate(ctx context.Context, body []byte) ([]byte, error) {
	var req scheduleRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("relay.schedules.create: malformed request: %w", err)
	}
	if err := validateSchedule(req.Name, req.Handler, req.Cron); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	next, err := NextFireAfter(req.Cron, now)
	if err != nil {
		return nil, err
	}
	schedBody := req.Body
	if len(schedBody) == 0 {
		schedBody = json.RawMessage("{}")
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	s, err := e.store.UpsertSchedule(ctx, Schedule{
		Name: strings.TrimSpace(req.Name), Handler: strings.TrimSpace(req.Handler),
		Body: schedBody, Cron: strings.TrimSpace(req.Cron),
		Origin: OriginAPI, Enabled: enabled, NextFire: &next,
	}, now)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"schedule": scheduleView(s)})
}

func (e *engine) schedulesUpdate(ctx context.Context, body []byte) ([]byte, error) {
	var req scheduleRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("relay.schedules.update: malformed request: %w", err)
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, fmt.Errorf("relay.schedules.update: name is required")
	}
	existing, ok, err := e.store.GetSchedule(ctx, name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("relay.schedules.update: unknown schedule %q", name)
	}
	if req.Handler != "" {
		existing.Handler = strings.TrimSpace(req.Handler)
	}
	if len(req.Body) > 0 {
		existing.Body = req.Body
	}
	if req.Cron != "" {
		existing.Cron = strings.TrimSpace(req.Cron)
	}
	if req.Enabled != nil {
		existing.Enabled = *req.Enabled
	}
	// Re-validate the merged row: an update that introduces a bad cron
	// fails the call instead of parking a timer that never fires.
	if err := validateSchedule(existing.Name, existing.Handler, existing.Cron); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	next, err := NextFireAfter(existing.Cron, now)
	if err != nil {
		return nil, err
	}
	existing.NextFire = &next
	s, err := e.store.UpsertSchedule(ctx, existing, now)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"schedule": scheduleView(s)})
}

func (e *engine) schedulesDelete(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("relay.schedules.delete: malformed request: %w", err)
	}
	if strings.TrimSpace(req.Name) == "" {
		return nil, fmt.Errorf("relay.schedules.delete: name is required")
	}
	ok, err := e.store.DeleteSchedule(ctx, strings.TrimSpace(req.Name))
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"ok": ok})
}

// schedulesList is read-only and carries per-schedule last/next fire.
func (e *engine) schedulesList(ctx context.Context, _ []byte) ([]byte, error) {
	ss, err := e.store.ListSchedules(ctx)
	if err != nil {
		return nil, err
	}
	views := make([]map[string]any, 0, len(ss))
	for _, s := range ss {
		views = append(views, scheduleView(s))
	}
	return json.Marshal(map[string]any{"schedules": views})
}

func scheduleView(s Schedule) map[string]any {
	var last, next any
	if s.LastFired != nil {
		last = s.LastFired.UTC().Format(time.RFC3339)
	}
	if s.NextFire != nil {
		next = s.NextFire.UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"name": s.Name, "handler": s.Handler, "body": s.Body,
		"cron": s.Cron, "origin": s.Origin, "enabled": s.Enabled,
		"last_fired_at": last, "next_fire_at": next,
	}
}
