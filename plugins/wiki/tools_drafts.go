package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"strings"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/validate"
)

// Tools for an agent's drafts: write a page, see what is open, and what a draft
// still needs. None of them publishes.

const wikiSavePageDescription = `Create or edit a wiki page in a draft. Nothing is published: a person reviews the draft and publishes it. The whole file is replaced, so read the page first with wiki_get_page {"source": true} (and the draft, if you go on with one) and give back all of it with your change. Leave draft out to start a new draft, named after draft_name or the message; pass the draft the answer names to add more pages to it.
The draft is saved even when the check finds problems, such as a broken link or a missing title, so that a change of several pages can be made one page at a time. validation_errors lists what stops the draft from being published, in every page it changes: save a fix to the same draft. warnings do not stop it.
Paths are relative to the wiki's folder and end in .md. A folder's own page is the file _index.md in it: setup/_index.md is shown at /setup, and its title is the folder's name in the menu. When you put a page in a new folder, save an _index.md for the folder in the same draft. People who use the editor never see that file name: call it "the folder page" when you talk to them.
A page starts with front matter, a YAML block between lines of ---, and needs a title there. Content without front matter keeps what the page has. To put one fact on a page use wiki_plan_addition instead.`

const wikiSavePageSchema = `{"type":"object","properties":{` +
	`"path":{"type":"string","description":"the page's file path, e.g. setup/install.md, or setup/_index.md for a folder's own page; wiki_get_page answers it"},` +
	`"content":{"type":"string","description":"the whole new file, markdown with its front matter"},` +
	`"message":{"type":"string","description":"what this change does, in a few words; it stays in the page's history"},` +
	`"draft":{"type":"string","description":"save to this existing draft; leave out to start a new one"},` +
	`"draft_name":{"type":"string","description":"a name for the new draft; without one it is named after the message"}}` +
	`,"required":["path","content","message"]}`

const wikiListDraftsDescription = `List the wiki's open drafts with what a reviewer looks at: the pages each changes, problems that stop it from being published, suggestions and comments still open, signatures it waits for, whose turn it is. Use it to answer what is open or waiting, or to find the draft a person means. Give a draft's id to wiki_get_draft for more, or as draft to wiki_get_page to read its pages. Returns JSON. Read-only.`

const wikiListDraftsSchema = `{"type":"object","properties":{` +
	`"mine":{"type":"boolean","description":"only drafts the person asking made or is assigned"}}}`

const wikiGetDraftDescription = `Show what one draft changes and what it still needs before it can be published: its pages, the problems the check finds, pages with open suggestions, comments on the draft, and who has yet to sign. It has no diff: read a page with wiki_get_page and the draft, or its changes with wiki_get_history. Returns JSON. Read-only.`

const wikiGetDraftSchema = `{"type":"object","properties":{` +
	`"draft":{"type":"string","description":"the draft's id, from wiki_list_drafts or wiki_save_page"}}` +
	`,"required":["draft"]}`

// maxListedDrafts is how many drafts wiki.list_drafts answers.
const maxListedDrafts = 100

// toolFinding is a finding as a tool answers it.
type toolFinding struct {
	Path    string `json:"path"`
	Line    int    `json:"line,omitempty"`
	Rule    string `json:"rule"`
	Message string `json:"message"`
}

func toolFindings(files []validate.FileResult, keep func(validate.Finding) bool) []toolFinding {
	out := []toolFinding{}
	for _, f := range files {
		for _, fd := range f.Findings {
			if keep(fd) {
				out = append(out, toolFinding{f.Path, fd.Line, fd.Code, fd.Message})
			}
		}
	}
	return out
}

// blocking are the findings the publish gate refuses a draft for.
func blocking(f validate.Finding) bool { return f.New && f.Severity == validate.SeverityError }

// savePageTool is wiki.save_page: one whole page into a draft.
//
// **Ensures:** the page is in the draft even when it has errors (saveJob.keepErrors);
// validation_errors are those of the whole draft, as the publish gate finds them.
// **On a page signed: was changed in:** a refusal, as for every save.
func (s *server) savePageTool(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Path      string `json:"path"`
		Content   string `json:"content"`
		Message   string `json:"message"`
		Draft     string `json:"draft"`
		DraftName string `json:"draft_name"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	file := strings.TrimPrefix(strings.TrimSpace(req.Path), "/")
	if path.Ext(file) == "" {
		return nil, fmt.Errorf("wiki: path %q needs a file name that ends in .md: use X.md for a page or X/_index.md for a folder's own page, or take the path wiki_get_page answers", req.Path)
	}
	if isArchived(file) {
		return nil, errArchiveSave(file)
	}
	file, err := resolvePagePath("", file)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Message) == "" {
		return nil, errors.New("wiki: message is required: say in a few words what the change does")
	}
	job := saveJob{
		draft: strings.TrimSpace(req.Draft), draftName: strings.TrimSpace(req.DraftName),
		message: strings.TrimSpace(req.Message), keepErrors: true,
	}
	save := fileSave{path: file, source: &req.Content}
	switch exists, err := s.pageExists(ctx, job.draft, file); {
	case err != nil:
		return nil, err
	case !exists:
		save.base = new(string) // a create
	case !hasFrontMatter([]byte(req.Content)):
		save.body, save.source = &req.Content, nil
	}
	job.files = []fileSave{save}
	out, err := s.saveFiles(ctx, job)
	if err != nil {
		return nil, err
	}
	switch out.Status {
	case statusSaved:
	case statusInvalid:
		return nil, fmt.Errorf("wiki: %s was not saved: %s", file, describeNewErrors(out.NewErrors))
	default:
		return nil, fmt.Errorf("wiki: %s was not saved: somebody else changed it at the same time; read it again and save your change to what it says now", file)
	}

	answer := struct {
		Status string `json:"status"`
		Draft  string `json:"draft"`
		Path   string `json:"path"`
		Link   string `json:"link"`
		// ValidationErrors stop the draft from being published.
		ValidationErrors []toolFinding `json:"validation_errors"`
		// ValidationUnavailable says that they could not be read, so that having
		// none says nothing.
		ValidationUnavailable bool          `json:"validation_unavailable,omitempty"`
		Warnings              []toolFinding `json:"warnings"`
	}{Status: out.Status, Draft: out.Draft, Path: file, Link: s.pageLink(strings.TrimSuffix(file, ".md")), ValidationErrors: []toolFinding{}}
	answer.Warnings = toolFindings(out.Diagnostics, func(f validate.Finding) bool { return f.Severity == validate.SeverityWarning })
	if check, err := s.checkDraft(ctx, out.Draft, nil, nil); err != nil {
		log.Printf("wiki: check draft %s after a save: %v", out.Draft, err)
		answer.ValidationUnavailable = true
	} else {
		answer.ValidationErrors = toolFindings(check.result.Files, blocking)
	}
	return json.Marshal(answer)
}

// pageExists reports whether the published wiki, or draft, has the page file.
func (s *server) pageExists(ctx context.Context, draft, file string) (bool, error) {
	var store backend.Store = s.src
	if draft != "" {
		var err error
		if store, err = s.draftSource(draft); err != nil {
			return false, err
		}
	} else if !s.isLoaded() {
		return false, s.waitingErr()
	}
	files, err := store.List(ctx)
	if err != nil {
		return false, fmt.Errorf("wiki: list the pages: %w", err)
	}
	for _, f := range files {
		if f.Path == file {
			return true, nil
		}
	}
	return false, nil
}

// toolDraft is a draft as wiki.list_drafts and wiki.get_draft answer it: the row of
// wiki.drafts.list, in fewer words.
type toolDraft struct {
	Draft    string   `json:"draft"`
	Name     string   `json:"name"`
	Pages    []string `json:"pages"`
	Creator  string   `json:"creator,omitempty"`
	Assignee string   `json:"assignee,omitempty"`
	Updated  string   `json:"updated,omitempty"`
	// Errors is null when the draft could not be checked; Problem says why.
	Errors  *int   `json:"validation_errors"`
	Problem string `json:"problem,omitempty"`
	// Suggestions and Comments are open; null when they could not be read.
	Suggestions *int `json:"open_suggestions"`
	Comments    *int `json:"open_comments"`
	// Signatures is "" for a draft that needs none, else "signed", "waiting" or
	// "unknown".
	Signatures string `json:"signatures,omitempty"`
	Waiting    int    `json:"signers_missing,omitempty"`
}

func toolDraftOf(r draftRow) toolDraft {
	d := toolDraft{
		Draft: r.ID, Name: r.Name, Pages: r.Pages, Creator: r.CreatorName, Assignee: r.AssigneeName,
		Updated: r.Updated, Errors: r.Errors, Problem: r.Error,
	}
	if r.Review != nil {
		d.Suggestions, d.Comments = &r.Review.Suggestions, &r.Review.CommentsOpen
	}
	switch sg := r.Signatures; {
	case sg == nil:
		d.Signatures = "unknown"
	case sg.Waiting:
		d.Signatures, d.Waiting = "waiting", sg.People+sg.AnyOf
	case sg.Needed:
		d.Signatures = "signed"
	}
	return d
}

// listDraftsTool is wiki.list_drafts.
func (s *server) listDraftsTool(ctx context.Context, body []byte) ([]byte, error) {
	raw, err := s.draftsList(ctx, body)
	if err != nil {
		return nil, err
	}
	var list struct {
		Drafts []draftRow `json:"drafts"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	out := struct {
		Drafts    []toolDraft `json:"drafts"`
		Truncated bool        `json:"truncated,omitempty"`
	}{Drafts: []toolDraft{}}
	for i, r := range list.Drafts {
		if out.Truncated = i == maxListedDrafts; out.Truncated {
			break
		}
		out.Drafts = append(out.Drafts, toolDraftOf(r))
	}
	return json.Marshal(out)
}

// toolSigner is a page of a draft that waits for signatures.
type toolSigner struct {
	Path    string   `json:"path"`
	Missing []string `json:"missing,omitempty"`
	// AnyOf: one of these has to sign.
	AnyOf   []string `json:"any_of,omitempty"`
	Problem string   `json:"problem,omitempty"`
}

// getDraftTool is wiki.get_draft: wiki.draft.details, with who has yet to sign and
// where the suggestions are.
func (s *server) getDraftTool(ctx context.Context, body []byte) ([]byte, error) {
	draft, err := draftArg(body)
	if err != nil {
		return nil, fmt.Errorf("%w: take it from wiki_list_drafts", err)
	}
	raw, err := s.draftDetails(ctx, body)
	if err != nil {
		return nil, err
	}
	var d draftDetailsOut
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, err
	}
	out := struct {
		toolDraft
		Changes          []changeOut   `json:"changes"`
		ValidationErrors []toolFinding `json:"validation_errors"`
		// Pending are the pages with suggestions nobody has settled.
		Pending       []pendingPage  `json:"suggestions,omitempty"`
		DraftComments []namedComment `json:"comments"`
		Signers       []toolSigner   `json:"waiting_for,omitempty"`
	}{toolDraft: toolDraftOf(d.draftRow), Changes: d.Changes, ValidationErrors: toolFindings(d.Diagnostics, blocking), DraftComments: d.Comments}
	tally, err := s.tallyReviews(ctx, draft)
	if err != nil {
		return nil, err
	}
	out.Pending = tally.pending
	if d.Signatures == nil || d.Signatures.Waiting {
		signs, err := s.loadSigns(ctx, draft)
		if err != nil {
			return nil, fmt.Errorf("wiki: who has to sign draft %s: %w", draft, err)
		}
		for i := range signs.pages {
			if p := &signs.pages[i]; !p.State.Satisfied {
				out.Signers = append(out.Signers, toolSigner{p.Path, p.State.Missing, p.State.MissingAnyOf, p.Problem})
			}
		}
	}
	return json.Marshal(out)
}
