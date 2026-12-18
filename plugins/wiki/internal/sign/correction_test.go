package sign

import (
	"strings"
	"testing"
)

// pg builds a page from front matter lines and a body.
func pg(body string, lines ...string) []byte {
	return []byte("---\n" + strings.Join(lines, "\n") + "\n---\n" + body)
}

const signedBlock = "signed:\n  - email: a@x.test\n    name: A\n    title: T\n    signed_at: 2030-01-01T00:00:00Z\n  - email: b@x.test\n    name: B\n    title: T\n    signed_at: 2030-01-02T00:00:00Z"

func codes(c Correction) []RefusalCode {
	var out []RefusalCode
	for _, r := range c.Refusals {
		out = append(out, r.Code)
	}
	return out
}

func TestMinorCorrectionRules(t *testing.T) {
	signers := "signatures: [a@x.test, b@x.test]"
	trunk := pg("old body\n", "title: T", "version: 2", signers, signedBlock)
	tests := []struct {
		name               string
		trunk, draft, base Page
		want               []RefusalCode
		reasonHas          string
	}{
		{"typo fix", Page{trunk, true}, Page{pg("new body\n", "title: T", "version: 2", signers), true}, Page{pg("old body\n", "title: T", "version: 2", signers), true}, nil, ""},
		{"not published", Page{}, Page{pg("x", "title: T", signers), true}, Page{}, []RefusalCode{RefusedNotPublished}, "not been published"},
		{"version changed", Page{trunk, true}, Page{pg("x\n", "title: T", "version: 3", signers), true}, Page{pg("x\n", "title: T", "version: 2", signers), true},
			[]RefusalCode{RefusedVersionChanged}, `"2" to "3"`},
		{"version changed, no base", Page{trunk, true}, Page{pg("x\n", "title: T", "version: 3", signers), true}, Page{},
			[]RefusalCode{RefusedVersionChanged}, ""},
		{"draft behind trunk, left version alone", Page{trunk, true}, Page{pg("x\n", "title: T", "version: 1", signers), true}, Page{pg("x\n", "title: T", "version: 1", signers), true}, nil, ""},
		{"draft behind but base unreadable", Page{trunk, true}, Page{pg("x\n", "title: T", "version: 1", signers), true}, Page{}, []RefusalCode{RefusedVersionChanged}, ""},
		{"versions compared as written", Page{pg("x", "version: 1.1", signers, signedBlock), true}, Page{pg("x", "version: 1.10", signers), true}, Page{pg("x", "version: 1.1", signers), true}, []RefusalCode{RefusedVersionChanged}, ""},
		{"signers changed", Page{trunk, true}, Page{pg("x\n", "version: 2", "signatures: [a@x.test]"), true}, Page{pg("x", "version: 2", signers), true}, []RefusalCode{RefusedSignersChanged}, "required signers changed"},
		{"signer added", Page{trunk, true}, Page{pg("x\n", "version: 2", "signatures: [a@x.test, b@x.test, c@x.test]"), true}, Page{}, []RefusalCode{RefusedSignersChanged}, ""},
		{"signers reordered and recased", Page{trunk, true}, Page{pg("x\n", "version: 2", "approvers: [B@x.test, a@x.test]"), true}, Page{}, nil, ""},
		{"signers removed from draft", Page{trunk, true}, Page{pg("x\n", "version: 2"), true}, Page{}, []RefusalCode{RefusedSignersChanged}, ""},
		{"draft signers unreadable", Page{trunk, true}, Page{[]byte("---\nsignatures: [a\n---\n"), true}, Page{}, []RefusalCode{RefusedVersionChanged, RefusedSignersUnreadable}, ""},
		{"trunk signers unreadable", Page{pg("x", "version: 2", "signatures: [a"), true}, Page{pg("x", "version: 2", signers), true}, Page{}, []RefusalCode{RefusedSignersUnreadable}, ""},
		{"trunk missing a signature", Page{pg("x", "version: 2", signers, "signed:\n  - email: a@x.test"), true}, Page{pg("x", "version: 2", signers), true}, Page{},
			[]RefusalCode{RefusedNotSigned}, "not signed by b@x.test"},
		{"trunk signed by case variant", Page{pg("x", "version: 2", signers, "signed:\n  - email: A@X.test\n  - email: B@x.test"), true}, Page{pg("x", "version: 2", signers), true}, Page{}, nil, ""},
		{"trunk signed block unreadable", Page{pg("x", "version: 2", signers, "signed: nope"), true}, Page{pg("x", "version: 2", signers), true}, Page{}, []RefusalCode{RefusedSignedUnreadable}, ""},
		{"nothing required anywhere", Page{pg("x", "version: 2"), true}, Page{pg("y", "version: 2"), true}, Page{}, []RefusalCode{RefusedNothingRequired}, ""},
		{"draft with a hand-written signed block still passes only on trunk's", Page{trunk, true}, Page{pg("x\n", "version: 2", signers, "signed:\n  - email: a@x.test"), true}, Page{}, nil, ""},
		{"several refusals in order", Page{trunk, true}, Page{pg("x\n", "version: 9", "signatures: [z@x.test]"), true}, Page{}, []RefusalCode{RefusedVersionChanged, RefusedSignersChanged}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := MinorCorrection(tc.trunk, tc.draft, tc.base)
			gc := codes(got)
			if len(gc) != len(tc.want) {
				t.Fatalf("refusals %v, want %v (%+v)", gc, tc.want, got.Refusals)
			}
			for i := range gc {
				if gc[i] != tc.want[i] {
					t.Fatalf("refusals %v, want %v", gc, tc.want)
				}
			}
			for _, r := range got.Refusals {
				if r.Message == "" {
					t.Errorf("refusal %v has no message", r.Code)
				}
			}
			if tc.reasonHas != "" && !strings.Contains(got.Refusals[0].Message, tc.reasonHas) {
				t.Errorf("message %q lacks %q", got.Refusals[0].Message, tc.reasonHas)
			}
			if got.Allowed() != (tc.want == nil) || (got.Allowed() && got.Page == nil) || (!got.Allowed() && got.Page != nil) {
				t.Errorf("Allowed/Page inconsistent: %+v", got)
			}
		})
	}
}

func TestMinorCorrectionPage(t *testing.T) {
	signers := "signatures: [a@x.test, b@x.test]"
	trunkLines := []string{"title: T", "version: 10", signers, signedBlock}
	trunk := Page{pg("old\n", trunkLines...), true}

	t.Run("no front matter edits: trunk's block byte for byte", func(t *testing.T) {
		draft := Page{pg("\nnew body\n", "title: T", "version: 9", signers), true}
		base := Page{pg("old\n", "title: T", "version: 9", signers), true}
		got := MinorCorrection(trunk, draft, base)
		if !got.Allowed() {
			t.Fatal(got.Refusals)
		}
		want := string(pg("", trunkLines...)) + "\nnew body\n"
		if string(got.Page) != want {
			t.Fatalf("got %q\nwant %q", got.Page, want)
		}
		if again := MinorCorrection(trunk, Page{got.Page, true}, base); string(again.Page) != string(got.Page) {
			t.Fatalf("not idempotent: %q", again.Page)
		}
	})

	t.Run("trunk's signed block is kept as trunk wrote it, even in another style", func(t *testing.T) {
		odd := Page{[]byte("---\ntitle: T\nversion: 10\n" + signers + "\nsigned:\n- {email: a@x.test, name: A}\n- {email: b@x.test}   # flow style\n---\nold\n"), true}
		draft := Page{pg("new\n", "title: T", "version: 10", signers), true}
		got := MinorCorrection(odd, draft, draft)
		if !got.Allowed() || string(got.Page) != "---\ntitle: T\nversion: 10\n"+signers+"\nsigned:\n- {email: a@x.test, name: A}\n- {email: b@x.test}   # flow style\n---\nnew\n" {
			t.Fatalf("%q %v", got.Page, got.Refusals)
		}
	})

	t.Run("front matter edit of its own: kept, with trunk's version and signed", func(t *testing.T) {
		draft := Page{pg("new\n", "title: T", "description: better", "version: 9", signers, "signed:\n  - email: forged@x.test"), true}
		base := Page{pg("old\n", "title: T", "version: 9", signers), true}
		got := MinorCorrection(trunk, draft, base)
		if !got.Allowed() {
			t.Fatal(got.Refusals)
		}
		want := string(pg("new\n", "title: T", "description: better", "version: 10", signers, signedBlock))
		if string(got.Page) != want {
			t.Fatalf("got %q\nwant %q", got.Page, want)
		}
		if strings.Contains(string(got.Page), "forged") {
			t.Fatal("the draft's own signed block shipped")
		}
		again := MinorCorrection(trunk, Page{got.Page, true}, base)
		if string(again.Page) != string(got.Page) {
			t.Fatalf("not idempotent: %q", again.Page)
		}
		// Fingerprint ignores signed, so the draft's text is what a signer saw.
		if mustFP(t, "p.md", string(got.Page), nil) == mustFP(t, "p.md", string(trunk.Bytes), nil) {
			t.Fatal("body edit lost")
		}
	})

	t.Run("edit that trunk made too is not the draft's own", func(t *testing.T) {
		// trunk moved description on; the draft still has the base value.
		tr := Page{pg("old\n", "title: T", "description: newer", "version: 10", signers, signedBlock), true}
		base := Page{pg("old\n", "title: T", "description: older", "version: 9", signers), true}
		draft := Page{pg("fixed\n", "title: T", "description: older", "version: 9", signers), true}
		got := MinorCorrection(tr, draft, base)
		want := string(pg("", "title: T", "description: newer", "version: 10", signers, signedBlock)) + "fixed\n"
		if !got.Allowed() || string(got.Page) != want {
			t.Fatalf("%q %v", got.Page, got.Refusals)
		}
	})

	t.Run("no base: every difference from trunk is the draft's", func(t *testing.T) {
		draft := Page{pg("fixed\n", "title: T", "version: 10", signers, "description: x"), true}
		got := MinorCorrection(trunk, draft, Page{})
		if !got.Allowed() || !strings.Contains(string(got.Page), "description: x") {
			t.Fatalf("%q %v", got.Page, got.Refusals)
		}
	})

	t.Run("CRLF draft keeps its line endings", func(t *testing.T) {
		d := strings.ReplaceAll(string(pg("new\r\n", "title: T", "description: d", "version: 9", signers)), "\n", "\r\n")
		d = strings.ReplaceAll(d, "\r\r\n", "\r\n")
		base := strings.ReplaceAll(string(pg("old\n", "title: T", "version: 9", signers)), "\n", "\r\n")
		got := MinorCorrection(trunk, Page{[]byte(d), true}, Page{[]byte(base), true})
		if !got.Allowed() {
			t.Fatal(got.Refusals)
		}
		if strings.Contains(strings.ReplaceAll(string(got.Page), "\r\n", ""), "\n") {
			t.Fatalf("mixed line endings: %q", got.Page)
		}
		if !strings.Contains(string(got.Page), "version: 10\r\n") {
			t.Fatalf("version not trunk's: %q", got.Page)
		}
	})

	t.Run("a multi-line version cannot be swapped, so the draft's stays", func(t *testing.T) {
		draft := Page{pg("new\n", "title: T", "description: d", "version: >\n  9", signers), true}
		base := Page{pg("x", "version: >\n  9", signers), true}
		got := MinorCorrection(trunk, draft, base)
		if !got.Allowed() || !strings.Contains(string(got.Page), "version: >\n  9\n") || strings.Contains(string(got.Page), "version: 10") {
			t.Fatalf("%q %v", got.Page, got.Refusals)
		}
		if !strings.Contains(string(got.Page), "email: b@x.test") {
			t.Fatal("trunk's signed block missing")
		}
	})
}
