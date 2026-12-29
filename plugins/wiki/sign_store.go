package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni/plugin"
)

// Where signatures are kept, who people are and how they are told: the three
// things signing needs from outside the repository. Each is an interface so
// the rules are tested without a server.
//
// **invariant:** WikiSignatures is insert-only. signStore can add rows and
// read them, and no document here changes or deletes one
// (TestSignaturesAreInsertOnly scans the plugin for it).

// signRow is one row of WikiSignatures (wiki.dsl says what each column is).
type signRow struct {
	ID          string     `json:"id,omitempty"`
	Kind        sign.Kind  `json:"kind"`
	Repo        string     `json:"repo,omitempty"`
	Draft       string     `json:"draft"`
	RequestID   string     `json:"requestId,omitempty"`
	PagePath    string     `json:"pagePath"`
	UserID      string     `json:"userId,omitempty"`
	Email       string     `json:"email"`
	Seq         int        `json:"seq"`
	Name        string     `json:"name"`
	Title       string     `json:"title,omitempty"`
	Meaning     string     `json:"meaning,omitempty"`
	Fingerprint string     `json:"fingerprint"`
	PageVersion string     `json:"pageVersion,omitempty"`
	DraftCommit string     `json:"draftCommit,omitempty"`
	TrunkCommit string     `json:"trunkCommit,omitempty"`
	AuthMethod  string     `json:"authMethod,omitempty"`
	AuthTime    *time.Time `json:"authTime,omitempty"`
	BatchID     string     `json:"batchId"`
	BatchSize   int        `json:"batchSize"`
	RefersTo    string     `json:"refersTo,omitempty"`
	Reason      string     `json:"reason,omitempty"`
	CreatedAt   *time.Time `json:"createdAt,omitempty"`
}

// event is the row as the signing rules read it.
func (r signRow) event() sign.Event {
	e := sign.Event{
		ID: r.ID, Seq: r.Seq, Kind: r.Kind, Email: r.Email, Name: r.Name, Title: r.Title,
		Meaning: r.Meaning, Fingerprint: r.Fingerprint, RefersTo: r.RefersTo,
	}
	if r.CreatedAt != nil {
		e.At = *r.CreatedAt
	}
	return e
}

// signStore keeps signature rows.
type signStore interface {
	// Insert adds the rows of one act of recording, in order.
	//
	// **Requires:** rows is not empty and all share BatchID, with BatchSize
	// their number.
	// **Ensures:** on success every row exists, and they come back with their
	// ids and times.
	// **On a sequence number already taken:** errSignConflict.
	// **On no table:** errSignaturesUnavailable.
	// **On any error:** some of the rows may exist, or may yet come to; they
	// do not count until the batch is whole (see wholeBatches).
	Insert(ctx context.Context, rows []signRow) ([]signRow, error)
	// Request lists every row recorded under the given requests for
	// signatures, in one query however many there are.
	Request(ctx context.Context, requestIDs ...string) ([]signRow, error)
	// Page lists a page's newest rows, newest first, at most limit.
	Page(ctx context.Context, path string, limit int) ([]signRow, error)
	// Batches lists every row of the given batches.
	Batches(ctx context.Context, ids []string) ([]signRow, error)
	// LastTitle is the title the person last signed with, "" for none.
	LastTitle(ctx context.Context, userID string) (string, error)
}

// account is the part of a person's account signing reads.
type account struct {
	ID, Email, Name, Kind string
}

// accounts looks people up.
type accounts interface {
	// Account is the account with this id. **On none:** errNoAccount.
	Account(ctx context.Context, userID string) (account, error)
	// People are the accounts with these ids or these email addresses, looked up
	// at once. One that nobody has is left out.
	People(ctx context.Context, ids, emails []string) ([]account, error)
	// Search is the people who can sign in and whose name or email address
	// holds query, by name, at most limit from offset on. Any of them for "".
	Search(ctx context.Context, query string, limit, offset int) ([]account, error)
}

// mailer sends one plain-text email to one person.
type mailer interface {
	Send(ctx context.Context, to, subject, text string) error
}

var (
	// errSignaturesUnavailable means the server has no WikiSignatures table:
	// the operator has not applied the wiki plugin's schema.
	errSignaturesUnavailable = errors.New("wiki: signatures are unavailable: an operator must apply the wiki plugin's schema first")
	// errSignConflict means another request recorded a row for the same person
	// and page first.
	errSignConflict = errors.New("wiki: another request recorded this person's signature first")
	// errNoAccount means no user has the id asked about.
	errNoAccount = errors.New("wiki: your account was not found")
)

// wholeBatches is rows without those of a batch some of whose rows are
// missing. The server adds a batch's rows one at a time, so a failure can
// leave part of one behind; leaving it out is what makes recording all or
// nothing.
//
// **Requires:** rows holds every row that exists of each batch in it.
// **Ensures:** rows is not changed. Rows are only ever added, so a batch that
// is whole stays whole.
func wholeBatches(rows []signRow) []signRow {
	n := map[string]int{}
	for _, r := range rows {
		n[r.BatchID]++
	}
	out := make([]signRow, 0, len(rows))
	for _, r := range rows {
		if n[r.BatchID] >= r.BatchSize {
			out = append(out, r)
		}
	}
	return out
}

// newUUID is a random (version 4) UUID.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails: it stops the program instead
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// The GraphQL documents. Each is a whole constant, so the root module's
// TestWikiSignatureDocuments can check them against the real schema.
const (
	signRowsDoc = `query($filter: WikiSignaturesFilter!, $limit: Int!, $offset: Int!) { wikiSignatures(filter: $filter, orderBy: [{field: CREATED_AT, direction: ASC}, {field: ID, direction: ASC}], limit: $limit, offset: $offset) { id kind repo draft requestId pagePath userId email seq name title meaning fingerprint pageVersion draftCommit trunkCommit authMethod authTime batchId batchSize refersTo reason createdAt } }`

	signNewestRowsDoc = `query($filter: WikiSignaturesFilter!, $limit: Int!) { wikiSignatures(filter: $filter, orderBy: [{field: CREATED_AT, direction: DESC}, {field: ID, direction: DESC}], limit: $limit) { id kind repo draft requestId pagePath userId email seq name title meaning fingerprint pageVersion draftCommit trunkCommit authMethod authTime batchId batchSize refersTo reason createdAt } }`

	signInsertDoc = `mutation($input: [WikiSignaturesCreateInput!]!) { createWikiSignaturesBulk(input: $input) { id kind repo draft requestId pagePath userId email seq name title meaning fingerprint pageVersion draftCommit trunkCommit authMethod authTime batchId batchSize refersTo reason createdAt } }`

	signAccountDoc = `query($id: ID!) { usersByID(id: $id) { id email name kind } }`

	signPeopleDoc = `query($ids: [UUID!]!, $emails: [String!]!) { users(filter: {_or: [{id: {_in: $ids}}, {email: {_in: $emails}}]}) { id email name } }`

	signSearchDoc = `query($like: String!, $limit: Int!, $offset: Int!) { users(filter: {disabled: {_eq: false}, kind: {_eq: human}, _or: [{name: {_ilike: $like}}, {email: {_ilike: $like}}]}, orderBy: [{field: NAME, direction: ASC}, {field: EMAIL, direction: ASC}], limit: $limit, offset: $offset) { id email name } }`
)

// signPageRows is how many rows one read asks for.
const signPageRows = 1000

// gqlSigns is signStore and accounts over the server's generated API, with the
// plugin's own key.
type gqlSigns struct {
	client *plugin.Client
}

func (g gqlSigns) Insert(ctx context.Context, rows []signRow) ([]signRow, error) {
	var out struct {
		Rows []signRow `json:"createWikiSignaturesBulk"`
	}
	if err := g.client.Mutation(ctx, signInsertDoc, map[string]any{"input": rows}, &out); err != nil {
		return nil, signStoreError(err)
	}
	if len(out.Rows) != len(rows) {
		return nil, fmt.Errorf("wiki: the server recorded %d of %d signature rows", len(out.Rows), len(rows))
	}
	return out.Rows, nil
}

func (g gqlSigns) Request(ctx context.Context, requestIDs ...string) ([]signRow, error) {
	if len(requestIDs) == 0 {
		return nil, nil
	}
	return g.all(ctx, map[string]any{"requestId": map[string]any{"_in": requestIDs}})
}

func (g gqlSigns) Batches(ctx context.Context, ids []string) ([]signRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return g.all(ctx, map[string]any{"batchId": map[string]any{"_in": ids}})
}

// all reads every row filter matches. Rows are read oldest first and only ever
// added, so a row added meanwhile lands after the ones read; one read twice is
// kept once.
func (g gqlSigns) all(ctx context.Context, filter map[string]any) ([]signRow, error) {
	var rows []signRow
	seen := map[string]bool{}
	for offset := 0; ; offset += signPageRows {
		var out struct {
			Rows []signRow `json:"wikiSignatures"`
		}
		vars := map[string]any{"filter": filter, "limit": signPageRows, "offset": offset}
		if err := g.client.Mutation(ctx, signRowsDoc, vars, &out); err != nil {
			return nil, signStoreError(err)
		}
		for _, r := range out.Rows {
			if !seen[r.ID] {
				seen[r.ID] = true
				rows = append(rows, r)
			}
		}
		if len(out.Rows) < signPageRows {
			return rows, nil
		}
	}
}

func (g gqlSigns) Page(ctx context.Context, path string, limit int) ([]signRow, error) {
	return g.newest(ctx, map[string]any{"pagePath": map[string]any{"_eq": path}}, limit)
}

func (g gqlSigns) LastTitle(ctx context.Context, userID string) (string, error) {
	rows, err := g.newest(ctx, map[string]any{
		"userId": map[string]any{"_eq": userID}, "kind": map[string]any{"_eq": string(sign.KindSigned)},
	}, 1)
	if err != nil || len(rows) == 0 {
		return "", err
	}
	return rows[0].Title, nil
}

func (g gqlSigns) newest(ctx context.Context, filter map[string]any, limit int) ([]signRow, error) {
	var out struct {
		Rows []signRow `json:"wikiSignatures"`
	}
	if err := g.client.Mutation(ctx, signNewestRowsDoc, map[string]any{"filter": filter, "limit": limit}, &out); err != nil {
		return nil, signStoreError(err)
	}
	newestFirst(out.Rows)
	return out.Rows, nil
}

// newestFirst sorts rows newest first. Rows of one instant go by their
// sequence number, then by id, so the order is the same on every read.
func newestFirst(rows []signRow) {
	slices.SortStableFunc(rows, func(a, b signRow) int {
		return cmp.Or(b.event().At.Compare(a.event().At), cmp.Compare(b.Seq, a.Seq), cmp.Compare(b.ID, a.ID))
	})
}

func (g gqlSigns) Account(ctx context.Context, userID string) (account, error) {
	var out struct {
		User *struct {
			ID    string  `json:"id"`
			Email string  `json:"email"`
			Name  *string `json:"name"`
			Kind  string  `json:"kind"`
		} `json:"usersByID"`
	}
	if err := g.client.Mutation(ctx, signAccountDoc, map[string]any{"id": userID}, &out); err != nil {
		return account{}, fmt.Errorf("wiki: read your account: %w", err)
	}
	if out.User == nil {
		return account{}, errNoAccount
	}
	a := account{ID: out.User.ID, Email: out.User.Email, Kind: out.User.Kind}
	if out.User.Name != nil {
		a.Name = *out.User.Name
	}
	return a, nil
}

// signStoreError names the two server answers signing acts on: a schema with
// no WikiSignatures, and a unique constraint that stopped a row.
func signStoreError(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "unique violation on WikiSignatures"):
		return fmt.Errorf("%w (%v)", errSignConflict, err)
	case strings.Contains(msg, `Cannot query field "wikiSignatures"`),
		strings.Contains(msg, `Cannot query field "createWikiSignaturesBulk"`),
		strings.Contains(msg, `Unknown type "WikiSignatures`):
		return errSignaturesUnavailable
	}
	return fmt.Errorf("wiki: signature records: %w", err)
}

// commsMailer sends through the comms plugin's comms.send.
type commsMailer struct {
	url  string
	http *http.Client
}

// newCommsMailer builds the mailer for the server client talks to.
func newCommsMailer(client *plugin.Client) (*commsMailer, error) {
	u, err := url.Parse(client.Endpoint())
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("wiki: endpoint %q needs a scheme and host", client.Endpoint())
	}
	return &commsMailer{url: u.Scheme + "://" + u.Host + "/plugin/comms.send", http: client.HTTPClient(30 * time.Second)}, nil
}

func (m *commsMailer) Send(ctx context.Context, to, subject, text string) error {
	raw, err := json.Marshal(map[string]any{"to": []string{to}, "subject": subject, "text": text})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(plugin.AsSelf(ctx), http.MethodPost, m.url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("comms.send: server %d: %s", resp.StatusCode, strings.TrimSpace(string(payload)))
	}
	return nil
}
