package main

import (
	"context"
	"errors"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni/plugin"
)

// unreadable lists its files and cannot read them.
type unreadable struct{ *wtView }

func (unreadable) Read(context.Context, string) ([]byte, error) { return nil, errors.New("timeout") }

func codeOf(err error) string {
	var ce *plugin.CodedError
	if errors.As(err, &ce) {
		return ce.Code
	}
	return ""
}

func TestNotFound_Code(t *testing.T) {
	s, r := wtServer(t, map[string]string{"a.md": page("A", "")})
	r.newDraft("d", "ana@example.com", nil)

	for _, c := range []struct {
		name    string
		handler func(context.Context, []byte) ([]byte, error)
		req     map[string]any
		message string
	}{
		{"page", s.page, map[string]any{"path": "no.md"}, "wiki: page not found: no"},
		{"page in a draft", s.page, map[string]any{"slug": "no", "draft": "d"}, `wiki: page not found in draft d: no (fake: no file "no.md" in "d")`},
		{"history", s.history, map[string]any{"slug": "no"}, "wiki: page not found: no"},
		{"history in a draft", s.history, map[string]any{"slug": "no", "draft": "d"}, "wiki: page not found in draft d: no"},
		{"get_page", s.getPageTool, map[string]any{"slug": "no"}, "wiki: page not found: no"},
		{"image.save", s.imageSave, map[string]any{"slug": "no", "ref": "images/x.png", "file_id": "f"}, "wiki: page not found: no"},
		{"save", s.save, map[string]any{"slug": "no", "body": "x"}, `wiki: page not found: no (send base_version "" to create it)`},
	} {
		err := callHandlerErr(t, c.handler, c.req)
		if codeOf(err) != plugin.CodeNotFound || err.Error() != c.message {
			t.Errorf("%s: code %q, %v", c.name, codeOf(err), err)
		}
	}
	if codeOf(errPDFNotFound) != "NOT_FOUND" {
		t.Error("wiki.pdf's missing page has no code")
	}

	// A fault in looking is no answer that the page is missing.
	if err := callHandlerErr(t, s.page, map[string]any{"path": "a.md", "draft": "no-such-draft"}); err == nil || codeOf(err) != "" {
		t.Errorf("unknown draft: code %q, %v", codeOf(err), err)
	}
	s.gitAt = func(wt string) (backend.Store, error) { return unreadable{r.at(wt)}, nil }
	if err := callHandlerErr(t, s.page, map[string]any{"path": "a.md", "draft": "d"}); err == nil || codeOf(err) != "" {
		t.Errorf("failed read: code %q, %v", codeOf(err), err)
	}
}
