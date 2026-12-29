package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxDraftName is the longest name a draft is renamed to, in characters.
const maxDraftName = 100

// draftRename is wiki.draft.rename.
//
// Request: { draft, name }. Answer: { ok: true, name }, the name as kept. Only
// what people call the draft changes. Its id stays, so links to it, open
// editors, comments, signatures and requests for them stay with it. See
// setDetail.
//
// **Requires:** draft existing; name one line with a letter or digit, at most
// maxDraftName characters, that no other draft goes by; the git backend.
// **On error:** a malformed request, an unknown draft, a refused name, or
// details that moved twice.
func (s *server) draftRename(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft string `json:"draft"`
		Name  string `json:"name"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	if draft == "" {
		return nil, errors.New("wiki: draft is required")
	}
	name := strings.TrimSpace(req.Name)
	switch {
	case strings.IndexFunc(name, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) < 0:
		return nil, errors.New("wiki: a draft's name needs a letter or a digit")
	case strings.ContainsFunc(name, unicode.IsControl):
		return nil, errors.New("wiki: a draft's name must be one line")
	case utf8.RuneCountInString(name) > maxDraftName:
		return nil, fmt.Errorf("wiki: a draft's name can be at most %d characters long", maxDraftName)
	}
	if _, err := s.draftFiles(); err != nil {
		return nil, err
	}
	rows, err := s.draftRows(ctx)
	if err != nil {
		return nil, fmt.Errorf("wiki: rename draft %s: %w", draft, err)
	}
	for _, d := range rows {
		if d.ID != draft && strings.EqualFold(strings.TrimSpace(baseRow(d).Name), name) {
			return nil, fmt.Errorf("wiki: another draft is called %q", baseRow(d).Name)
		}
	}
	if err := s.setDetail(ctx, draft, "name", name); err != nil {
		return nil, fmt.Errorf("wiki: rename draft %s: %w", draft, err)
	}
	return json.Marshal(struct {
		OK   bool   `json:"ok"`
		Name string `json:"name"`
	}{true, name})
}
