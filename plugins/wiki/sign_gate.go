package main

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/validate"
)

// Signatures in the publish gate.
//
// What people signed is the draft's copy of a page. What reaches trunk is
// git's merge, which differs when trunk changed the same page, or an image it
// shows, after the draft branched. So the gate never works a merge out for
// itself: it has git merge trunk into the draft first, and looks at the result.
// After that the draft contains trunk, and publishing it yields exactly the
// tree that was looked at.
//
// The gate works in passes (publishGate). Each reads everything again, and
// either refuses, or makes one commit to the draft and starts over, or finds
// nothing left to write and publishes. A pass takes nothing on trust from the
// one before, so a publish that stops anywhere is carried on by the next one.
//
// **invariant:** a publish is pinned to a draft commit and a trunk commit at
// which every page that needs signatures had them, for the page as it then
// reaches trunk, and held the `signed:` key made from them. A deletion counts as
// such a page when the page names signers; it leaves no key, only records.
// **invariant:** the `signed:` key of a page a draft brings to trunk is one
// this gate made or trunk's own, whatever the draft held.

// unsignedReason is why a page stops a publish.
type unsignedReason string

const (
	// unsignedMissing: people still have to sign it.
	unsignedMissing unsignedReason = "missing"
	// unsignedPublishedChanged: it was signed, and then the published page, or
	// an image on it, changed. The draft now holds both changes, to be signed;
	// when the draft deletes the page, its deletion has to be signed again.
	unsignedPublishedChanged unsignedReason = "published_changed"
	// unsignedUndetermined: who must sign it, or what it shows, cannot be read.
	unsignedUndetermined unsignedReason = "undetermined"
	// unsignedUnavailable: there is nowhere to record a signature.
	unsignedUnavailable unsignedReason = "unavailable"
)

// unsignedPage is one page that stops a publish.
type unsignedPage struct {
	Path    string         `json:"path"`
	Reason  unsignedReason `json:"reason"`
	Message string         `json:"message"`
	// Missing are the people who still have to sign it.
	Missing []string `json:"missing"`
	// AnyOf are people of whom one has to sign it as well, when none has.
	AnyOf []string `json:"any_of,omitempty"`
	// Correction is why the page cannot keep its published signatures, on a
	// publish that asked for it.
	Correction []refusalOut `json:"correction,omitempty"`
}

// refusalOut is one sign.Refusal as a handler answers it.
type refusalOut struct {
	Code    sign.RefusalCode `json:"code"`
	Message string           `json:"message"`
}

func refusalsOut(c sign.Correction) []refusalOut {
	var out []refusalOut
	for _, r := range c.Refusals {
		out = append(out, refusalOut(r))
	}
	return out
}

// minorOut says whether a minor correction is possible, for a page or a draft.
type minorOut struct {
	Possible bool         `json:"possible"`
	Why      string       `json:"why,omitempty"`
	Reasons  []refusalOut `json:"reasons,omitempty"`
}

// minorCorrection is the whole draft's minorOut, from its pages'.
func (d *draftSigns) minorCorrection(pages []signPageOut) minorOut {
	short := 0
	for _, p := range pages {
		if p.MinorCorrection == nil {
			continue
		}
		short++
		if !p.MinorCorrection.Possible {
			return minorOut{Why: "Some pages can't keep the signatures they have."}
		}
	}
	switch {
	case d.unavailable:
		return minorOut{Why: "Signatures are unavailable, so a minor correction can't be recorded."}
	case short == 0:
		return minorOut{Why: "No page is waiting for a signature."}
	}
	return minorOut{Possible: true}
}

// correction is whether p may keep the signatures trunk's copy has, and the
// page that would ship.
func (s *server) correction(ctx context.Context, d *draftSigns, p *signPage) (sign.Correction, error) {
	version := d.trees.tree.Files()[p.Path]
	for _, f := range d.trees.changes.Files {
		if f.Path == p.Path {
			version = f.OldVersion
		}
	}
	base, err := s.pageCopy(ctx, version)
	if err != nil {
		return sign.Correction{}, fmt.Errorf("wiki: read %s as it was when draft %s began: %w", p.Path, d.draft, err)
	}
	return sign.MinorCorrection(p.Published, sign.Page{Bytes: p.Source, Exists: p.Source != nil}, base), nil
}

// bothChanged are the files the draft and trunk have both changed, and not to
// the same bytes, since the draft branched or last took trunk in.
func (t draftTrees) bothChanged() []string {
	var out []string
	trunk := t.trunk.Files()
	for _, f := range t.changes.Files {
		if v := trunk[f.Path]; v != f.OldVersion && v != f.Version {
			out = append(out, f.Path)
		}
	}
	return out
}

// needsTrunk reports whether trunk has to be merged into the draft before
// anything can be said about what publishing it yields.
//
// When it answers false with trunk ahead, no page a signature matters to is
// touched by the merge: no file was changed on both sides (a file trunk renamed
// counts, since it is gone from its path), so every file is the draft's or
// trunk's whole; no page the draft changes needs signatures; and no page only
// trunk changed shows an image the draft changes.
func (t draftTrees) needsTrunk(d *draftSigns) bool {
	if t.changes.Base == t.changes.Trunk {
		return false
	}
	if len(t.bothChanged()) > 0 || slices.ContainsFunc(d.pages, func(p signPage) bool { return p.Requirement.Status != sign.None }) {
		return true
	}
	trunk, tree := t.trunk.Files(), t.tree.Files()
	mine := map[string]bool{}
	var changed []string
	for _, f := range t.changes.Files {
		mine[f.Path] = true
		changed = append(changed, f.Path)
	}
	merged := validate.DraftView(t.trunk, t.tree, changed, nil, nil)
	for _, f := range changed {
		for _, v := range []*validate.View{merged, validate.NewView(t.trunk, nil, nil)} {
			for _, ref := range v.InboundAll(f) {
				if ref.Img && !mine[ref.From] && trunk[ref.From] != tree[ref.From] {
					return true
				}
			}
		}
	}
	return false
}

// publishRun is one wiki.draft.publish, across its passes.
type publishRun struct {
	draft, message string
	minor          bool
	skipLogs       bool // of guides: changeLogGate
	// head is the last commit this run made, or the one it was asked to publish;
	// "" before either. The next pass must find the draft at it, or someone else
	// saved in between.
	head string
	// before is each page as it stood when trunk was merged into the draft; nil
	// until this run does that.
	before map[string]signedBefore
}

type signedBefore struct {
	satisfied   bool
	fingerprint string
}

// publishedChanged reports whether merging trunk in is what left p without its
// signatures.
func (r *publishRun) publishedChanged(p *signPage) bool {
	if r.before == nil {
		return false
	}
	was, known := r.before[p.Path]
	return !known || was.satisfied && was.fingerprint != p.Fingerprint
}

// unsignedOf describes a page that stops the publish.
func (d *draftSigns) unsignedOf(p *signPage, publishedChanged bool) unsignedPage {
	out := unsignedPage{Path: p.Path, Missing: append([]string{}, p.State.Missing...), AnyOf: p.State.MissingAnyOf}
	outdated := p.Change == changedDeleted && slices.ContainsFunc(p.State.Stale, func(s sign.Stale) bool {
		return s.Reason == sign.ReasonPageChanged && sign.IsDeletion(s.Event.Fingerprint)
	})
	switch {
	case p.Requirement.Status == sign.Unknown:
		out.Reason, out.Message = unsignedUndetermined, "Who must sign the page can't be read: "+p.Requirement.Why+"."
	case p.Problem != "":
		out.Reason, out.Message = unsignedUndetermined, "The page can't be signed: "+p.Problem+"."
	case d.unavailable:
		out.Reason, out.Message = unsignedUnavailable, "The page needs signatures, and signatures are unavailable until an operator applies the wiki plugin's schema."
	case outdated:
		out.Reason = unsignedPublishedChanged
		out.Message = "The published page, or an image on it, changed after its deletion was signed. Ask " + p.waiting() + " to look at it and sign again."
	case publishedChanged:
		out.Reason = unsignedPublishedChanged
		out.Message = "The published page, or an image on it, changed after this page was signed. That change is now in the draft: ask " +
			p.waiting() + " to read the page and sign it again."
	default:
		out.Reason, out.Message = unsignedMissing, "Waiting for "+p.waiting()+" to sign."
		if len(p.State.MissingAnyOf) > 0 {
			out.Message += " The draft " + p.groupWhy() + ", which one of its current signers has to approve."
		}
	}
	return out
}

// waiting names who p still waits for: everybody who must sign, and the group
// of whom one is enough.
func (p *signPage) waiting() string {
	who := strings.Join(p.State.Missing, ", ")
	if group := p.State.MissingAnyOf; len(group) > 0 {
		if who != "" {
			who += " and "
		}
		if len(group) > 1 {
			who += "one of "
		}
		who += strings.Join(group, ", ")
	}
	return who
}

// signaturesGate is the gate's look at signatures in one pass. Exactly one of
// three things comes back: an answer that refuses the publish; again, after one
// commit to the draft, to start another pass; or the rows to record once the
// publish lands, none when no page in it needs signatures.
//
// **Ensures:** nothing is written before a refusal for missing signatures that
// the draft alone shows.
func (s *server) signaturesGate(ctx context.Context, run *publishRun, t draftTrees) (refused *publishOutcome, again bool, rows []signRow, err error) {
	d, err := s.signsAt(ctx, t)
	if err != nil {
		return nil, false, nil, err
	}
	var unsigned []unsignedPage
	kept := map[string][]byte{} // the pages that keep trunk's signatures, as they ship
	for i := range d.pages {
		p := &d.pages[i]
		if p.State.Satisfied {
			continue
		}
		u := d.unsignedOf(p, run.publishedChanged(p))
		// A page that was signed here and lost it to trunk's change is refused
		// once even on a minor correction, which was asked for before that.
		if run.minor && !d.unavailable && !run.publishedChanged(p) {
			c, err := s.correction(ctx, d, p)
			if err != nil {
				return nil, false, nil, err
			}
			if c.Allowed() {
				kept[p.Path] = c.Page
				continue
			}
			u.Correction = refusalsOut(c)
		}
		unsigned = append(unsigned, u)
	}
	if len(unsigned) > 0 {
		return run.refuse(statusUnsigned, d, unsigned), false, nil, nil
	}
	if t.needsTrunk(d) {
		refused, err = s.mergeTrunk(ctx, run, d)
		return refused, refused == nil, nil, err
	}
	ops, names, unsigned, err := d.signedOps(kept)
	if err != nil {
		return nil, false, nil, err
	}
	if len(unsigned) > 0 {
		return run.refuse(statusUnsigned, d, unsigned), false, nil, nil
	}
	if len(ops) > 0 {
		refused, err = s.gateCommit(ctx, run, d.head, backend.CommitRequest{
			Message: "Record the signatures of " + strings.Join(names, ", "), Ops: ops,
		})
		return refused, refused == nil, nil, err
	}
	return nil, false, s.publishRows(ctx, d, kept), nil
}

func (r *publishRun) refuse(status string, d *draftSigns, pages []unsignedPage) *publishOutcome {
	return &publishOutcome{Status: status, Draft: r.draft, Head: d.head, Trunk: d.trunk, Unsigned: pages}
}

// signedOps are the writes that give every page the `signed:` key it must reach
// trunk with, leaving out pages that have it, and the pages' paths. The key
// names everybody whose signature counts, so also someone who approved that the
// page no longer names them. A deleted page has no key to write.
//
// **Requires:** every page of d has its signatures or is in kept.
// **On a page the key cannot be written to:** it is in unsigned.
// **On a write that would change what was signed:** an error.
func (d *draftSigns) signedOps(kept map[string][]byte) (ops []backend.CommitOp, names []string, unsigned []unsignedPage, err error) {
	files := d.trees.tree.Files()
	for i := range d.pages {
		p := &d.pages[i]
		var page []byte
		corrected, isKept := kept[p.Path]
		switch {
		case isKept:
			page = corrected
		case p.Change == changedDeleted:
			continue
		case p.Requirement.Status == sign.Required:
			var entries []sign.SignedEntry
			for _, e := range p.State.Counting {
				so := signerOf(e, "")
				entries = append(entries, sign.SignedEntry{Email: so.Email, Name: so.Name, Title: so.Title,
					SignedAt: so.At, Meaning: so.Meaning, Fingerprint: so.Fingerprint})
			}
			page, err = sign.WriteSigned(p.Source, entries)
		case p.Stray:
			page, err = sign.KeepSigned(p.Source, p.Published.Bytes)
		default:
			continue
		}
		if err != nil {
			unsigned = append(unsigned, unsignedPage{Path: p.Path, Reason: unsignedUndetermined, Missing: []string{},
				Message: "The signed: block can't be written in the page's settings: " + strings.TrimPrefix(err.Error(), "sign: ") + "."})
			err = nil
			continue
		}
		if bytes.Equal(page, p.Source) {
			continue
		}
		if !isKept {
			fp := p.Fingerprint
			if fp != "" {
				if fp, err = sign.Fingerprint(p.Path, page, blobsOf(files)); err != nil {
					return nil, nil, nil, fmt.Errorf("wiki: fingerprint %s: %w", p.Path, err)
				}
			}
			if fp != p.Fingerprint || !bytes.Equal(sign.Strip(page), sign.Strip(p.Source)) {
				return nil, nil, nil, fmt.Errorf("wiki: recording the signatures of %s would change the page that was signed; nothing was published", p.Path)
			}
		}
		base := files[p.Path]
		ops = append(ops, backend.CommitOp{Op: backend.OpWrite, Path: p.Path, Content: page, Base: &base})
		names = append(names, p.Path)
	}
	return ops, names, unsigned, nil
}

// mergeTrunk has git merge the trunk commit d was read at into the draft. Files
// git cannot merge are the conflict answer a publish gives.
//
// A page both sides changed may hold a `signed:` key an earlier, unfinished run
// wrote, which would conflict with the one trunk has gained and which nobody
// could resolve: saves may not touch it. So those are put back to what they
// were when the draft branched, in a commit and a pass of their own.
func (s *server) mergeTrunk(ctx context.Context, run *publishRun, d *draftSigns) (*publishOutcome, error) {
	both := map[string]bool{}
	for _, p := range d.trees.bothChanged() {
		both[p] = strings.HasSuffix(p, ".md")
	}
	var ops []backend.CommitOp
	var names []string
	for _, f := range d.trees.changes.Files {
		if !both[f.Path] || f.Version == "" {
			continue
		}
		draft, err := s.pageCopy(ctx, f.Version)
		if err != nil {
			return nil, fmt.Errorf("wiki: read %s of draft %s: %w", f.Path, d.draft, err)
		}
		base, err := s.pageCopy(ctx, f.OldVersion)
		if err != nil {
			return nil, fmt.Errorf("wiki: read %s as it was when draft %s began: %w", f.Path, d.draft, err)
		}
		page, err := sign.KeepSigned(draft.Bytes, base.Bytes)
		if err != nil || bytes.Equal(page, draft.Bytes) {
			continue // the merge then says what is wrong
		}
		ops = append(ops, backend.CommitOp{Op: backend.OpWrite, Path: f.Path, Content: page, Base: &f.Version})
		names = append(names, f.Path)
	}
	if len(ops) > 0 {
		return s.gateCommit(ctx, run, d.head, backend.CommitRequest{
			Message: "Take the signatures of " + strings.Join(names, ", ") + " back out, to merge the published page", Ops: ops,
		})
	}
	before := map[string]signedBefore{}
	for _, p := range d.pages {
		before[p.Path] = signedBefore{satisfied: p.State.Satisfied, fingerprint: p.Fingerprint}
	}
	out, err := s.gateCommit(ctx, run, d.head, backend.CommitRequest{
		Message: "Bring in the published changes", MergeTrunk: d.trunk,
	})
	if out == nil && err == nil {
		run.before = before
	}
	return out, err
}

// gateCommit makes one commit to the draft, pinned to the head the pass read.
// nil and no error means it was made.
//
// **On a save that landed first:** the moved answer.
// **On an error:** the commit may or may not have been made. Either is safe: the
// next publish reads the draft as it is.
func (s *server) gateCommit(ctx context.Context, run *publishRun, head string, req backend.CommitRequest) (*publishOutcome, error) {
	req.Worktree, req.ExpectHead = run.draft, head
	res, err := s.commit(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("wiki: publish draft %s: nothing was published: %w", run.draft, err)
	}
	switch res.Status {
	case backend.StatusCommitted:
		run.head = res.Commit
		s.moveSchedule(ctx, run.draft, head, res.Commit)
		// A commit that merges trunk changes more than its ops name.
		var paths []string
		if req.MergeTrunk == "" {
			paths = opPaths(req.Ops)
		}
		s.announce(run.draft, res.Commit, paths)
		return nil, nil
	case backend.StatusMoved:
		return &publishOutcome{Status: statusMoved, Draft: run.draft, Head: res.Head}, nil
	case backend.StatusConflict:
		return &publishOutcome{Status: statusConflict, Draft: run.draft, Trunk: res.Trunk, Files: res.Files}, nil
	case backend.StatusTrunkMoved:
		return &publishOutcome{Status: statusTrunkMoved, Draft: run.draft, Trunk: res.Trunk}, nil
	}
	return nil, fmt.Errorf("wiki: publish draft %s: the git plugin answered %q", run.draft, res.Status)
}

// describeUnsigned is the text of an unsigned refusal for clients that read
// errors, not statuses.
func describeUnsigned(pages []unsignedPage) string {
	parts := make([]string, 0, maxNamedErrors+1)
	for i, p := range pages {
		if i == maxNamedErrors {
			parts = append(parts, fmt.Sprintf("and %d more pages", len(pages)-maxNamedErrors))
			break
		}
		msg := p.Message
		for _, c := range p.Correction {
			msg += " It can't be a minor correction: " + c.Message + "."
		}
		parts = append(parts, p.Path+": "+msg)
	}
	return strings.Join(parts, " ")
}
