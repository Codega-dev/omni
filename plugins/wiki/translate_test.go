package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/translate"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni/plugin"
	"example.com/omni/plugin/ask"
)

// wordModel translates by a word list: enough of a model to follow a page through the
// real git plugin.
type wordModel struct {
	mu      sync.Mutex
	prompts []string
	// before runs ahead of each answer, for a test that wants to be in between or to fail.
	before func(prompt string) error
}

var portWords = map[string]*strings.Replacer{
	"German": strings.NewReplacer("Tides", "Gezeiten", "High water at noon", "Hochwasser am Mittag", "Low water at dusk", "Niedrigwasser in der Dämmerung",
		"Ring the bell", "Glocke läuten", "Harbour", "Hafen", "Moor at the pier", "Am Kai festmachen", "Buoys", "Bojen"),
	"French": strings.NewReplacer("Tides", "Marées", "High water at noon", "Pleine mer à midi", "Low water at dusk", "Basse mer au crépuscule",
		"Ring the bell", "Sonnez la cloche", "Harbour", "Port", "Moor at the pier", "Amarrez au quai", "Buoys", "Bouées"),
}

func (m *wordModel) Ask(ctx context.Context, prompt string) (string, error) {
	m.mu.Lock()
	m.prompts = append(m.prompts, prompt)
	before := m.before
	m.mu.Unlock()
	if before != nil {
		if err := before(prompt); err != nil {
			return "", err
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	words := portWords["German"]
	if strings.Contains(prompt, "into French") {
		words = portWords["French"]
	}
	if _, doc, ok := strings.Cut(prompt, "<<<DOCUMENT>>>\n"); ok {
		doc, _, _ = strings.Cut(doc, "\n<<<END_DOCUMENT>>>")
		return words.Replace(doc), nil
	}
	var out []string
	for _, part := range strings.Split(prompt, "TRANSLATE THIS")[2:] { // the rules name it once
		_, text, _ := strings.Cut(part, ":\n")
		text, _, _ = strings.Cut(text, "<<<PART_SEPARATOR>>>")
		text, _, _ = strings.Cut(text, "\n--- Part")
		out = append(out, words.Replace(strings.TrimRight(text, "\n")))
	}
	return strings.Join(out, "\n<<<PART_SEPARATOR>>>\n"), nil
}

func (m *wordModel) asked() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.prompts)
}

// memoryTranslations is translationStore as the table would be.
type memoryTranslations struct {
	mu   sync.Mutex
	rows []translationRow
}

func (m *memoryTranslations) All(context.Context, string) ([]translationRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.rows), nil
}

func (m *memoryTranslations) Add(_ context.Context, rows ...translationRow) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows = append(m.rows, rows...)
	return nil
}

var portScope = sign.Scope{ContentDir: "", DefaultLanguage: "en", Languages: []string{"en", "de", "fr"}}

// newPort is a wiki in three languages on a real repository.
func newPort(t *testing.T, files map[string]string) (*gitRig, *wordModel) {
	t.Helper()
	g := newGitRig(t, files)
	g.s.scope, g.s.signs.scope = portScope, portScope
	g.s.val = validate.NewEngine(gitValidateSource{at: g.s.gitAt}, validate.WithSchema(validateSchema()), validate.WithLanguages(languagesOf(portScope)))
	model := &wordModel{}
	g.s.translations.model, g.s.translations.store = model, &memoryTranslations{}
	return g, model
}

func signedIn(who plugin.Identity) context.Context {
	return plugin.WithCallerToken(as(who), "their-token")
}

// translateNow starts a job as ana and waits until it is over.
func translateNow(t *testing.T, s *server, req map[string]any) jobOut {
	t.Helper()
	var job jobOut
	if err := call(signedIn(ana), s.translateHandler, req, &job); err != nil {
		t.Fatal(err)
	}
	return finished(t, s, job)
}

func finished(t *testing.T, s *server, job jobOut) jobOut {
	t.Helper()
	if job.ID == "" {
		return job
	}
	q := &s.translations.jobs
	timer := time.AfterFunc(4*time.Minute, func() { q.mu.Lock(); defer q.mu.Unlock(); q.idle.Broadcast() })
	defer timer.Stop()
	start := time.Now()
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, j := range q.list {
		if j.out.ID != job.ID {
			continue
		}
		for {
			j.mu.Lock()
			out, over := j.out, !j.ended.IsZero() && j.out.Message != ""
			j.mu.Unlock()
			if over {
				return out
			}
			if time.Since(start) > 4*time.Minute-time.Second {
				t.Fatalf("the job does not end: %+v", out)
			}
			q.idle.Wait()
		}
	}
	t.Fatalf("no job %s", job.ID)
	return jobOut{}
}

// states are the translations of a draft that are not current, as "de/tides.md stale".
func states(t *testing.T, s *server, req map[string]any) string {
	t.Helper()
	var out translationsOut
	if err := call(as(ana), s.translationsHandler, req, &out); err != nil {
		t.Fatal(err)
	}
	var list []string
	for _, p := range out.Pages {
		for _, code := range slices.Sorted(maps.Keys(p.Translations)) {
			if tr := p.Translations[code]; tr.State != translationCurrent {
				list = append(list, tr.Path+" "+tr.State)
			}
		}
	}
	return strings.Join(list, ", ")
}

func (g *gitRig) inDraft(t *testing.T, draft, path string) string {
	t.Helper()
	return g.show("garnish-draft/"+draft, path)
}

const (
	tidesEN = "---\ntitle: Tides\n---\n\nHigh water at noon.\n\nLow water at dusk.\n"
	tidesDE = "---\ntitle: Gezeiten\n---\n\nHochwasser am Mittag.\n\nNiedrigwasser in der Dämmerung.\n"
)

func TestTranslate_MissingPagesGoToTheCallersDraft(t *testing.T) {
	t.Parallel()
	g, model := newPort(t, map[string]string{
		"en/tides.md": tidesEN, "en/harbour/_index.md": page("Harbour", "Moor at the pier."), "de/tides.md": tidesDE,
		"en/glossary_en.md": page("Guidance", "None."),
	})
	if got, want := states(t, g.s, nil), "de/harbour/_index.md missing, fr/harbour/_index.md missing, fr/tides.md missing"; got != want {
		t.Fatalf("states %q, want %q", got, want)
	}
	job := translateNow(t, g.s, map[string]any{"only": "missing"})
	if job.State != jobDone || job.Total != 3 || job.Done != 3 || len(job.Saved) != 3 || len(job.Failed)+len(job.Review) != 0 || job.Message != "3 pages translated" {
		t.Fatalf("job %+v", job)
	}
	if model.asked() != 3 {
		t.Errorf("the model was asked %d times", model.asked())
	}
	if got := g.inDraft(t, job.Draft, "fr/tides.md"); got != "---\ntitle: Marées\n---\n\nPleine mer à midi.\n\nBasse mer au crépuscule.\n" {
		t.Errorf("fr/tides.md is\n%s", got)
	}
	if got := states(t, g.s, map[string]any{"draft": job.Draft}); got != "" {
		t.Errorf("in the draft still %q", got)
	}
	if got := states(t, g.s, nil); got == "" {
		t.Error("the published pages changed without a publish")
	}
	// The next one goes to the same draft, and one that has nothing to do makes none.
	if again := translateNow(t, g.s, map[string]any{"pages": []string{"de/tides.md"}}); again.Draft != job.Draft {
		t.Errorf("a second draft %q", again.Draft)
	}
	if none := translateNow(t, g.s, map[string]any{"draft": job.Draft, "only": "stale"}); none.ID != "" || none.State != jobDone || !strings.HasPrefix(none.Message, "Nothing to translate") {
		t.Errorf("nothing to do: %+v", none)
	}
	d, err := g.s.detailsOf(t.Context(), job.Draft)
	if err != nil || d.Name != "Translations" || d.Creator != ana.Email {
		t.Errorf("draft %+v, %v", d, err)
	}
}

// TestContentFolder_Translations: with the pages in a folder of the repository, no answer
// names that folder and everything asked of the git plugin is in it.
func TestContentFolder_Translations(t *testing.T) {
	t.Parallel()
	g := newGitRigIn(t, portDir, map[string]string{
		portDir + "/en/tides.md": page("Tides", "High water at noon.\n\n![Quay](images/quay.png)"), portDir + "/en/images/quay.png": "quay",
		portDir + "/en/ropes.md": page("Ropes", "Coil them."), portDir + "/de/ropes.md": page("Taue", "Aufrollen."),
		"en/stray.md": page("Stray", "None of the wiki's."),
	})
	a := &asked{}
	a.watch(g)
	scope := sign.Scope{DefaultLanguage: "en", Languages: []string{"en", "de"}} // from the wiki's root, as config.go makes it
	g.s.scope, g.s.signs.scope = scope, scope
	g.s.val = validate.NewEngine(gitValidateSource{at: g.s.gitAt}, validate.WithSchema(validateSchema()), validate.WithLanguages(languagesOf(scope)))
	g.s.translations.model, g.s.translations.store = &wordModel{}, &memoryTranslations{}

	ask := func(fn plugin.HandleFunc, req map[string]any, want string) {
		t.Helper()
		var out json.RawMessage
		if err := call(signedIn(ana), fn, req, &out); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(out), portDir) || strings.Contains(string(out), "stray") || !strings.Contains(string(out), want) {
			t.Errorf("answers %s, want %s in it, and nothing of the repository", out, want)
		}
	}
	ask(g.s.translationsHandler, nil, `{"path":"de/tides.md","state":"missing"}`)
	ask(g.s.guidanceStart, map[string]any{"lang": "de"}, `"path":"de/glossary_de.md"`)
	job := translateNow(t, g.s, map[string]any{"pages": []string{"en/tides.md"}})
	if !slices.Equal(job.Saved, []string{"de/tides.md"}) {
		t.Fatalf("job %+v", job)
	}
	ask(g.s.translateStatus, nil, `"saved":["de/tides.md"]`)
	ask(g.s.translateCancel, map[string]any{"job": job.ID}, `"state":"done"`)
	ask(g.s.translationConfirm, map[string]any{"draft": job.Draft, "paths": []string{"de/ropes.md"}}, `1`)
	if got := g.inDraft(t, job.Draft, portDir+"/de/tides.md"); !strings.Contains(got, "Gezeiten") {
		t.Errorf("the translation is\n%s", got)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, p := range a.paths {
		if !strings.HasPrefix(p, portDir+"/") && (!backend.IsRepoFolder(p) || strings.HasSuffix(p, ".md")) {
			t.Errorf("the git plugin was asked about %s", p)
		}
	}
}

func TestTranslate_ChangedPageIsUpdatedAndWordsOfPeopleStay(t *testing.T) {
	t.Parallel()
	g, model := newPort(t, map[string]string{"en/tides.md": tidesEN, "de/tides.md": tidesDE, "fr/tides.md": page("Marées", "Pleine mer à midi.\n\nBasse mer au crépuscule.")})
	// Somebody wrote the German by hand, in their own words, and only then the page
	// changes, in a draft.
	time.Sleep(1100 * time.Millisecond) // commits have whole seconds
	g.push(t, "Better German", map[string]string{"de/tides.md": strings.Replace(tidesDE, "Hochwasser am Mittag", "Mittags läuft es auf", 1)})
	g.pull(t)
	time.Sleep(1100 * time.Millisecond)
	g.draft(t, map[string]string{"en/tides.md": strings.Replace(tidesEN, "Low water at dusk.", "Low water at dusk. Ring the bell.", 1)})

	want := "de/tides.md stale, fr/tides.md stale"
	for _, req := range []map[string]any{{"draft": "sop"}, {"draft": "sop", "changed": true}} {
		if got := states(t, g.s, req); got != want {
			t.Fatalf("%v: %q, want %q", req, got, want)
		}
	}
	job := translateNow(t, g.s, map[string]any{"draft": "sop", "changed": true, "languages": []string{"de"}})
	if job.Draft != "sop" || len(job.Saved) != 1 {
		t.Fatalf("job %+v", job)
	}
	if got := g.inDraft(t, "sop", "de/tides.md"); !strings.Contains(got, "Mittags läuft es auf.") || !strings.Contains(got, "Dämmerung. Glocke läuten.") {
		t.Errorf("the update is\n%s", got)
	}
	if strings.Contains(model.prompts[0], "<<<DOCUMENT>>>") {
		t.Error("the whole page was sent for one paragraph")
	}
	if got := states(t, g.s, map[string]any{"draft": "sop", "changed": true}); got != "fr/tides.md stale" {
		t.Errorf("after: %q", got)
	}
}

// TestTranslate_RemembersWhatItTranslated: times alone would call a translation current
// that was saved after a change of the page it does not know.
func TestTranslate_RemembersWhatItTranslated(t *testing.T) {
	t.Parallel()
	g, model := newPort(t, map[string]string{"en/tides.md": tidesEN})
	first := true
	model.before = func(string) error {
		if first {
			first = false
			time.Sleep(1100 * time.Millisecond)
			var out saveOut
			text := strings.Replace(tidesEN, "at noon", "at noon. Ring the bell", 1)
			return call(as(ben), g.s.saveMany, map[string]any{"draft": "sop", "message": "More", "files": []map[string]any{{"path": "en/tides.md", "source": text}}}, &out)
		}
		return nil
	}
	g.draft(t, map[string]string{"en/buoys.md": page("Buoys", "")})
	job := translateNow(t, g.s, map[string]any{"draft": "sop", "pages": []string{"en/tides.md"}, "languages": []string{"de"}})
	if len(job.Saved) != 1 {
		t.Fatalf("job %+v", job)
	}
	want := "de/buoys.md missing, fr/buoys.md missing, de/tides.md stale, fr/tides.md missing"
	if got := states(t, g.s, map[string]any{"draft": "sop"}); got != want {
		t.Errorf("states %q, want %q", got, want)
	}
	// A new process knows it from the table.
	two := &server{src: g.s.src, gitAt: g.s.gitAt, val: g.s.val, scope: g.s.scope}
	two.translations.store = g.s.translations.store
	if err := two.reload(); err != nil {
		t.Fatal(err)
	}
	if got := states(t, two, map[string]any{"draft": "sop"}); got != want {
		t.Errorf("after a restart: %q", got)
	}
	job = translateNow(t, g.s, map[string]any{"draft": "sop", "pages": []string{"de/tides.md"}})
	if len(job.Saved) != 1 || !strings.Contains(g.inDraft(t, "sop", "de/tides.md"), "am Mittag. Glocke läuten.") {
		t.Errorf("job %+v:\n%s", job, g.inDraft(t, "sop", "de/tides.md"))
	}
}

func TestTranslation_ConfirmedByAPersonIsCurrent(t *testing.T) {
	t.Parallel()
	g, _ := newPort(t, map[string]string{"en/tides.md": tidesEN, "de/tides.md": tidesDE})
	time.Sleep(1100 * time.Millisecond)
	// A setting that says nothing to a reader.
	g.draft(t, map[string]string{"en/tides.md": strings.Replace(tidesEN, "title: Tides\n", "title: Tides\nweight: 3\n", 1)})
	if got := states(t, g.s, map[string]any{"draft": "sop"}); got != "de/tides.md stale, fr/tides.md missing" {
		t.Fatalf("before: %q", got)
	}
	var out map[string]int
	if err := call(as(ana), g.s.translationConfirm, map[string]any{"draft": "sop", "paths": []string{"de/tides.md"}}, &out); err != nil || out["confirmed"] != 1 {
		t.Fatalf("%v, %v", out, err)
	}
	if got := states(t, g.s, map[string]any{"draft": "sop"}); got != "fr/tides.md missing" {
		t.Errorf("after: %q", got)
	}
	if err := call(as(ana), g.s.translationConfirm, map[string]any{"draft": "sop", "paths": []string{"en/tides.md"}}, nil); codeOf(err) != plugin.CodeNotFound {
		t.Errorf("the page itself: %v", err)
	}
}

func TestTranslate_FindingsAreCommentsUntilTheNextTranslation(t *testing.T) {
	t.Parallel()
	g, _ := newPort(t, map[string]string{
		"en/tides.md": page("Tides", "High water at noon.\n\nThe keeper of the lamp writes the hours of the night into a **book** by the door."),
	})
	job := translateNow(t, g.s, map[string]any{"languages": []string{"de"}})
	if len(job.Saved) != 1 || len(job.Review) != 1 || job.Message != "1 page translated, 1 page to review" {
		t.Fatalf("job %+v", job)
	}
	read := func() revOut {
		var out revOut
		if err := call(as(cam), g.s.reviewRead, map[string]any{"draft": job.Draft, "path": "de/tides.md"}, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := read()
	raw, _ := json.Marshal(first)
	if !strings.Contains(string(raw), "Translation check: this paragraph is the same as in the source") || !strings.Contains(string(raw), `"quote":"The keeper of the lamp`) ||
		strings.Contains(string(raw), `"block":"doc"`) {
		t.Errorf("review %s", raw)
	}
	// Publishing does not wait for it.
	if gate, err := g.s.suggestionsGate(t.Context(), job.Draft); gate != nil || err != nil {
		t.Errorf("the gate: %+v, %v", gate, err)
	}
	// The same page in better words: the old finding goes.
	g.s.translations.model = translate.ModelFunc(func(_ context.Context, p string) (string, error) {
		_, doc, _ := strings.Cut(p, "<<<DOCUMENT>>>\n")
		doc, _, _ = strings.Cut(doc, "\n<<<END_DOCUMENT>>>")
		return strings.NewReplacer("Tides", "Gezeiten", "High water at noon", "Hochwasser am Mittag",
			"The keeper of the lamp writes the hours of the night into a **book** by the door", "Der Wärter schreibt die Stunden der Nacht in ein **Buch** an der Tür").Replace(doc), nil
	})
	var out saveOut
	if err := call(as(ana), g.s.saveMany, map[string]any{"draft": job.Draft, "message": "Start over", "deletes": []map[string]any{{"path": "de/tides.md"}}}, &out); err != nil || out.Status != statusSaved {
		t.Fatalf("%+v, %v", out, err)
	}
	if again := translateNow(t, g.s, map[string]any{"draft": job.Draft, "languages": []string{"de"}}); len(again.Saved) != 1 || len(again.Review) != 0 {
		t.Fatalf("again: %+v", again)
	}
	if raw, _ := json.Marshal(read()); strings.Contains(string(raw), "Translation check") {
		t.Errorf("an old finding stayed: %s", raw)
	}
}

func TestTranslate_PicturesComeAlong(t *testing.T) {
	t.Parallel()
	g, _ := newPort(t, map[string]string{
		"en/port/tides.md":        page("Tides", "![](images/pier.png)\n\n![](/images/shared.png)"),
		"en/port/images/pier.png": "\x89PNG pier", "static/images/shared.png": "\x89PNG shared",
	})
	job := translateNow(t, g.s, map[string]any{"languages": []string{"de"}})
	if len(job.Saved) != 1 || len(job.Review) != 0 {
		t.Fatalf("job %+v", job)
	}
	if got := g.inDraft(t, job.Draft, "de/port/images/pier.png"); got != "\x89PNG pier" {
		t.Errorf("the picture is %q", got)
	}
}

func TestTranslate_CancelSavesNothingMore(t *testing.T) {
	t.Parallel()
	g, model := newPort(t, map[string]string{"en/tides.md": tidesEN, "en/buoys.md": page("Buoys", "High water at noon.")})
	inside, release := make(chan bool, 8), make(chan bool)
	model.before = func(string) error { inside <- true; <-release; return nil }
	var job, queued jobOut
	if err := call(signedIn(ana), g.s.translateHandler, map[string]any{"languages": []string{"de"}}, &job); err != nil {
		t.Fatal(err)
	}
	<-inside
	if err := call(signedIn(ana), g.s.translateHandler, map[string]any{"languages": []string{"fr"}, "draft": job.Draft}, &queued); err != nil {
		t.Fatal(err)
	}
	if queued.State != jobQueued {
		t.Errorf("a second job of the draft is %s", queued.State)
	}
	for _, id := range []string{job.ID, queued.ID} {
		var out jobOut
		if err := call(as(ben), g.s.translateCancel, map[string]any{"job": id}, &out); err != nil || out.State != jobCancelled {
			t.Fatalf("%+v, %v", out, err)
		}
	}
	close(release)
	job = finished(t, g.s, job)
	if job.State != jobCancelled || len(job.Saved)+len(job.Failed) != 0 || job.Message != "nothing was translated before it stopped" {
		t.Errorf("job %+v", job)
	}
	if got := g.inDraft(t, job.Draft, "de/tides.md"); got != "" {
		t.Errorf("saved after the cancel:\n%s", got)
	}
	// The draft is free again, and the queued one never asks.
	asked := model.asked()
	model.mu.Lock()
	model.before = nil
	model.mu.Unlock()
	if again := translateNow(t, g.s, map[string]any{"draft": job.Draft, "languages": []string{"de"}}); len(again.Saved) != 2 {
		t.Errorf("again: %+v", again)
	}
	if model.asked() != asked+2 {
		t.Errorf("asked %d times more, want 2", model.asked()-asked)
	}
}

func TestTranslate_FailuresShowAndDoNotStopTheRest(t *testing.T) {
	t.Parallel()
	g, model := newPort(t, map[string]string{"en/tides.md": tidesEN, "en/buoys.md": page("Buoys", "High water at noon.")})
	model.before = func(p string) error {
		if strings.Contains(p, "Buoys") {
			return errors.New("the page is too long for the model")
		}
		return nil
	}
	job := translateNow(t, g.s, map[string]any{"languages": []string{"de"}})
	if len(job.Saved) != 1 || len(job.Failed) != 1 || job.Failed[0].Path != "de/buoys.md" || !strings.Contains(job.Failed[0].Message, "too long") {
		t.Fatalf("job %+v", job)
	}
	if got := states(t, g.s, map[string]any{"draft": job.Draft}); got != "de/buoys.md failed, fr/buoys.md missing, fr/tides.md missing" {
		t.Errorf("states %q", got)
	}
	// What every page would get ends the job.
	model.before = func(string) error { return &ask.Stop{Err: errors.New("the quota is spent")} }
	job = translateNow(t, g.s, map[string]any{"languages": []string{"fr"}, "draft": job.Draft})
	if job.State != jobCancelled || job.Stopped != "the quota is spent" || len(job.Failed) != 0 {
		t.Errorf("job %+v", job)
	}
	model.before = nil
	translateNow(t, g.s, map[string]any{"draft": job.Draft, "only": "stale"})
	if got := states(t, g.s, map[string]any{"draft": job.Draft}); got != "" {
		t.Errorf("in the end %q", got)
	}
}

func TestTranslate_Refuses(t *testing.T) {
	g, _ := newPort(t, map[string]string{"en/tides.md": tidesEN, "loose.md": page("Loose", ""), "en/glossary_en.md": page("Guidance", "")})
	for name, c := range map[string]struct {
		ctx  context.Context
		req  map[string]any
		code string
	}{
		"nobody signed in":           {as(ana), map[string]any{}, plugin.CodeNotAllowed},
		"the default language":       {signedIn(ana), map[string]any{"languages": []string{"en"}}, plugin.CodeUnsupported},
		"an unknown language":        {signedIn(ana), map[string]any{"languages": []string{"it"}}, plugin.CodeUnsupported},
		"a page of no language":      {signedIn(ana), map[string]any{"pages": []string{"loose.md"}}, plugin.CodeNotFound},
		"the guidance":               {signedIn(ana), map[string]any{"pages": []string{"en/glossary_en.md"}}, plugin.CodeNotFound},
		"an only that is none":       {signedIn(ana), map[string]any{"only": "red"}, plugin.CodeUnsupported},
		"what no draft has: changes": {signedIn(ana), map[string]any{"changed": true}, plugin.CodeUnsupported},
	} {
		if err := call(c.ctx, g.s.translateHandler, c.req, nil); codeOf(err) != c.code {
			t.Errorf("%s: %v, want %s", name, err, c.code)
		}
	}
	g.s.translations.model = nil
	if err := call(signedIn(ana), g.s.translateHandler, nil, nil); codeOf(err) != plugin.CodeUnsupported {
		t.Errorf("without a model: %v", err)
	}
	g.s.scope = sign.Scope{}
	if err := call(as(ana), g.s.translationsHandler, nil, nil); codeOf(err) != plugin.CodeUnsupported {
		t.Errorf("one language: %v", err)
	}
}

func TestGuidance_StartsALanguage(t *testing.T) {
	t.Parallel()
	g, model := newPort(t, map[string]string{"en/tides.md": tidesEN, "fr/glossary_fr.md": page("Consignes", "Vouvoyez.")})
	var got struct {
		Draft, Path string
		Created     bool
	}
	if err := call(as(ana), g.s.guidanceStart, map[string]any{"lang": "de"}, &got); err != nil || !got.Created || got.Path != "de/glossary_de.md" {
		t.Fatalf("%+v, %v", got, err)
	}
	text := g.inDraft(t, got.Draft, got.Path)
	if !strings.Contains(text, "| Term | German | Notes |") {
		t.Errorf("guidance:\n%s", text)
	}
	if rules := translate.ParseRules(text, "de"); len(rules.Terms)+len(rules.Forbidden)+len(rules.Names) != 0 || rules.KeepItalics || rules.Register != "formal" {
		t.Errorf("an empty form says %+v", rules)
	}
	if err := call(as(ana), g.s.guidanceStart, map[string]any{"lang": "fr"}, &got); err != nil || got.Created || got.Draft != "" {
		t.Errorf("one that is there: %+v, %v", got, err)
	}
	if err := call(as(ana), g.s.guidanceStart, map[string]any{"lang": "it"}, nil); codeOf(err) != plugin.CodeUnsupported || !strings.Contains(err.Error(), "WIKI_LANGUAGE_FOLDERS") {
		t.Errorf("one the wiki does not have: %v", err)
	}
	if got := states(t, g.s, nil); got != "de/tides.md missing, fr/tides.md missing" {
		t.Errorf("guidance counts as a page: %q", got)
	}
	translateNow(t, g.s, map[string]any{"languages": []string{"fr"}})
	if !strings.Contains(model.prompts[0], "Vouvoyez.") {
		t.Error("the model did not get the guidance")
	}
}

func TestTranslationPath(t *testing.T) {
	l := validate.Languages{Dir: "docs", Codes: []string{"en_US", "de", "pt_BR"}}
	for source, want := range map[string]string{
		"docs/en_US/tides.md":            "docs/pt_BR/tides.md",
		"docs/en_US/port/tides-en_US.md": "docs/pt_BR/port/tides-pt_BR.md",
		"docs/en_US/port/tides-en-US.md": "docs/pt_BR/port/tides-pt-BR.md",
		"docs/en_US/a-en_US/notes.md":    "docs/pt_BR/a-en_US/notes.md",
		"docs/en_US/a-en_US-b.md":        "docs/pt_BR/a-en_US-b.md",
		"docs/en_US/_index.md":           "docs/pt_BR/_index.md",
	} {
		if got := translationPath(l, source, "pt_BR"); got != want {
			t.Errorf("%s goes to %s, want %s", source, got, want)
		}
	}
	if got := translationPath(l, "docs/en_US/tides-en-US.md", "de"); got != "docs/de/tides-de.md" {
		t.Errorf("got %s", got)
	}
}

var _ backend.Times = (*backend.GitContentSource)(nil)
