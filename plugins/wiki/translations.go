package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/translate"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni/plugin"
)

// This file is the state of a wiki's translations (wiki.translations): for every page of
// the default language and every other language, whether there is a translation and
// whether it still says what the page says. translate_jobs.go makes them.

// The states of a translation.
const (
	translationCurrent = "current" // it says what the page says
	translationStale   = "stale"   // the page has changed since
	translationMissing = "missing" // there is none
	translationFailed  = "failed"  // the last try to translate it failed
)

// translating is what the server needs to translate and to tell how that stands.
type translating struct {
	// model answers a translation's questions; nil makes wiki.translate refuse.
	model translate.Model
	// store keeps what is known of translations; nil keeps it in memory only.
	store  translationStore
	memory translationMemory
	said   bool // that the table is missing

	jobs translateJobs

	timesMu sync.Mutex
	// times are when the files of a draft last changed, by draft, at one head.
	times map[string]timesAt
}

type timesAt struct {
	head  string
	files map[string]time.Time
}

// maxTimes is how many drafts' times are kept.
const maxTimes = 8

// timesOf is when the files of a draft ("" = published) last changed, nil when the store
// does not say.
func (s *server) timesOf(ctx context.Context, store backend.Store, draft string) map[string]time.Time {
	t, err := s.times(store)
	if err != nil {
		return nil
	}
	v, ok := backend.As[backend.Versions](store, backend.CapVersions)
	if !ok {
		return nil
	}
	head, err := v.Head(ctx)
	tr := &s.translations
	if err == nil {
		tr.timesMu.Lock()
		at, ok := tr.times[draft]
		tr.timesMu.Unlock()
		if ok && at.head == head {
			return at.files
		}
		var files map[string]time.Time
		if files, err = t.ChangedAll(ctx, draft); err == nil {
			tr.timesMu.Lock()
			defer tr.timesMu.Unlock()
			if tr.times == nil || len(tr.times) >= maxTimes {
				tr.times = map[string]timesAt{}
			}
			tr.times[draft] = timesAt{head, files}
			return files
		}
	}
	log.Printf("wiki: when the pages of %q changed: %v", draft, err)
	return nil
}

// translationsOf is the translations of one tree.
type translationsOf struct {
	l        validate.Languages
	versions map[string]string // every page, with its version
	times    map[string]time.Time
	memory   *translationMemory
}

// translationsIn reads the translations of a draft ("" = published).
func (s *server) translationsIn(ctx context.Context, draft string) (*translationsOf, backend.Store, error) {
	l := languagesOf(s.scope)
	if len(l.Codes) < 2 {
		return nil, nil, plugin.Refusef(plugin.CodeUnsupported, "wiki: this wiki has one language (WIKI_LANGUAGE_FOLDERS)")
	}
	versions, store, err := s.listedPages(ctx, draft)
	if err != nil {
		return nil, nil, err
	}
	s.recallTranslations(ctx)
	return &translationsOf{l: l, versions: versions, times: s.timesOf(ctx, store, draft), memory: &s.translations.memory}, store, nil
}

func (t *translationsOf) has(file string) bool { _, ok := t.versions[file]; return ok }

// guidancePath is where a language's guidance for the translator is.
func guidancePath(l validate.Languages, code string) string {
	return path.Join(l.Dir, code, "glossary_"+code+".md")
}

// isGuidance reports whether file is a language's guidance.
func isGuidance(l validate.Languages, file string) bool {
	_, code := l.Folder(file)
	return code != "" && strings.EqualFold(file, guidancePath(l, code))
}

// sources are the pages to translate: those in the default language's folder, sorted.
func (t *translationsOf) sources() []string {
	var out []string
	for file := range t.versions {
		if _, code := t.l.Folder(file); strings.EqualFold(code, t.l.Codes[0]) && !isGuidance(t.l, file) {
			out = append(out, file)
		}
	}
	slices.Sort(out)
	return out
}

// at is the translation of the page source in a language: where it is, or, with exists
// false, where it would go.
func (t *translationsOf) at(source, code string) (file string, exists bool) {
	if file := t.l.In(t.has, code, source); file != "" {
		return file, true
	}
	return translationPath(t.l, source, code), false
}

// translationPath is where the translation of source goes: the same place in the other
// language's folder, and a name that ends in the default language ends in the other one.
func translationPath(l validate.Languages, source, code string) string {
	folder, own := l.Folder(source)
	rest := strings.TrimPrefix(source, folder+"/")
	stem := strings.TrimSuffix(rest, ".md")
	for i, e := range validate.Endings(own) {
		if s, ok := strings.CutSuffix(stem, e); ok && path.Base(s) != "" && !strings.HasSuffix(s, "/") {
			endings := validate.Endings(code)
			stem = s + endings[min(i, len(endings)-1)]
			break
		}
	}
	return path.Join(l.Dir, code, stem+".md")
}

// state is how the translation of source at file stands.
//
// Where the plugin knows what the translation was made from, that decides. Otherwise it
// is stale when the page's last commit is newer than its own, and current where no times
// are known, as in the page's menu of languages (markOlder).
func (t *translationsOf) state(source, file string) string {
	if !t.has(file) {
		return translationMissing
	}
	if from, _ := t.memory.madeFrom(file, t.versions[file]); from != nil {
		if from[t.versions[source]] {
			return translationCurrent
		}
		return translationStale
	}
	if at, ok := t.times[file]; ok && at.Before(t.times[source]) {
		return translationStale
	}
	return translationCurrent
}

// translationOut is a page in one language, in wiki.translations.
type translationOut struct {
	Path  string `json:"path"`
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

// translatedPage is a page of the default language with its translations by language.
type translatedPage struct {
	Path         string                    `json:"path"`
	Translations map[string]translationOut `json:"translations"`
}

// translatedLanguage is a language with where its guidance is and how much of the wiki
// is in it. Pages counts the default language's pages.
type translatedLanguage struct {
	wikiLanguage
	Guidance    string `json:"guidance"`
	HasGuidance bool   `json:"has_guidance"`
	Pages       int    `json:"pages"`
	Missing     int    `json:"missing"`
	Stale       int    `json:"stale"`
	Failed      int    `json:"failed"`
}

// translationsOut is wiki.translations' answer.
type translationsOut struct {
	Draft     string               `json:"draft"`
	Languages []translatedLanguage `json:"languages"`
	Pages     []translatedPage     `json:"pages"`
	// Extra are the pages of another language that translate no page.
	Extra []pageLanguage `json:"extra"`
	// Model: the caller can have pages translated.
	Model bool `json:"model"`
}

// translationsHandler is wiki.translations.
//
// Request: { draft?, changed? }. With changed, only pages the draft changes are listed,
// and only those some translation of which is not current: what a person who is about to
// publish may want to translate first. Languages always counts the whole wiki.
// With rows it answers for the plugin's page: see translationRows.
//
// **Ensures:** the default language is the first of languages and in no page's
// translations; guidance files are no pages.
// **On error:** a wiki with one language, or an unknown draft.
func (s *server) translationsHandler(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft   string `json:"draft"`
		Changed bool   `json:"changed"`
		translationWindow
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	if req.Rows != "" && len(languagesOf(s.scope).Codes) < 2 {
		return json.Marshal(noTranslations())
	}
	t, _, err := s.translationsIn(ctx, draft)
	if err != nil {
		return nil, err
	}
	out := translationsOut{Draft: draft, Pages: []translatedPage{}, Extra: []pageLanguage{}, Model: s.canTranslate(ctx)}
	for _, lang := range wikiLanguages(t.l) {
		at := guidancePath(t.l, lang.Code)
		out.Languages = append(out.Languages, translatedLanguage{wikiLanguage: lang, Guidance: at, HasGuidance: t.has(at)})
	}
	failures := s.translations.jobs.failures(draft)
	taken := map[string]bool{}
	for _, source := range t.sources() {
		row := translatedPage{Path: source, Translations: map[string]translationOut{}}
		for i, code := range t.l.Codes {
			lang := &out.Languages[i]
			lang.Pages++
			if i == 0 {
				continue
			}
			file, _ := t.at(source, code)
			taken[file] = true
			tr := translationOut{Path: file, State: t.state(source, file)}
			if why, ok := failures[file]; ok && tr.State != translationCurrent {
				tr.State, tr.Error = translationFailed, why
			}
			switch tr.State {
			case translationMissing:
				lang.Missing++
			case translationStale:
				lang.Stale++
			case translationFailed:
				lang.Failed++
			}
			row.Translations[code] = tr
		}
		out.Pages = append(out.Pages, row)
	}
	for file := range t.versions {
		if _, code := t.l.Folder(file); code != "" && !strings.EqualFold(code, t.l.Codes[0]) && !taken[file] && !isGuidance(t.l, file) {
			out.Extra = append(out.Extra, pageLanguage{Code: pickLanguage(t.l, code), Path: file})
		}
	}
	slices.SortFunc(out.Extra, func(a, b pageLanguage) int { return cmp.Compare(a.Path, b.Path) })
	if req.Rows != "" {
		return json.Marshal(translationRows(out, req.translationWindow, t.has, s.translations.jobs.running(draft)))
	}
	if req.Changed {
		changed, err := s.changedSources(ctx, draft, t)
		if err != nil {
			return nil, err
		}
		out.Extra = []pageLanguage{}
		out.Pages = slices.DeleteFunc(out.Pages, func(p translatedPage) bool {
			if !changed[p.Path] {
				return true
			}
			for _, tr := range p.Translations {
				if tr.State != translationCurrent {
					return false
				}
			}
			return true
		})
	}
	return json.Marshal(out)
}

// changedSources are the default language's pages that draft adds or changes.
func (s *server) changedSources(ctx context.Context, draft string, t *translationsOf) (map[string]bool, error) {
	if draft == "" {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "wiki: only a draft has changes")
	}
	ch, err := s.changes(ctx, draft)
	if err != nil {
		return nil, fmt.Errorf("wiki: changes of draft %s: %w", draft, err)
	}
	out := map[string]bool{}
	for _, f := range ch.Files {
		if f.Status != "D" && strings.HasSuffix(f.Path, ".md") {
			out[f.Path] = true
		}
	}
	for file := range out {
		if _, code := t.l.Folder(file); !strings.EqualFold(code, t.l.Codes[0]) || isGuidance(t.l, file) {
			delete(out, file)
		}
	}
	return out, nil
}

// translationConfirm is wiki.translation.confirm: somebody read a page and its
// translation and found that they say the same, so the translation is current until one
// of them changes. Nothing is written to the wiki.
//
// Request: { draft?, paths } with the translations' paths. Answer: { confirmed }.
//
// **On error:** a path that is no translation of a page.
func (s *server) translationConfirm(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft string   `json:"draft"`
		Paths []string `json:"paths"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	t, _, err := s.translationsIn(ctx, draft)
	if err != nil {
		return nil, err
	}
	id, _ := plugin.IdentityFromContext(ctx)
	var rows []translationRow
	for _, file := range req.Paths {
		_, code := t.l.Folder(file)
		source := t.l.In(t.has, t.l.Codes[0], file)
		if !t.has(file) || code == "" || source == "" || source == file {
			return nil, plugin.Refusef(plugin.CodeNotFound, "wiki: %s translates no page", file)
		}
		rows = append(rows, translationRow{
			Path: file, Version: t.versions[file], SourcePath: source, SourceVersion: t.versions[source],
			How: howConfirmed, UserID: id.UserID,
		})
	}
	s.rememberTranslations(ctx, rows...)
	s.announce(draft, "", slices.Clone(req.Paths))
	return json.Marshal(map[string]int{"confirmed": len(rows)})
}

// guidanceStart is wiki.translation.guidance: it adds a language's guidance for the
// translator to a draft, for somebody to fill in. It is how a language is begun: its
// folder comes to be with it.
//
// Request: { lang, draft? }. Answer: { draft, path, created }: created is false where the
// language has guidance, and then draft is the one asked about.
//
// **On error:** a language that is not one of the wiki's (WIKI_LANGUAGE_FOLDERS).
func (s *server) guidanceStart(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Lang  string `json:"lang"`
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	t, _, err := s.translationsIn(ctx, draft)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(t.l.Codes, func(c string) bool { return strings.EqualFold(c, strings.TrimSpace(req.Lang)) })
	if i < 0 {
		return nil, plugin.Refusef(plugin.CodeUnsupported,
			"wiki: %q is not a language of this wiki: an administrator adds its folder to WIKI_LANGUAGE_FOLDERS first", req.Lang)
	}
	type answer struct {
		Draft   string `json:"draft"`
		Path    string `json:"path"`
		Created bool   `json:"created"`
	}
	at := guidancePath(t.l, t.l.Codes[i])
	if t.has(at) {
		return json.Marshal(answer{draft, at, false})
	}
	if draft == "" {
		if draft, err = s.translationDraft(ctx); err != nil {
			return nil, err
		}
	}
	none, text := "", translate.StarterGuidance(t.l.Codes[i])
	saved, err := s.saveFiles(ctx, saveJob{
		draft: draft, message: "Start the guidance for " + translate.LanguageName(t.l.Codes[i]),
		files: []fileSave{{path: at, source: &text, base: &none}},
	})
	if err != nil {
		return nil, err
	}
	switch saved.Status {
	case statusSaved, statusStale: // stale: the draft has it already
		return json.Marshal(answer{draft, at, saved.Status == statusSaved})
	}
	return nil, fmt.Errorf("wiki: %s was not saved: %s", at, saveRefusal(saved))
}

// saveRefusal is why a save wrote nothing, for a person.
func saveRefusal(out saveOutcome) string {
	switch out.Status {
	case statusStale:
		return "the page was changed in the meantime"
	case statusInvalid:
		var why []string
		for i, e := range out.NewErrors {
			if i == 3 {
				why = append(why, fmt.Sprintf("and %d more", len(out.NewErrors)-i))
				break
			}
			why = append(why, e.Message)
		}
		return strings.Join(why, "; ")
	}
	return "the draft kept changing"
}

// translationDraftName is the draft a person's translations go to when they name none:
// one for all, so that translating ten pages one by one makes one draft.
const translationDraftName = "Translations"

// translationDraft is the caller's draft of that name, made when there is none.
func (s *server) translationDraft(ctx context.Context) (string, error) {
	// Two requests at once must not make two.
	s.translations.jobs.draftMu.Lock()
	defer s.translations.jobs.draftMu.Unlock()
	id, _ := plugin.IdentityFromContext(ctx)
	rows, err := s.draftRows(ctx)
	if err != nil {
		return "", err
	}
	for _, d := range rows {
		if d.Details.Name == translationDraftName && isCreator(d.Details.Creator, id) {
			return d.ID, nil
		}
	}
	drafter, err := s.drafter()
	if err != nil {
		return "", err
	}
	d, err := drafter.CreateDraft(ctx, translationDraftName)
	if err != nil {
		return "", fmt.Errorf("wiki: create draft: %w", err)
	}
	s.announce(d.ID, "", nil)
	return d.ID, nil
}
