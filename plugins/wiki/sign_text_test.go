package main

import (
	"strings"
	"testing"
)

// TestSignTexts proves the lines the signatures view shows, through the two
// handlers that answer them: who must sign, who has, who is waited for, and a
// page's record.
func TestSignTexts(t *testing.T) {
	g := newSignRig(t)
	if st := g.state(t, ana); st.StatusText != "Signatures have not been requested." || st.SignedText != "" {
		t.Errorf("before asking: %+v", st.signTexts)
	}
	g.request(t, cam)
	g.sign(t, ana, "guides/a.md")

	st := g.state(t, ana)
	a := st.page(t, "guides/a.md")
	if !strings.HasPrefix(st.StatusText, "Signatures requested by cam@example.com, ") {
		t.Errorf("status %q", st.StatusText)
	}
	if want := "guides/a.md: " + strings.Join(a.Signers, "; "); !strings.Contains(st.SignersText, want) {
		t.Errorf("signers %q, want %q", st.SignersText, want)
	}
	if want := "guides/a.md: Ana Example <ana@example.com>"; !strings.Contains(st.SignedText, want) || !strings.Contains(st.SignedText, a.Signed[0].At) {
		t.Errorf("signed %q, want %q", st.SignedText, want)
	}
	if !strings.Contains(st.WaitingText, "guides/a.md: ben@example.com") || strings.Contains(st.WaitingText, "guides/a.md: ana@") {
		t.Errorf("waiting %q", st.WaitingText)
	}

	var hist struct{ signTexts }
	if err := call(as(ana), g.s.signaturesHistory, map[string]any{"path": "guides/a.md"}, &hist); err != nil {
		t.Fatal(err)
	}
	if hist.StatusText != "Record of signatures on guides/a.md." ||
		!strings.Contains(hist.SignedText, "Ana Example <ana@example.com>") || !strings.HasSuffix(hist.SignedText, "signed") {
		t.Errorf("history %+v", hist.signTexts)
	}
}
