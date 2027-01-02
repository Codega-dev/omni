package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/translate"
	"example.com/omni/plugin"
	"example.com/omni/plugin/ask"
)

// This file makes translations: wiki.translate starts a job, which asks the model page by
// page and saves each translation to a draft as it is done, the way a person's save
// would be (saveFiles). What was saved stays when a job is cancelled, fails or is cut
// short by a restart, and starting the same job again goes on with the rest.
//
// Jobs live in memory: a job runs as the person who started it, whose sign-in ends with
// the process (and after an hour), so there is nothing to go on with after a restart.

const (
	// maxTranslating is how many pages all jobs together have at the model at once.
	maxTranslating = 8
	// jobKept is how long a finished job is still answered.
	jobKept = time.Hour
	// maxJobPages bounds one job.
	maxJobPages = 5000
)

// The states of a job.
const (
	jobQueued    = "queued"
	jobRunning   = "running"
	jobDone      = "done"
	jobCancelled = "cancelled"
)

// pageProblem is a translation that failed, or that somebody should look at.
type pageProblem struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// jobOut is a job, in the answers of wiki.translate and wiki.translate.status.
type jobOut struct {
	ID    string `json:"id"`
	Draft string `json:"draft"`
	// By is who started it, by their account's id.
	By    string `json:"by"`
	State string `json:"state"`
	// Total is how many translations the job is to make and Done how many of them are
	// over, one way or another.
	Total int `json:"total"`
	Done  int `json:"done"`
	// Now are the translations being made.
	Now []string `json:"now,omitempty"`
	// Saved were written to the draft; Unchanged were found to need nothing.
	Saved     []string      `json:"saved,omitempty"`
	Unchanged []string      `json:"unchanged,omitempty"`
	Failed    []pageProblem `json:"failed,omitempty"`
	// Review are saved translations with something for a person to look at, which the
	// draft's review has at the place in the text.
	Review []pageProblem `json:"review,omitempty"`
	// Stopped is why the job ended early, for the person.
	Stopped string `json:"stopped,omitempty"`
	// Message sums up a finished job.
	Message string `json:"message,omitempty"`
}

// translateJob is a job and what it works on.
type translateJob struct {
	mu     sync.Mutex
	out    jobOut
	tasks  []translateTask
	ended  time.Time // zero until it is over
	read   bool      // who started it has put its end away, in the page of the languages
	ctx    context.Context
	cancel context.CancelFunc
}

// translateTask is one page into one language.
type translateTask struct{ source, file, code string }

// snapshot is the job as it stands.
func (j *translateJob) snapshot() jobOut {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := j.out
	out.Now, out.Saved, out.Unchanged = slices.Clone(out.Now), slices.Clone(out.Saved), slices.Clone(out.Unchanged)
	out.Failed, out.Review = slices.Clone(out.Failed), slices.Clone(out.Review)
	return out
}

func (j *translateJob) update(fn func(*jobOut)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	fn(&j.out)
}

// translateJobs are the jobs of this process.
type translateJobs struct {
	mu   sync.Mutex
	list []*translateJob
	// slots holds a token for each page at the model.
	slots chan struct{}
	// draftMu is held while a person's own draft is looked for or made.
	draftMu sync.Mutex
	// idle is signalled whenever a job ends, for tests.
	idle *sync.Cond
}

// add queues a job, and starts it if its draft has no other.
func (q *translateJobs) add(j *translateJob, run func(*translateJob)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.slots == nil {
		q.slots, q.idle = make(chan struct{}, maxTranslating), sync.NewCond(&q.mu)
	}
	q.reap()
	q.list = append(q.list, j)
	q.next(j.out.Draft, run)
}

// next starts the first waiting job of a draft that has none running: two jobs in one
// draft would write the same pages.
//
// **Requires:** q.mu is held.
func (q *translateJobs) next(draft string, run func(*translateJob)) {
	for _, j := range q.list {
		out := j.snapshot()
		if out.Draft != draft {
			continue
		}
		if out.State == jobRunning {
			return
		}
		if out.State != jobQueued {
			continue
		}
		j.update(func(o *jobOut) { o.State = jobRunning })
		go func() {
			run(j)
			j.cancel()
			q.mu.Lock()
			defer q.mu.Unlock()
			q.next(draft, run)
			q.idle.Broadcast()
		}()
		return
	}
}

// reap forgets jobs that ended long ago.
//
// **Requires:** q.mu is held.
func (q *translateJobs) reap() {
	q.list = slices.DeleteFunc(q.list, func(j *translateJob) bool {
		j.mu.Lock()
		defer j.mu.Unlock()
		return !j.ended.IsZero() && time.Since(j.ended) > jobKept
	})
}

// of are the jobs of a draft, or all with draft nil, oldest first.
func (q *translateJobs) of(draft *string) []*translateJob {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.reap()
	var out []*translateJob
	for _, j := range q.list {
		if draft == nil || j.out.Draft == *draft { // Draft never changes
			out = append(out, j)
		}
	}
	return out
}

func (q *translateJobs) find(id string) *translateJob {
	for _, j := range q.of(nil) {
		if j.out.ID == id {
			return j
		}
	}
	return nil
}

// failures are the translations of a draft that failed when they were last tried, with
// the reason.
func (q *translateJobs) failures(draft string) map[string]string {
	out := map[string]string{}
	for _, j := range q.of(&draft) {
		job := j.snapshot()
		for _, done := range [][]string{job.Saved, job.Unchanged} {
			for _, file := range done {
				delete(out, file)
			}
		}
		for _, f := range job.Failed {
			out[f.Path] = f.Message
		}
	}
	return out
}

// translateHandler is wiki.translate: it starts a job.
//
// Request:
//
//	{ draft?, pages? | folder? | changed?, languages?, only? }
//
// pages are paths; a translation's path means the page it translates, into its own
// language unless languages says others. folder is a folder of the default language.
// changed means the pages the draft changes. With none of the three it is every page.
// languages are codes, by default all but the default language. only is "missing" (no
// translation yet), "stale" (those, and the ones that are not current), or "" for all
// that is asked for.
//
// Without a draft the translations go to the caller's draft "Translations".
//
// Answer: the job (jobOut). With nothing to do it is done at once, says so in message
// and has no id, and no draft is made.
//
// **On error:** no model, no caller to ask it as, a wiki with one language, a page that
// is none, or an unknown language or draft.
func (s *server) translateHandler(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft     string   `json:"draft"`
		Pages     []string `json:"pages"`
		Folder    string   `json:"folder"`
		Changed   bool     `json:"changed"`
		Languages []string `json:"languages"`
		Only      string   `json:"only"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if s.translations.model == nil {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "wiki: this server cannot translate")
	}
	ctx, err := plugin.AsCaller(ctx)
	if err != nil {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: only somebody who is signed in can translate: the model is asked as them")
	}
	if err := s.needDrafts(); err != nil {
		return nil, err
	}
	if !slices.Contains([]string{"", translationMissing, translationStale}, req.Only) {
		return nil, plugin.Refusef(plugin.CodeUnsupported, `wiki: only is "missing", "stale" or left out, not %q`, req.Only)
	}
	draft := strings.TrimSpace(req.Draft)
	t, _, err := s.translationsIn(ctx, draft)
	if err != nil {
		return nil, err
	}
	var codes []string
	for _, want := range req.Languages {
		i := slices.IndexFunc(t.l.Codes, func(c string) bool { return strings.EqualFold(c, want) })
		if i <= 0 {
			return nil, plugin.Refusef(plugin.CodeUnsupported, "wiki: cannot translate into %q", want)
		}
		codes = append(codes, t.l.Codes[i])
	}
	all := t.l.Codes[1:]

	var tasks []translateTask
	add := func(source string, codes []string) {
		for _, code := range codes {
			file, _ := t.at(source, code)
			state := t.state(source, file)
			if req.Only == translationMissing && state != translationMissing || req.Only == translationStale && state == translationCurrent {
				continue
			}
			task := translateTask{source, file, code}
			if !slices.Contains(tasks, task) {
				tasks = append(tasks, task)
			}
		}
	}
	into := all
	if len(codes) > 0 {
		into = codes
	}
	switch {
	case len(req.Pages) > 0:
		for _, page := range req.Pages {
			_, code := t.l.Folder(page)
			source := t.l.In(t.has, t.l.Codes[0], page)
			if code == "" || source == "" || isGuidance(t.l, page) {
				return nil, plugin.Refusef(plugin.CodeNotFound, "wiki: %s is no page to translate", page)
			}
			if source != page && len(codes) == 0 {
				add(source, []string{pickLanguage(t.l, code)})
			} else {
				add(source, into)
			}
		}
	case req.Changed:
		changed, err := s.changedSources(ctx, draft, t)
		if err != nil {
			return nil, err
		}
		for _, source := range t.sources() {
			if changed[source] {
				add(source, into)
			}
		}
	default:
		folder := strings.Trim(req.Folder, "/")
		for _, source := range t.sources() {
			if folder == "" || strings.HasPrefix(source, folder+"/") {
				add(source, into)
			}
		}
	}
	if len(tasks) == 0 {
		return json.Marshal(jobOut{Draft: draft, State: jobDone, Message: "Nothing to translate: everything is up to date."})
	}
	if len(tasks) > maxJobPages {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "wiki: that is %d translations, and one job makes at most %d: take a folder or a language at a time", len(tasks), maxJobPages)
	}
	if draft == "" {
		if draft, err = s.translationDraft(ctx); err != nil {
			return nil, err
		}
	}
	id, _ := plugin.IdentityFromContext(ctx)
	job := &translateJob{tasks: tasks, out: jobOut{ID: newUUID(), Draft: draft, By: id.UserID, State: jobQueued, Total: len(tasks)}}
	job.ctx, job.cancel = context.WithCancel(context.WithoutCancel(ctx))
	s.translations.jobs.add(job, s.runTranslation)
	return json.Marshal(job.snapshot())
}

// translateStatus is wiki.translate.status.
//
// Request: { job? | draft? }. Answer: { jobs: [jobOut] }, oldest first: the one job, those
// of the draft, or all. A job is answered for an hour after it ended.
//
// With { draft, rows: true } it answers for the plugin's page: see jobRows.
//
// **On an unknown job:** NOT_FOUND, also after a restart.
func (s *server) translateStatus(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Job   string  `json:"job"`
		Draft *string `json:"draft"`
		Rows  bool    `json:"rows"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.Rows {
		var draft string
		if req.Draft != nil {
			draft = *req.Draft
		}
		id, _ := plugin.IdentityFromContext(ctx)
		return json.Marshal(jobRows(s.translations.jobs.of(&draft), id.UserID))
	}
	jobs := []jobOut{}
	if req.Job != "" {
		j := s.translations.jobs.find(req.Job)
		if j == nil {
			return nil, plugin.Refusef(plugin.CodeNotFound, "wiki: there is no such translation; what it saved is in its draft")
		}
		jobs = append(jobs, j.snapshot())
	} else {
		for _, j := range s.translations.jobs.of(req.Draft) {
			jobs = append(jobs, j.snapshot())
		}
	}
	return json.Marshal(map[string][]jobOut{"jobs": jobs})
}

// translateCancel is wiki.translate.cancel: the job asks nothing more, answers still on
// their way are dropped, and nothing is saved from then on. What is saved stays.
//
// Request: { job }. Answer: the job.
//
// One that is over stays as it is, and the plugin's page shows it no more to who started it.
//
// **On an unknown job:** NOT_FOUND.
func (s *server) translateCancel(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Job string `json:"job"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	j := s.translations.jobs.find(req.Job)
	if j == nil {
		return nil, plugin.Refusef(plugin.CodeNotFound, "wiki: there is no such translation")
	}
	id, _ := plugin.IdentityFromContext(ctx)
	j.end(id.UserID)
	return json.Marshal(j.snapshot())
}

// end stops the job for the person by. Its end counts as read only when they started it:
// whoever did still sees that somebody else stopped it.
func (j *translateJob) end(by string) {
	j.mu.Lock()
	j.read = j.read || j.out.By == by
	j.mu.Unlock()
	j.stop("")
}

// stop ends a job before its time; why is for the person, "" when they asked for it.
func (j *translateJob) stop(why string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.ended.IsZero() {
		return
	}
	j.ended = time.Now()
	j.out.State, j.out.Stopped, j.out.Now = jobCancelled, why, nil
	j.cancel()
}

// over reports whether the job has ended.
func (j *translateJob) over() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return !j.ended.IsZero()
}

// runTranslation does a job, to its end or until it is stopped.
func (s *server) runTranslation(j *translateJob) {
	log.Printf("wiki: translate: job %s: %d translation(s) in draft %s", j.out.ID, len(j.tasks), j.out.Draft)
	var wg sync.WaitGroup
	var saving sync.Mutex // one page after the other, or saves would push past each other
	for _, task := range j.tasks {
		slot := false
		select {
		case s.translations.jobs.slots <- struct{}{}:
			slot = true
		case <-j.ctx.Done():
		}
		if j.ctx.Err() != nil {
			if slot {
				<-s.translations.jobs.slots
			}
			break
		}
		j.update(func(o *jobOut) { o.Now = append(o.Now, task.file) })
		wg.Go(func() {
			defer func() { <-s.translations.jobs.slots }()
			s.translateOne(j, task, &saving)
		})
	}
	wg.Wait()
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.ended.IsZero() {
		j.ended = time.Now()
		j.out.State = jobDone
	}
	j.out.Now, j.out.Message = nil, finishMessage(j.out)
	log.Printf("wiki: translate: job %s: %s: %d saved, %d unchanged, %d failed", j.out.ID, j.out.State, len(j.out.Saved), len(j.out.Unchanged), len(j.out.Failed))
}

// finishMessage sums up a job that is over.
func finishMessage(o jobOut) string {
	n := func(k int, one, more string) string {
		if k == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %s", k, more)
	}
	var parts []string
	if len(o.Saved) > 0 {
		parts = append(parts, n(len(o.Saved), "page translated", "pages translated"))
	}
	if len(o.Unchanged) > 0 {
		parts = append(parts, n(len(o.Unchanged), "page was up to date", "pages were up to date"))
	}
	if len(o.Review) > 0 {
		parts = append(parts, n(len(o.Review), "page to review", "pages to review"))
	}
	if len(o.Failed) > 0 {
		parts = append(parts, n(len(o.Failed), "page failed", "pages failed"))
	}
	text := strings.Join(parts, ", ")
	if o.State == jobCancelled {
		return cmp.Or(text, "nothing was translated") + " before it stopped"
	}
	return text
}

// translateOne does one task and notes in the job how it went.
func (s *server) translateOne(j *translateJob, task translateTask, saving *sync.Mutex) {
	issues, saved, err := s.translatePage(j, task, saving)
	var stop *ask.Stop
	if errors.As(err, &stop) {
		j.stop(stop.Error())
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.ended.IsZero() && !saved {
		return // stopped: this page is neither done nor failed
	}
	o := &j.out
	o.Done++
	o.Now = slices.DeleteFunc(o.Now, func(f string) bool { return f == task.file })
	switch {
	case err != nil:
		log.Printf("wiki: translate %s: %v", task.file, err)
		o.Failed = append(o.Failed, pageProblem{task.file, strings.TrimPrefix(err.Error(), "wiki: ")})
	case saved:
		o.Saved = append(o.Saved, task.file)
	default:
		o.Unchanged = append(o.Unchanged, task.file)
	}
	if err == nil && len(issues) > 0 {
		text := issues[0].Message
		if len(issues) > 1 {
			text += fmt.Sprintf(" (and %d more)", len(issues)-1)
		}
		o.Review = append(o.Review, pageProblem{task.file, text})
	}
}

// translatePage translates one page and saves it to the job's draft.
//
// **Ensures:** saved is false when the translation there is already says what the page
// says; that is remembered then. issues are what a person should look at, and are in the
// draft's review.
// **On error:** the draft's translation is as it was.
func (s *server) translatePage(j *translateJob, task translateTask, saving *sync.Mutex) (issues []translate.Issue, saved bool, err error) {
	ctx, draft := j.ctx, j.out.Draft
	t, store, err := s.translationsIn(ctx, draft)
	if err != nil {
		return nil, false, err
	}
	sourceVersion, ok := t.versions[task.source]
	if !ok {
		return nil, false, errors.New("the page is no longer in the draft")
	}
	read, err := s.versions()
	if err != nil {
		return nil, false, err
	}
	source, err := read.ReadVersion(ctx, sourceVersion)
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", task.source, err)
	}
	page := translate.Page{Source: string(source), From: t.l.Codes[0], To: task.code}
	if at := guidancePath(t.l, task.code); t.has(at) {
		text, err := read.ReadVersion(ctx, t.versions[at])
		if err != nil {
			return nil, false, fmt.Errorf("read %s: %w", at, err)
		}
		page.Guidance = string(text)
	}
	version := t.versions[task.file] // "" for a new one
	var before string
	if version != "" {
		text, err := read.ReadVersion(ctx, version)
		if err != nil {
			return nil, false, fmt.Errorf("read %s: %w", task.file, err)
		}
		before = string(text)
		if made := s.madeFromText(ctx, read, store, draft, t, task); made != "" {
			page.Base = translate.Base{Source: made, Translation: before}
		}
	}
	res, err := translate.Translate(ctx, s.translations.model, page)
	if err != nil {
		return nil, false, err
	}
	row := translationRow{
		Path: task.file, Version: version, SourcePath: task.source, SourceVersion: sourceVersion, How: howTranslated, UserID: j.out.By,
	}
	if version != "" && res.Text == before {
		s.rememberTranslations(ctx, row)
		return nil, false, nil
	}

	saving.Lock()
	defer saving.Unlock()
	if j.over() {
		return nil, false, context.Canceled
	}
	missing, err := s.copyImages(ctx, draft, task, res.Text)
	if err != nil {
		return nil, false, err
	}
	res.Issues = append(res.Issues, missing...)
	out, err := s.saveFiles(ctx, saveJob{
		draft: draft, message: fmt.Sprintf("Translate %s into %s", strings.TrimSuffix(path.Base(task.source), ".md"), translate.LanguageName(task.code)),
		files: []fileSave{{path: task.file, source: &res.Text, base: &version}},
	})
	if err != nil {
		return nil, false, err
	}
	if out.Status != statusSaved {
		return nil, false, errors.New("the translation was not saved: " + saveRefusal(out))
	}
	row.Version = out.Versions[task.file]
	s.rememberTranslations(ctx, row)
	if err := s.reviewTranslation(ctx, draft, task.file, res); err != nil {
		log.Printf("wiki: translate %s: its review: %v", task.file, err)
	}
	return res.Issues, true, nil
}

// madeFromText is the page as it was when the translation in t was made, "" when that is
// not known: then the whole page is translated.
//
// It is the version the plugin remembers, or else the one the page had when the
// translation was last changed. What a person has corrected in the translation since is
// kept either way: only what changed in the page is translated again.
func (s *server) madeFromText(ctx context.Context, read backend.Versions, store backend.Store, draft string, t *translationsOf, task translateTask) string {
	from, version := t.memory.madeFrom(task.file, t.versions[task.file])
	if from[t.versions[task.source]] {
		version = t.versions[task.source]
	}
	if version == "" {
		at, ok := t.times[task.file]
		times, err := s.times(store)
		if !ok || err != nil {
			return ""
		}
		if version, err = times.VersionAt(ctx, draft, task.source, at); err != nil {
			log.Printf("wiki: translate %s: the page when it was last translated: %v", task.file, err)
			return ""
		}
	}
	if version == "" {
		return ""
	}
	text, err := read.ReadVersion(ctx, version)
	if err != nil {
		log.Printf("wiki: translate %s: the page as it was: %v", task.file, err)
		return ""
	}
	return string(text)
}

// copyImages puts the pictures that text shows from beside the page beside its
// translation as well, where there are none. One that the page does not have either is an
// issue.
func (s *server) copyImages(ctx context.Context, draft string, task translateTask, text string) ([]translate.Issue, error) {
	refs := translate.LocalImages(text)
	if len(refs) == 0 || path.Dir(task.source) == path.Dir(task.file) {
		return nil, nil
	}
	store, err := s.draftSource(draft)
	if err != nil {
		return nil, err
	}
	blobs, err := capable[backend.Blobs](store, backend.CapBlobs)
	if err != nil {
		return nil, err
	}
	list, err := blobs.Listing(ctx)
	if err != nil {
		return nil, err
	}
	read, err := s.versions()
	if err != nil {
		return nil, err
	}
	versions := map[string]string{}
	for _, f := range list.Assets {
		versions[f.Path] = f.Version
	}
	none := ""
	var ops []backend.CommitOp
	var issues []translate.Issue
	for _, ref := range refs {
		from, to := path.Join(path.Dir(task.source), ref), path.Join(path.Dir(task.file), ref)
		if versions[to] != "" {
			continue
		}
		if versions[from] == "" {
			issues = append(issues, translate.Issue{Kind: translate.MissingImage, Line: 1, Message: "The picture " + ref + " is missing, here and beside the page this translates."})
			continue
		}
		data, err := read.ReadVersion(ctx, versions[from])
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", from, err)
		}
		ops = append(ops, backend.CommitOp{Op: backend.OpWrite, Path: to, Content: data, Base: &none})
	}
	if len(ops) == 0 {
		return issues, nil
	}
	res, err := s.commit(ctx, backend.CommitRequest{
		Worktree: draft, Message: "Copy the pictures of " + strings.TrimSuffix(path.Base(task.source), ".md"), Ops: ops,
	})
	if err != nil {
		return nil, fmt.Errorf("copy pictures: %w", err)
	}
	if res.Status != backend.StatusCommitted && res.Status != backend.StatusStale { // stale: they came in the meantime
		return nil, fmt.Errorf("copy pictures: the git plugin answered %q", res.Status)
	}
	return issues, nil
}
