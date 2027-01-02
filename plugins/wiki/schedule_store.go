package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"example.com/omni/plugin"
)

// Where scheduled publishes are kept: the plugin's own table WikiSchedules. A
// draft's details would be the obvious place, but whoever may write to the
// repository could then schedule a publish in somebody else's name.

// scheduleRow is one row of WikiSchedules (wiki.dsl says what each column is).
// Every field but the id and time stamps is sent on every write, so an update
// also clears.
type scheduleRow struct {
	ID              string        `json:"id,omitempty"`
	Repo            string        `json:"repo"` // the store sets it
	Draft           string        `json:"draft"`
	Head            string        `json:"head"`
	PublishAt       time.Time     `json:"publishAt"`
	Message         string        `json:"message"`
	MinorCorrection bool          `json:"minorCorrection"`
	SkipChangeLogs  bool          `json:"skipChangeLogs"`
	UserID          string        `json:"userId"`
	Email           string        `json:"email"`
	State           scheduleState `json:"state"`
	Attempts        int           `json:"attempts"`
	LastError       string        `json:"lastError"`
}

// scheduleState is a scheduled publish's place.
type scheduleState string

const (
	scheduleWaiting scheduleState = "waiting"
	scheduleFailed  scheduleState = "failed"
)

// scheduleStore keeps the scheduled publishes of one repository, one per draft at
// most.
type scheduleStore interface {
	// All lists every one.
	All(ctx context.Context) ([]scheduleRow, error)
	// Of is the draft's, nil when it has none.
	Of(ctx context.Context, draft string) (*scheduleRow, error)
	// Put writes row: over the row with its ID, or a new one without.
	Put(ctx context.Context, row scheduleRow) error
	// Drop deletes the row with this id.
	Drop(ctx context.Context, id string) error
}

// errSchedulesUnavailable means the server has no WikiSchedules table: the
// operator has not applied the wiki plugin's schema.
var errSchedulesUnavailable = errors.New("wiki: a publish cannot be scheduled: an operator must apply the wiki plugin's schema first")

// The GraphQL documents, whole constants like those of sign_store.go
// (TestWikiScheduleDocuments checks them).
const (
	schedulesDoc = `query($repo: String!, $limit: Int!, $offset: Int!) { wikiSchedules(filter: {repo: {_eq: $repo}}, orderBy: [{field: PUBLISH_AT, direction: ASC}, {field: ID, direction: ASC}], limit: $limit, offset: $offset) { id repo draft head publishAt message minorCorrection skipChangeLogs userId email state attempts lastError } }`

	scheduleOfDoc = `query($repo: String!, $draft: String!) { wikiSchedules(filter: {repo: {_eq: $repo}, draft: {_eq: $draft}}, limit: 1) { id repo draft head publishAt message minorCorrection skipChangeLogs userId email state attempts lastError } }`

	scheduleCreateDoc = `mutation($input: WikiSchedulesCreateInput!) { createWikiSchedules(input: $input) { id } }`

	scheduleUpdateDoc = `mutation($id: ID!, $input: WikiSchedulesUpdateInput!) { updateWikiSchedules(id: $id, input: $input) { id } }`

	scheduleDeleteDoc = `mutation($id: ID!) { deleteWikiSchedules(id: $id) }`
)

// schedulePageRows is how many rows one read asks for.
const schedulePageRows = 500

// gqlSchedules is scheduleStore over the server's generated API, with the
// plugin's own key. It sees the rows of repo only: two repositories may each have
// a draft of the same name, and one clears away the schedules of drafts it lacks.
type gqlSchedules struct {
	client *plugin.Client
	repo   string // the repository's name, "" for the first
}

func (g gqlSchedules) All(ctx context.Context) ([]scheduleRow, error) {
	var rows []scheduleRow
	for offset := 0; ; offset += schedulePageRows {
		page, err := g.read(ctx, schedulesDoc, map[string]any{"repo": g.repo, "limit": schedulePageRows, "offset": offset})
		if err != nil {
			return nil, err
		}
		rows = append(rows, page...)
		if len(page) < schedulePageRows {
			return rows, nil
		}
	}
}

func (g gqlSchedules) Of(ctx context.Context, draft string) (*scheduleRow, error) {
	rows, err := g.read(ctx, scheduleOfDoc, map[string]any{"repo": g.repo, "draft": draft})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

func (g gqlSchedules) read(ctx context.Context, doc string, vars map[string]any) ([]scheduleRow, error) {
	var out struct {
		Rows []scheduleRow `json:"wikiSchedules"`
	}
	if err := g.client.Mutation(plugin.AsSelf(ctx), doc, vars, &out); err != nil {
		return nil, scheduleStoreError(err)
	}
	return out.Rows, nil
}

func (g gqlSchedules) Put(ctx context.Context, row scheduleRow) error {
	id := row.ID
	row.ID, row.Repo = "", g.repo
	doc, vars := scheduleCreateDoc, map[string]any{"input": row}
	if id != "" {
		doc, vars["id"] = scheduleUpdateDoc, id
	}
	return scheduleStoreError(g.client.Mutation(plugin.AsSelf(ctx), doc, vars, nil))
}

func (g gqlSchedules) Drop(ctx context.Context, id string) error {
	return scheduleStoreError(g.client.Mutation(plugin.AsSelf(ctx), scheduleDeleteDoc, map[string]any{"id": id}, nil))
}

// scheduleStoreError names the answer of a schema with no WikiSchedules.
func scheduleStoreError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, missing := range []string{`Cannot query field "wikiSchedules"`, `Cannot query field "deleteWikiSchedules"`, `Unknown type "WikiSchedules`} {
		if strings.Contains(msg, missing) {
			return errSchedulesUnavailable
		}
	}
	return fmt.Errorf("wiki: scheduled publishes: %w", err)
}
