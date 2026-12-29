package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"

	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// statusUnchanged is the status of a restore that had nothing to do.
const statusUnchanged = "unchanged"

// historyRestore is wiki.history.restore { slug | path, version, draft? }: the
// page as it was at version, one wiki.history names, saved to the draft, or to a
// new one without it. A page that is gone comes back.
//
// Two things differ from a save of that text. It is saved with the errors it
// has, such as a link to a page that has moved since: they are the draft's to
// mend, and the publish gate holds them. And the page keeps the `signed:` key it
// has: who approved the old text is in the records, and has not approved this
// change.
//
// Answers wiki.save_many's, where saved has the errors in counts, or
// {status: "unchanged", draft} when the page is like that already, and then no
// draft is made.
func (s *server) historyRestore(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Slug    string `json:"slug"`
		Path    string `json:"path"`
		Version string `json:"version"`
		Draft   string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	file, err := resolvePagePath(req.Slug, req.Path)
	if err != nil {
		return nil, err
	}
	if isArchived(file) {
		return nil, errArchiveSave(file)
	}
	version, draft := strings.TrimSpace(req.Version), strings.TrimSpace(req.Draft)
	if version == "" {
		return nil, errors.New("wiki: restore: version is required")
	}
	versions, err := s.versions()
	if err != nil {
		return nil, err
	}
	if _, err := s.committer(); err != nil {
		return nil, err
	}
	old, err := versions.ReadVersion(ctx, version)
	if err != nil {
		return nil, fmt.Errorf("wiki: restore %s: read version %s: %w", file, version, err)
	}
	snap, err := s.val.Snapshot(ctx, draft)
	if err != nil {
		return nil, fmt.Errorf("wiki: restore %s: %w", file, err)
	}
	base := snap.Files()[file]
	now, err := s.pageCopy(ctx, base)
	if err != nil {
		return nil, fmt.Errorf("wiki: restore %s: %w", file, err)
	}
	keep := now
	if !now.Exists && draft != "" { // deleted in the draft, but published
		trunk, err := s.val.Snapshot(ctx, "")
		if err != nil {
			return nil, fmt.Errorf("wiki: restore %s: %w", file, err)
		}
		if keep, err = s.pageCopy(ctx, trunk.Files()[file]); err != nil {
			return nil, fmt.Errorf("wiki: restore %s: %w", file, err)
		}
	}
	text, err := sign.KeepSigned(old, keep.Bytes)
	if err != nil {
		return nil, plugin.Refusef(plugin.CodeNotAllowed,
			"wiki: restore %s: the settings of that version cannot hold the signatures the page has now; copy its text into the page instead", file)
	}
	if now.Exists && string(text) == string(now.Bytes) {
		return json.Marshal(saveOutcome{Status: statusUnchanged, Draft: draft})
	}
	title := strings.TrimSuffix(path.Base(file), ".md")
	if p, err := wikitree.ParsePage(file, text); err == nil {
		title = cmp.Or(p.Meta.Title, title)
	}
	source := string(text)
	out, err := s.saveFiles(ctx, saveJob{
		draft: draft, draftName: "Restore " + title, message: "Restore an earlier version of " + title,
		files:      []fileSave{{path: file, source: &source, removeFM: true, base: &base}},
		keepErrors: true,
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}
