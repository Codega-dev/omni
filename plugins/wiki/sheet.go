package main

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"example.com/omni-plugin-wiki/internal/sheet"
	"example.com/omni/plugin"
)

// The list of questions (wiki.sheet.*, pages/answer_sheet.glimmer.go): a model answers a
// list of questions from the pages, one row each, for a questionnaire somebody sent or a
// check of what the wiki says. The questions come from a CSV file, from what is pasted, or
// are typed; answers can be corrected, and taken away as a file with what they rest on.
//
// Who may have search.answer of the search plugin write an answer has one list, which is
// the same in all their windows. It lives in memory: it is gone when the plugin starts
// again, and a day after it was last used.
//
// **invariant:** every question is asked as the person who asked it (searchAnswer), and at
// most sheetAtOnce of a list's questions are out at a time, also those whose answer nobody
// waits for any more.
//
// **invariant:** an answer goes to the row it was asked for, and only while nothing else was
// asked for that row: sheetLine.try.
//
// **invariant:** each request asks the search plugin whether its caller may have answers
// written, before it reads or changes a list: the same person can come with a key that may
// do less (sheetOf).

const (
	sheetAtOnce = 6
	// sheetMost is how many rows a list has at most, sheetBytes how much text is in them,
	// and sheetFileMost how large the file they come from is: more than the text, since the
	// file of a list names the cited sources twice and has their addresses. In base64 it has
	// to go into one request to a plugin, which is 8 MB.
	sheetMost     = 1000
	sheetBytes    = 4 << 20
	sheetFileMost = 5 << 20
	// sheetsMost is how many lists there are at most. One that nobody used for sheetIdle
	// makes room for another.
	sheetsMost = 200
	sheetIdle  = time.Hour
	// sheetKept is how long after its last use a list is kept.
	sheetKept = 24 * time.Hour
	// sheetTurn is how long a question may wait for its turn: what the caller's token is good
	// for, an hour, without the time that an answer takes.
	sheetTurn = 55 * time.Minute
	// sheetFile is what the file is called.
	sheetFile = "answers.csv"
)

// sheets are the lists of this process, by their people. mu is held for no longer than it
// takes to find one.
type sheets struct {
	mu  sync.Mutex
	all map[string]*questionSheet
}

type questionSheet struct {
	mu    sync.Mutex
	lines []*sheetLine // in order, never none
	next  int
	style string // the person's instructions for all rows, "" for the search plugin's own
	in    []string
	lang  string
	rules answerRules

	// used is when somebody last used the list or an answer came. It is not under mu, so that
	// a list that is busy with a large file does not keep other people from theirs.
	used atomic.Pointer[time.Time]

	// out counts the questions that are with the model, also for a row that is gone or was
	// asked again: a call that was sent is not taken back.
	out       int
	due, done int // questions since the list was last idle
}

// sheetLine is a row with how its answer is doing.
type sheetLine struct {
	sheet.Row
	id, try          int
	waiting, running bool
	err              string
	ctx              context.Context // of the person who asked, while it waits or runs
	since            time.Time       // when they asked
}

// leave has the row wait for nothing more: an answer that is on its way is dropped.
func (l *sheetLine) leave() {
	l.try++
	l.waiting, l.running, l.ctx = false, false, nil
}

const noAnswers = "This wiki has no model to write answers, or you may not use it."

// sheetOf is the caller's list, a new one when there is none.
//
// **On somebody who may not have answers written:** NOT_ALLOWED, also when there is no model.
// **On too many lists:** RATE_LIMITED.
func (s *server) sheetOf(ctx context.Context) (*questionSheet, error) {
	id, _ := plugin.IdentityFromContext(ctx)
	if id.UserID == "" {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: sign in to have questions answered: the model is asked as you")
	}
	may, rules := s.mayAnswer(ctx)
	if !may {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: %s", noAnswers)
	}
	sh := s.sheets.of(id.UserID, time.Now())
	if sh == nil {
		return nil, plugin.Refusef(plugin.CodeRateLimited, "wiki: too many people have a list of questions now. Try again later.")
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.rules = rules
	return sh, nil
}

// of is the list of who, used now; nil when there is none and no room for one.
func (a *sheets) of(who string, now time.Time) *questionSheet {
	a.mu.Lock()
	defer a.mu.Unlock()
	if sh := a.all[who]; sh != nil && sh.unused(now) <= sheetKept {
		sh.used.Store(&now)
		return sh
	}
	delete(a.all, who)
	oldest, idle := "", sheetIdle
	for other, sh := range a.all {
		d := sh.unused(now)
		if d > sheetKept {
			delete(a.all, other)
		} else if d >= idle {
			oldest, idle = other, d
		}
	}
	if len(a.all) >= sheetsMost {
		if oldest == "" {
			return nil
		}
		delete(a.all, oldest)
	}
	if a.all == nil {
		a.all = map[string]*questionSheet{}
	}
	// The keys of the rows start at the time, so that a window with an older list does not
	// change a row of this one.
	sh := &questionSheet{next: int(now.UnixMilli())}
	sh.used.Store(&now)
	sh.insert(0, sheet.Row{})
	a.all[who] = sh
	return sh
}

// unused is how long nobody has used the list and no answer has come.
func (sh *questionSheet) unused(now time.Time) time.Duration {
	return now.Sub(*sh.used.Load())
}

// --- the rows ----------------------------------------------------------------------------
//
// The functions of a questionSheet want its mu held.

// insert puts rows before the one at i.
func (sh *questionSheet) insert(i int, rows ...sheet.Row) []*sheetLine {
	added := make([]*sheetLine, len(rows))
	for n, r := range rows {
		sh.next++
		added[n] = &sheetLine{Row: r, id: sh.next}
	}
	sh.lines = slices.Insert(sh.lines, i, added...)
	return added
}

// room refuses more rows, and more bytes of text, than a list may have.
func (sh *questionSheet) room(rows, text int) error {
	if len(sh.lines)+rows > sheetMost {
		return plugin.Refusef(plugin.CodeUnsupported, "A list has at most %d questions.", sheetMost)
	}
	if text <= 0 {
		return nil
	}
	for _, l := range sh.lines {
		text += l.Size()
	}
	for _, g := range sh.in {
		text += len(g)
	}
	if text > sheetBytes {
		return plugin.Refusef(plugin.CodeUnsupported, "A list has at most %d MB of text.", sheetBytes>>20)
	}
	return nil
}

// blank reports whether nothing is in the sheet.
func (sh *questionSheet) blank() bool {
	return !slices.ContainsFunc(sh.lines, func(l *sheetLine) bool { return l.Question != "" || l.Answer != "" })
}

// line is the row by its key.
//
// **On none:** NOT_FOUND. The sheet may be another one than the person sees.
func (sh *questionSheet) line(key string) (*sheetLine, int, error) {
	id, _ := strconv.Atoi(key)
	i := slices.IndexFunc(sh.lines, func(l *sheetLine) bool { return l.id == id })
	if i < 0 {
		return nil, 0, plugin.Refusef(plugin.CodeNotFound, "This question is gone. Lists are not kept for ever: open yours again.")
	}
	return sh.lines[i], i, nil
}

// drop takes rows away, and what they were asked for. A row to type in stays.
func (sh *questionSheet) drop(which func(*sheetLine) bool) {
	sh.lines = slices.DeleteFunc(sh.lines, func(l *sheetLine) bool {
		if !which(l) {
			return false
		}
		if l.waiting || l.running {
			sh.due--
		}
		l.leave()
		return true
	})
	if len(sh.lines) == 0 {
		sh.insert(0, sheet.Row{})
	}
}

// others are the rows answered with other instructions for all rows than there are now.
func (sh *questionSheet) others() []*sheetLine {
	var out []*sheetLine
	for _, l := range sh.lines {
		if l.Asked != nil && l.Asked.Style != sh.style && !l.waiting && !l.running {
			out = append(out, l)
		}
	}
	return out
}

// --- the answers -------------------------------------------------------------------------

// ask has rows answered as ctx's caller, those with a question, and those again that wait
// for an answer to something else.
func (s *server) ask(ctx context.Context, sh *questionSheet, lines ...*sheetLine) error {
	asker, err := plugin.AsCaller(ctx)
	if err != nil {
		return plugin.Refusef(plugin.CodeNotAllowed, "wiki: sign in to have questions answered: the model is asked as you")
	}
	run := context.WithoutCancel(asker)
	if !slices.ContainsFunc(sh.lines, func(l *sheetLine) bool { return l.waiting || l.running }) {
		sh.due, sh.done = 0, 0
	}
	for _, l := range lines {
		if strings.TrimSpace(l.Question) == "" {
			continue
		}
		if !l.waiting && !l.running {
			sh.due++
		}
		l.leave()
		l.waiting, l.err, l.ctx, l.since = true, "", run, time.Now()
	}
	s.pump(sh)
	return nil
}

// tooLate is for a question whose turn did not come while its person's token was good.
const tooLate = "Its turn did not come within an hour. Save the list, clear it and load the file: then the questions without an answer are asked."

// pump sends as many of the waiting questions as may be out.
func (s *server) pump(sh *questionSheet) {
	for _, l := range sh.lines {
		if sh.out >= sheetAtOnce {
			return
		}
		if !l.waiting {
			continue
		}
		if time.Since(l.since) > sheetTurn {
			l.leave()
			l.err = tooLate
			sh.done++
			continue
		}
		l.waiting, l.running = false, true
		sh.out++
		go s.answerLine(l.ctx, sh, l, l.try, l.Ask(sh.style), scopeOf(sh.in, sh.lang))
	}
}

// answerLine gets the answer to asked and puts it into the row l.
func (s *server) answerLine(ctx context.Context, sh *questionSheet, l *sheetLine, try int, asked sheet.Asked, sc searchScope) {
	ctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	a, err := s.sheetAnswer(ctx, asked, sc)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.out--
	now := time.Now()
	sh.used.Store(&now)
	if l.try == try {
		sh.done++
		l.leave()
		if err != nil {
			l.err = notAnswered(err)
		} else {
			l.take(a, asked)
		}
	}
	s.pump(sh)
}

// notAnswered says in a row why it has no answer.
func notAnswered(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "The model took too long."
	}
	says := strings.TrimPrefix(err.Error(), "wiki: ")
	var refused *searchError
	if errors.As(err, &refused) {
		var answer struct{ Message string }
		switch _ = json.Unmarshal([]byte(refused.body), &answer); {
		case refused.status == http.StatusTooManyRequests:
			return "The server had too much to do for you. Ask again in a moment."
		case answer.Message == "":
			log.Printf("wiki: the list of questions: %v", err)
			return "The search did not answer. Ask again in a moment."
		}
		says = strings.TrimPrefix(answer.Message, "answer: ")
	}
	first, n := utf8.DecodeRuneInString(says)
	return string(unicode.ToUpper(first)) + says[n:]
}

// sheetReply is what wiki.search.answer answers, as far as a row has it.
type sheetReply struct {
	Text    string         `json:"text"`
	Parts   []answerPart   `json:"parts"`
	Sources []answerSource `json:"sources"`
}

func (s *server) sheetAnswer(ctx context.Context, asked sheet.Asked, sc searchScope) (out sheetReply, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("wiki: the list of questions: %v", r)
			err = fmt.Errorf("something went wrong in the wiki")
		}
	}()
	sc.Exclude = asked.Out
	body, err := json.Marshal(struct {
		searchScope
		Question     string `json:"question"`
		Style        string `json:"style"`
		Instructions string `json:"instructions"`
		Split        bool   `json:"split"`
	}{sc, asked.Question, asked.Style, asked.Instructions, true})
	if err != nil {
		return out, err
	}
	raw, err := s.searchAnswer(ctx, body)
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal(raw, &out)
}

// take puts an answer into the row. The pages left out stay in its list, so that they can
// be let in again.
func (l *sheetLine) take(a sheetReply, asked sheet.Asked) {
	var out []sheet.Source
	for _, src := range l.Sources {
		if src.Out {
			src.Cited = false
			out = append(out, src)
		}
	}
	l.Answer, l.Asked, l.Sources, l.Parts, l.OnlyOpen = a.Text, &asked, nil, nil, false
	for _, src := range a.Sources {
		i := slices.IndexFunc(l.Sources, func(o sheet.Source) bool { return o.Path == src.Path })
		if i < 0 {
			i = len(l.Sources)
			l.Sources = append(l.Sources, sheet.Source{Title: src.Title, Path: src.Path})
		}
		if o := &l.Sources[i]; src.Cited && !o.Cited {
			o.Cited = true
			if len(src.Sections) > 0 {
				o.Anchor = src.Sections[0].Anchor
			}
		}
	}
	first := func(s sheet.Source) int {
		if s.Cited {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(l.Sources, func(a, b sheet.Source) int { return cmp.Compare(first(a), first(b)) })
	l.Sources = append(l.Sources, out...)
	if len(a.Parts) > 1 {
		for _, p := range a.Parts {
			l.Parts = append(l.Parts, sheet.Part{Question: p.Question, Answered: p.Answered})
		}
	}
}

// --- the handlers ------------------------------------------------------------------------

// sheetRows is the sheet as the page shows it.
type sheetRows struct {
	May      bool     `json:"may"`
	Progress string   `json:"progress"`
	Waiting  bool     `json:"waiting"` // some questions can still be called back
	Others   bool     `json:"others"`  // some answers were written with other instructions
	Filled   bool     `json:"filled"`
	Style    string   `json:"style"`
	Own      bool     `json:"own"` // Style is the person's
	Rules    string   `json:"rules"`
	In       []string `json:"in"`
	// Whole says that no rows follow the ones here: a new one at the end is seen.
	Whole bool `json:"whole"`
	plugin.Rows
}

// sheetList is wiki.sheet.rows: { lang?, offset, limit } answers the caller's list. For
// somebody who may not have answers written it says so, and has no rows.
func (s *server) sheetList(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Lang string `json:"lang"`
		plugin.Window
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	out := sheetRows{In: []string{}, Rows: plugin.Rows{Rows: []plugin.Row{}}}
	sh, err := s.sheetOf(ctx)
	var no *plugin.CodedError
	if errors.As(err, &no) {
		out.Progress = strings.TrimPrefix(no.Message, "wiki: ")
		return json.Marshal(out)
	}
	if err != nil {
		return nil, err
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.lang = pickLanguage(languagesOf(s.scope), req.Lang)
	out.May, out.In = true, append(out.In, sh.in...)
	out.Style, out.Own, out.Filled = cmp.Or(sh.style, sh.rules.DefaultStyle), sh.style != "", !sh.blank()
	if sh.rules.Rules != "" {
		out.Rules = "These hold whatever is written above: " + strings.Join(strings.Fields(sh.rules.Rules), " ")
	}
	out.Waiting = slices.ContainsFunc(sh.lines, func(l *sheetLine) bool { return l.waiting })
	switch others := len(sh.others()); {
	case sh.due > sh.done:
		out.Progress = fmt.Sprintf("Answering %d of %d…", sh.done+1, sh.due)
		out.Again = 1
	case others == 1:
		out.Others, out.Progress = true, "One answer was written with other instructions."
	case others > 1:
		out.Others, out.Progress = true, fmt.Sprintf("%d answers were written with other instructions.", others)
	}
	part, total := plugin.Cut(sh.lines, req.Window)
	out.Total, out.Whole = total, req.Offset+len(part) >= total
	for _, l := range part {
		out.Rows.Rows = append(out.Rows.Rows, l.row())
	}
	return json.Marshal(out)
}

func (l *sheetLine) row() plugin.Row {
	busy := l.waiting || l.running
	state := ""
	switch {
	case l.running:
		state = "Writing an answer…"
	case l.waiting:
		state = "Waiting for its turn…"
	case l.err != "":
		state = "No answer: " + l.err
	case l.Stale() && l.Asked != nil:
		state = "The question or its sources changed since this was written."
	case l.Asked != nil && l.Answer == "":
		state = "The pages do not say."
	}
	run := "Answer"
	if l.Asked != nil {
		run = "Answer again"
	}
	sources := make([]plugin.Row, len(l.Sources))
	for i, src := range l.Sources {
		href, note := "", ""
		if src.Path != "" {
			href = pageHref(src.Path, src.Anchor)
		}
		switch {
		case src.Out:
			note = "left out"
		case src.Cited:
			note = "cited"
		}
		sources[i] = plugin.Row{Key: cmp.Or(src.Path, src.Title), Label: src.Title, Record: map[string]any{
			"question": strconv.Itoa(l.id), "path": src.Path, "use": !src.Out, "note": note, "href": href}}
	}
	return plugin.Row{Key: strconv.Itoa(l.id), Record: map[string]any{
		"question": l.Question, "instructions": l.Instructions, "answer": l.Answer, "state": state, "parts": partsSaid(l.Row),
		"run": run, "ready": !busy, "sources": sources, "sourced": len(sources) > 0}}
}

// partsSaid says which of a row's questions have an answer.
func partsSaid(r sheet.Row) string {
	open := r.Open()
	if len(r.Parts) == 0 {
		return ""
	}
	if r.OnlyOpen {
		return "Not answered:\n- " + strings.Join(open, "\n- ")
	}
	lines := []string{fmt.Sprintf("%d of %d questions are not answered", len(open), len(r.Parts))}
	if len(open) == 0 {
		lines[0] = fmt.Sprintf("All %d questions are answered", len(r.Parts))
	}
	for _, p := range r.Parts {
		if p.Answered {
			lines = append(lines, "Answered: "+p.Question)
		} else {
			lines = append(lines, "Not answered: "+p.Question)
		}
	}
	return strings.Join(lines, "\n")
}

// onSheet is a handler that changes the caller's sheet as its request T says, and answers
// what do does, {} for nil.
func onSheet[T any](s *server, do func(ctx context.Context, sh *questionSheet, req T) (any, error)) plugin.HandleFunc {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var req T
		if len(body) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				return nil, err
			}
		}
		sh, err := s.sheetOf(ctx)
		if err != nil {
			return nil, err
		}
		sh.mu.Lock()
		defer sh.mu.Unlock()
		out, err := do(ctx, sh, req)
		if err != nil {
			return nil, err
		}
		if out == nil {
			out = struct{}{}
		}
		return json.Marshal(out)
	}
}

// sheetHandlers are the handlers that change a sheet, and the one that gives its file.
func (s *server) sheetHandlers() []namedHandler {
	return []namedHandler{
		{"wiki.sheet.rows", s.sheetList},
		{"wiki.sheet.load", onSheet(s, s.sheetLoad)},
		{"wiki.sheet.add", onSheet(s, s.sheetAdd)},
		{"wiki.sheet.edit", onSheet(s, s.sheetEdit)},
		{"wiki.sheet.remove", onSheet(s, s.sheetRemove)},
		{"wiki.sheet.ask", onSheet(s, s.sheetAsk)},
		{"wiki.sheet.stop", onSheet(s, s.sheetStop)},
		{"wiki.sheet.how", onSheet(s, s.sheetHow)},
		{"wiki.sheet.file", onSheet(s, s.sheetSave)},
	}
}

type sheetUpload struct {
	File struct {
		Name string `json:"name"`
		Data string `json:"data"` // in base64
	} `json:"file"`
}

// sheetLoad is wiki.sheet.load: { file: {name, data} } adds the questions of a CSV file
// below those there are, and has those without an answer answered.
func (s *server) sheetLoad(ctx context.Context, sh *questionSheet, req sheetUpload) (any, error) {
	name := cmp.Or(req.File.Name, "the file")
	if len(req.File.Data) > base64.StdEncoding.EncodedLen(sheetFileMost) {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "%s is larger than %d MB.", name, sheetFileMost>>20)
	}
	data, err := base64.StdEncoding.DecodeString(req.File.Data)
	if err != nil {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "%s did not arrive whole.", name)
	}
	rows, err := sheet.Read(data, sheetMost+1)
	if err != nil {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "%s could not be read: %v", name, err)
	}
	if len(rows) == 0 {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "There are no questions in %s.", name)
	}
	text := 0
	for _, r := range rows {
		text += r.Size()
	}
	// The rows to type in go, below the questions or in place of them.
	unused := func(l *sheetLine) bool {
		return l.Question == "" && l.Answer == "" && l.Instructions == "" && !l.waiting && !l.running
	}
	free := 0
	for _, l := range sh.lines {
		if unused(l) {
			free++
		}
	}
	if err := sh.room(len(rows)-free, text); err != nil {
		return nil, err
	}
	sh.lines = slices.DeleteFunc(sh.lines, unused)
	added := sh.insert(len(sh.lines), rows...)
	return nil, s.ask(ctx, sh, slices.DeleteFunc(added, func(l *sheetLine) bool { return l.Answer != "" || l.OnlyOpen })...)
}

type sheetPlace struct {
	Row string `json:"row"`
}

// sheetAdd is wiki.sheet.add: { row? } adds a row to type in below that one, or at the end.
func (s *server) sheetAdd(_ context.Context, sh *questionSheet, req sheetPlace) (any, error) {
	at := len(sh.lines)
	if req.Row != "" {
		_, i, err := sh.line(req.Row)
		if err != nil {
			return nil, err
		}
		at = i + 1
	}
	if err := sh.room(1, 0); err != nil {
		return nil, err
	}
	sh.insert(at, sheet.Row{})
	return nil, nil
}

// sheetChange is what a person wrote into a row, or a source that they leave out or let in.
type sheetChange struct {
	Row          string  `json:"row"`
	Question     *string `json:"question"`
	Instructions *string `json:"instructions"`
	Answer       *string `json:"answer"`
	Source       string  `json:"source"` // a path
	Use          bool    `json:"use"`
}

// sheetEdit is wiki.sheet.edit: see sheetChange. Several questions pasted into a row without
// one become a row each, and are answered.
func (s *server) sheetEdit(ctx context.Context, sh *questionSheet, req sheetChange) (any, error) {
	l, i, err := sh.line(req.Row)
	if err != nil {
		return nil, err
	}
	more := 0
	for _, f := range []struct{ now, was *string }{{req.Question, &l.Question}, {req.Instructions, &l.Instructions}, {req.Answer, &l.Answer}} {
		if f.now != nil {
			more += len(*f.now) - len(*f.was)
		}
	}
	if err := sh.room(0, more); err != nil {
		return nil, err
	}
	if req.Question != nil {
		if rows := sheet.Pasted(*req.Question, sheetMost+1); rows != nil && strings.TrimSpace(l.Question) == "" {
			if err := sh.room(len(rows)-1, len(*req.Question)); err != nil {
				return nil, err
			}
			below := make([]sheet.Row, len(rows)-1)
			for n, q := range rows[1:] {
				below[n].Question = q
			}
			l.Question = rows[0]
			return nil, s.ask(ctx, sh, append([]*sheetLine{l}, sh.insert(i+1, below...)...)...)
		}
		l.Question = *req.Question
	}
	l.Instructions = *cmp.Or(req.Instructions, &l.Instructions)
	l.Answer = *cmp.Or(req.Answer, &l.Answer)
	for n := range l.Sources {
		if req.Source != "" && l.Sources[n].Path == req.Source {
			l.Sources[n].Out = !req.Use
		}
	}
	return nil, nil
}

// sheetRemove is wiki.sheet.remove: { row } takes a row away, { all: true } all of them.
func (s *server) sheetRemove(_ context.Context, sh *questionSheet, req struct {
	sheetPlace
	All bool `json:"all"`
}) (any, error) {
	if req.All {
		sh.drop(func(*sheetLine) bool { return true })
		return nil, nil
	}
	l, _, err := sh.line(req.Row)
	if err != nil {
		return nil, err
	}
	sh.drop(func(o *sheetLine) bool { return o == l })
	s.pump(sh)
	return nil, nil
}

// sheetAsk is wiki.sheet.ask: { row } has the row's question answered, { others: true } those
// again that were answered with other instructions for all rows.
func (s *server) sheetAsk(ctx context.Context, sh *questionSheet, req struct {
	sheetPlace
	Others bool `json:"others"`
}) (any, error) {
	if req.Others {
		return nil, s.ask(ctx, sh, sh.others()...)
	}
	l, _, err := sh.line(req.Row)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(l.Question) == "" {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "Write a question first.")
	}
	return nil, s.ask(ctx, sh, l)
}

// sheetStop is wiki.sheet.stop: it drops the questions that nobody works on yet.
func (s *server) sheetStop(_ context.Context, sh *questionSheet, _ struct{}) (any, error) {
	for _, l := range sh.lines {
		if l.waiting {
			l.waiting, l.ctx = false, nil
			sh.due--
		}
	}
	return nil, nil
}

// sheetHow is wiki.sheet.how: { style } are the instructions for all rows, "" for the
// server's own, and { in } where to look, as the search page has it.
func (s *server) sheetHow(_ context.Context, sh *questionSheet, req struct {
	Style *string   `json:"style"`
	In    *[]string `json:"in"`
}) (any, error) {
	if req.In != nil {
		text := 0
		for _, g := range *req.In {
			text += len(g)
		}
		if len(*req.In) > sheetMost {
			return nil, plugin.Refusef(plugin.CodeUnsupported, "That is more than %d guides to look in.", sheetMost)
		}
		if err := sh.room(0, text); err != nil {
			return nil, err
		}
		sh.in = *req.In
	}
	if req.Style != nil {
		style := strings.TrimSpace(*req.Style)
		if style == strings.TrimSpace(sh.rules.DefaultStyle) {
			style = ""
		}
		if over := len(style) - sh.rules.MaxStyleBytes; sh.rules.MaxStyleBytes > 0 && over > 0 {
			return nil, plugin.Refusef(plugin.CodeUnsupported, "The instructions are too long by %d bytes.", over)
		}
		if err := sh.room(0, len(style)); err != nil {
			return nil, err
		}
		sh.style = style
	}
	return map[string]string{"style": cmp.Or(sh.style, sh.rules.DefaultStyle)}, nil
}

// sheetSave is wiki.sheet.file: {} answers the sheet as a file, { name, text }.
func (s *server) sheetSave(_ context.Context, sh *questionSheet, _ struct{}) (any, error) {
	var rows []sheet.Row
	for _, l := range sh.lines {
		if l.Question != "" {
			rows = append(rows, l.Row)
		}
	}
	if len(rows) == 0 {
		return nil, plugin.Refusef(plugin.CodeUnsupported, "There are no questions to save.")
	}
	return map[string]string{"name": sheetFile, "text": string(sheet.Write(rows, s.sourceLinks()))}, nil
}

// sourceLinks is the web address of a source, "" where WIKI_APP_URL does not say where the
// wiki is and for a page that is gone.
func (s *server) sourceLinks() func(sheet.Source) string {
	at := map[string]string{}
	if s.notices.appURL != "" {
		s.mu.RLock()
		for _, p := range s.pages {
			at[p.Path] = strings.TrimSuffix("/"+p.Slug, "/_index") + "/"
		}
		s.mu.RUnlock()
	}
	return func(src sheet.Source) string {
		if at[src.Path] == "" {
			return ""
		}
		return s.notices.appURL + (&url.URL{Path: at[src.Path], Fragment: src.Anchor}).String()
	}
}
