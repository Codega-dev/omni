package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"

	"example.com/omni/plugin"
)

// This file is what the wiki remembers of its translations: which version of a page a
// translation says the same as. Times of commits only guess that: a page changed on one
// draft while another draft translates it is older than a translation that does not know
// the change.

// How a translation came to be known as up to date.
const (
	howTranslated = "translated" // a model translated it
	howConfirmed  = "confirmed"  // somebody read both
)

// translationRow is one row of WikiTranslations (wiki.dsl says what each column is).
type translationRow struct {
	Repo          string `json:"repo"`
	Path          string `json:"path"`
	Version       string `json:"version"`
	SourcePath    string `json:"sourcePath"`
	SourceVersion string `json:"sourceVersion"`
	How           string `json:"how"`
	UserID        string `json:"userId,omitempty"`
}

// translationStore keeps translation rows.
type translationStore interface {
	// All lists every row of repo, oldest first.
	All(ctx context.Context, repo string) ([]translationRow, error)
	// Add adds rows. One that is there already is no error.
	Add(ctx context.Context, rows ...translationRow) error
}

// errTranslationsUnavailable means the server has no WikiTranslations table: the
// operator has not applied the wiki plugin's schema. Nothing stops for that.
var errTranslationsUnavailable = errors.New("wiki: translations are not remembered: an operator must apply the wiki plugin's schema first")

// The GraphQL documents. Each is a whole constant, so the root module's
// TestWikiTranslationDocuments can check them against the real schema.
const (
	translationRowsDoc = `query($filter: WikiTranslationsFilter!, $limit: Int!, $offset: Int!) { wikiTranslations(filter: $filter, orderBy: [{field: CREATED_AT, direction: ASC}, {field: ID, direction: ASC}], limit: $limit, offset: $offset) { repo path version sourcePath sourceVersion how userId } }`

	translationInsertDoc = `mutation($input: WikiTranslationsCreateInput!) { createWikiTranslations(input: $input) { id } }`
)

// gqlTranslations is translationStore over the server's generated API, with the
// plugin's own key.
type gqlTranslations struct{ client *plugin.Client }

func (g gqlTranslations) All(ctx context.Context, repo string) ([]translationRow, error) {
	const page = 1000
	var all []translationRow
	for {
		var out struct {
			Rows []translationRow `json:"wikiTranslations"`
		}
		vars := map[string]any{"filter": map[string]any{"repo": map[string]any{"_eq": repo}}, "limit": page, "offset": len(all)}
		if err := g.client.Mutation(ctx, translationRowsDoc, vars, &out); err != nil {
			return nil, translationStoreError(err)
		}
		all = append(all, out.Rows...)
		if len(out.Rows) < page {
			return all, nil
		}
	}
}

func (g gqlTranslations) Add(ctx context.Context, rows ...translationRow) error {
	for _, r := range rows {
		err := g.client.Mutation(ctx, translationInsertDoc, map[string]any{"input": r}, nil)
		if err != nil && !strings.Contains(err.Error(), "unique violation on WikiTranslations") {
			return translationStoreError(err)
		}
	}
	return nil
}

func translationStoreError(err error) error {
	msg := err.Error()
	for _, missing := range []string{`Cannot query field "wikiTranslations"`, `Cannot query field "createWikiTranslations"`, `Unknown type "WikiTranslations`} {
		if strings.Contains(msg, missing) {
			return errTranslationsUnavailable
		}
	}
	return fmt.Errorf("wiki: translation records: %w", err)
}

// translationMemory is the rows as the plugin last knew them: read once, and its own
// added as it writes them. It alone writes them.
type translationMemory struct {
	mu   sync.Mutex
	read bool
	// known holds, for a version of a translation, the versions of the page it says the
	// same as; last, for a translation's path, the row added last.
	known map[[2]string]map[string]bool
	last  map[string]translationRow
}

func (m *translationMemory) put(rows ...translationRow) {
	if m.known == nil {
		m.known, m.last = map[[2]string]map[string]bool{}, map[string]translationRow{}
	}
	for _, r := range rows {
		key := [2]string{r.Path, r.Version}
		if m.known[key] == nil {
			m.known[key] = map[string]bool{}
		}
		m.known[key][r.SourceVersion] = true
		m.last[r.Path] = r
	}
}

// madeFrom are the versions of the page that the translation at path, in this version, is
// known to say the same as, nil when nothing is known; and last is the version of the
// page that any version of the translation was last known to say the same as.
func (m *translationMemory) madeFrom(path, version string) (from map[string]bool, last string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.known[[2]string{path, version}], m.last[path].SourceVersion
}

// recallTranslations reads the rows, the first time and after a failure.
func (s *server) recallTranslations(ctx context.Context) {
	m := &s.translations.memory
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.read || s.translations.store == nil {
		return
	}
	rows, err := s.translations.store.All(plugin.AsSelf(ctx), s.signs.repo)
	if err != nil {
		if !errors.Is(err, errTranslationsUnavailable) || !s.translations.said {
			s.translations.said = true
			log.Printf("wiki: %v", err)
		}
		return
	}
	m.read = true
	m.put(rows...)
}

// rememberTranslations adds rows. A failure is logged: it costs a mark, and translating
// again finds nothing to do.
func (s *server) rememberTranslations(ctx context.Context, rows ...translationRow) {
	s.recallTranslations(ctx)
	for i := range rows {
		rows[i].Repo = s.signs.repo
	}
	m := &s.translations.memory
	m.mu.Lock()
	m.put(rows...)
	m.mu.Unlock()
	if s.translations.store == nil {
		return
	}
	if err := s.translations.store.Add(plugin.AsSelf(ctx), rows...); err != nil && !errors.Is(err, errTranslationsUnavailable) {
		log.Printf("wiki: %v", err)
	}
}
