package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni/plugin"
)

// Recording a publish that carries signatures.
//
// The rows can only be written once the publish has landed, when nothing may
// undo it, and a crash in between would lose them. So what is to be recorded is
// first written to the draft's details (publish.json), and the draft is kept
// until it has been: publish.json and the draft's own branch say, at any later
// time, whether the publish landed and what is left to do. Publishing the draft
// again finishes it, and discarding it is refused until then.

// publishFile holds a publishRecord on a draft's details branch.
const publishFile = "publish.json"

// recordTime bounds what follows a landed publish. It does not use the caller's
// time: a client that has gone away must not leave the record unfinished.
const recordTime = 20 * time.Second

// publishRecord is what to record when Head lands.
type publishRecord struct {
	Schema int `json:"schema"`
	// Head is the draft commit the publish is pinned to.
	Head string `json:"head"`
	// RequestID is the draft's request for signatures, which the rows join.
	RequestID string `json:"request_id"`
	// Rows are complete but for the trunk commit, batch and sequence number.
	Rows []signRow `json:"rows"`
}

// publishRows are the rows a publish of d is to leave: a published row for each
// signature that counts, referring to it, and a corrected row for each page in
// kept. A deletion's rows are under the path of the page that goes. The person on
// them is the publisher.
func (s *server) publishRows(ctx context.Context, d *draftSigns, kept map[string][]byte) []signRow {
	var rows []signRow
	id, _ := plugin.IdentityFromContext(ctx)
	by := signRow{Repo: s.signs.repo, Draft: d.draft, DraftCommit: d.head, UserID: id.UserID, Email: sign.NormaliseEmail(id.Email)}
	add := func(p *signPage, kind sign.Kind, meaning, refersTo string) {
		r := by
		r.Kind, r.PagePath, r.Fingerprint, r.PageVersion = kind, p.Path, p.Fingerprint, p.Version
		r.Meaning, r.RefersTo = meaning, refersTo
		rows = append(rows, r)
	}
	for i := range d.pages {
		p := &d.pages[i]
		if _, ok := kept[p.Path]; ok {
			add(p, sign.KindCorrected, "", "")
			continue
		}
		for _, e := range p.State.Counting {
			add(p, sign.KindPublished, e.Meaning, e.ID)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	name := by.Email
	if s.signs.people != nil && id.UserID != "" {
		if a, err := s.signs.people.Account(ctx, id.UserID); err != nil {
			log.Printf("wiki: the name of publisher %s: %v", id.UserID, err) // the id and address are kept
		} else if n := strings.Join(strings.Fields(a.Name), " "); n != "" {
			name = n
		}
	}
	for i := range rows {
		rows[i].Name = name
	}
	return rows
}

// planRecord writes what a publish of head is to record to the draft's details.
// It replaces the plan of an earlier run whose publish did not land.
func (s *server) planRecord(ctx context.Context, draft, head string, rows []signRow) (publishRecord, error) {
	// A correction can happen on a draft nobody asked to sign; its rows still
	// need the id that ties them to this draft.
	req, err := s.updateSignRequest(ctx, draft, func(r *signRequest) bool { return r.ID == "" })
	if err != nil {
		return publishRecord{}, err
	}
	rec := publishRecord{Schema: 1, Head: head, RequestID: req.ID, Rows: rows}
	for i := range rec.Rows {
		rec.Rows[i].RequestID = req.ID
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return publishRecord{}, err
	}
	_, err = s.writeMeta(ctx, draft, nil, []backend.MetaOp{{Op: backend.MetaPut, Name: publishFile, Content: raw}})
	return rec, err
}

// recordPublish adds the rows of a landed publish that are not there yet.
//
// **Ensures:** nil means each of rec's rows exists, in a batch that is whole.
// Running it again adds nothing. Two processes finishing one publish at the
// same moment are kept apart by the table's unique constraint; at worst a
// publish is recorded twice, with the same meaning.
// **On error:** some rows may have been added; they do not count, and the next
// run adds the whole rest again.
func (s *server) recordPublish(ctx context.Context, rec publishRecord, trunk string) error {
	if s.signs.store == nil {
		return errSignaturesUnavailable
	}
	left := func() ([]signRow, []signRow, error) {
		taken, err := s.signs.store.Request(ctx, rec.RequestID)
		whole := wholeBatches(taken)
		return taken, slices.DeleteFunc(slices.Clone(rec.Rows), func(r signRow) bool {
			return slices.ContainsFunc(whole, func(have signRow) bool {
				return have.Kind == r.Kind && have.PagePath == r.PagePath && have.RefersTo == r.RefersTo && have.DraftCommit == r.DraftCommit
			})
		}), err
	}
	taken, rows, err := left()
	if err != nil || len(rows) == 0 {
		return err
	}
	for _, r := range rows {
		if !r.recordable(taken) {
			return fmt.Errorf("wiki: %s of draft %s does not describe a publish of it", publishFile, rec.Rows[0].Draft)
		}
	}
	batch := newUUID()
	for i := range rows {
		r := &rows[i]
		r.TrunkCommit, r.BatchID, r.BatchSize = trunk, batch, len(rows)
		r.Seq = nextSeq(taken, r.PagePath, r.Email)
		taken = append(taken, *r)
	}
	if _, err = s.signs.store.Insert(ctx, rows); err == nil {
		return nil
	}
	if _, rows, rerr := left(); rerr == nil && len(rows) == 0 {
		return nil // the reply was lost, or another process recorded it
	}
	return err
}

// recordable reports whether r is a row a publish can leave: a correction, or
// the publishing of a signature that is in taken for the same page and text.
//
// The plan is read back from the draft's details, which the git plugin lets its
// writers change, so without this a forged one would have the wiki write
// anybody's signature.
func (r signRow) recordable(taken []signRow) bool {
	switch r.Kind {
	case sign.KindCorrected:
		return r.RefersTo == ""
	case sign.KindPublished:
		return slices.ContainsFunc(taken, func(s signRow) bool {
			return s.ID == r.RefersTo && s.Kind == sign.KindSigned && s.PagePath == r.PagePath && s.Fingerprint == r.Fingerprint
		})
	}
	return false
}

// finishPublish does what is left once rec's publish has landed at trunk
// commit: records it, then deletes the draft. The answer is always published.
func (s *server) finishPublish(ctx context.Context, draft string, rec publishRecord, commit string) publishOutcome {
	out := publishOutcome{Status: statusPublished, Draft: draft, OK: true, Commit: commit}
	if err := s.recordPublish(ctx, rec, commit); err != nil {
		log.Printf("wiki: draft %s is published at %s, and its signatures are not recorded as published: %v", draft, commit, err)
		out.Unrecorded = true
		out.Message = "The draft is published, but the record of its signatures could not be finished. " +
			"The draft was kept for that: publish it again to finish the record."
		return out
	}
	drafter, err := s.drafter()
	if err == nil {
		err = drafter.DiscardDraft(ctx, draft)
	}
	if err != nil {
		log.Printf("wiki: draft %s is published and could not be deleted: %v", draft, err)
		out.Message = "The draft is published, but could not be deleted. You can discard it."
	}
	return out
}

// errUnrecorded is a publish that landed and is not recorded yet.
var errUnrecorded = errors.New("the record of its last publish could not be finished")

// settlePublish looks for a publish of the draft that landed and was not
// finished, and records it. It returns the record and the trunk commit when
// everything in the draft is published, so that only deleting it is left; nil
// when there is nothing to settle or the draft has changes of its own.
//
// The trunk commit is the one found now. It contains the draft commit, which
// each row names, and is the merge itself unless trunk has moved on since.
//
// **On a landed publish that cannot be recorded:** an error wrapping
// errUnrecorded, unless everything in the draft is published: then the caller
// meets the failure again in finishPublish, and can say the publish stands.
func (s *server) settlePublish(ctx context.Context, draft string) (*publishRecord, string, error) {
	st, err := s.readMeta(ctx, draft, publishFile)
	if err != nil {
		return nil, "", fmt.Errorf("wiki: details of draft %s: %w", draft, err)
	}
	raw, ok := st.Files[publishFile]
	if !ok {
		return nil, "", nil
	}
	var rec publishRecord
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Head == "" {
		log.Printf("wiki: draft %s: %s cannot be read, so it is ignored: %v", draft, publishFile, err)
		return nil, "", nil
	}
	ch, err := s.changes(ctx, draft)
	if err != nil {
		return nil, "", fmt.Errorf("wiki: changes of draft %s: %w", draft, err)
	}
	if ch.Base != rec.Head {
		return nil, "", nil // it did not land
	}
	if ch.Head == rec.Head {
		return &rec, ch.Trunk, nil
	}
	if err := s.recordPublish(ctx, rec, ch.Trunk); err != nil {
		return nil, "", fmt.Errorf("wiki: draft %s: %w: %w", draft, errUnrecorded, err)
	}
	_, err = s.writeMeta(ctx, draft, nil, []backend.MetaOp{{Op: backend.MetaDelete, Name: publishFile}})
	return nil, "", err
}
