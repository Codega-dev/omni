package sign

import "testing"

// FuzzSign feeds arbitrary bytes to every entry point. Nothing may panic, and
// the invariants that must hold for every input are checked.
func FuzzSign(f *testing.F) {
	seeds := []string{
		"", "---\n---\n", "---\ntitle: T\nsignatures: [a@x.test]\nsigned:\n  - email: a@x.test\n---\n![x](img/one.png)\n",
		"\xef\xbb\xbf---\r\nsigned: []\r\n---", "---\nsigned:\n- {a: 1}\nsigned: x\n---\n", "---\n- a\n---\n", "---\nsigned:",
		"---\n\"signed\": 1\n---\n", "---\napprovers: a@x.test b@x.test\nversion: 2\n---\nbody", "a\n---\nb\n---\n",
		"---\nsigned:\n  - [broken\n---\n", "---\r\n---\r\n", "--- \nsignatures: [a@x.test]\n---\n", "\n---\napprovers: a@x.test\n----\n", "\xef\xbb\xbf----\r\n\"signatures\": [a]\r\n--- \r\n", "---\nsignatures: [a]\n", "---\napprovers: [a]\nsigned:\n? signatures\n: [z]\n---\n", "![a](<x y.png>) ![b](../../c.png) [r]: x",
	}
	for _, a := range seeds {
		for _, b := range []string{"", "---\nsignatures: [a@x.test]\nversion: 2\n---\nx"} {
			f.Add([]byte(a), []byte(b))
		}
	}
	entries := []SignedEntry{{Email: "a@x.test", Name: "A\n\"B\"", Title: "t: #", SignedAt: "2030-01-01T00:00:00Z", Meaning: "approved", Fingerprint: "v1:ab"}}
	all := func(string) (string, bool) { return "blob", true }
	f.Fuzz(func(t *testing.T, page, other []byte) {
		before := string(page)
		stripped := Strip(page)
		if string(Strip(stripped)) != string(stripped) {
			t.Fatalf("Strip is not idempotent on %q", page)
		}
		_, _ = ReadSigned(page)
		if near := "--- \n" + string(page) + "\n---\n"; namesSignersInBlock(near, false) && ParseRequirement([]byte(near)).Status == None {
			t.Fatalf("near-miss block naming signers read as None: %q", near)
		}
		req := ParseRequirement(page)
		if req.Status == Required && len(req.Signers) == 0 || req.Status != Required && len(req.Signers) != 0 {
			t.Fatalf("inconsistent requirement %+v", req)
		}
		fp, ferr := Fingerprint("docs/p.md", page, all)
		if ferr == nil && (len(fp) != 67 || fp[:3] != "v1:") {
			t.Fatalf("bad fingerprint %q", fp)
		}
		if del := DeletionFingerprint("docs/p.md", page, all); !IsDeletion(del) || IsDeletion(fp) || ferr == nil && del[len(DeletionPrefix):] == fp[len(FingerprintPrefix):] {
			t.Fatalf("page %q, deletion %q", fp, del)
		}
		change := WhoMustSign(Page{page, true}, Page{other, true})
		if was, now := req, ParseRequirement(other); now.Status == Unknown && change.Status != Unknown ||
			change.Status == None && (was.Status == Required || now.Status == Required) ||
			WhoMustSign(Page{page, true}, Page{}).Status == None && was.Status == Required {
			t.Fatalf("published %+v, draft %+v: %+v", was, now, change)
		}
		if out, err := WriteSigned(page, entries); err == nil {
			if after := ParseRequirement(out); req.Status != Unknown && (!after.same(req)) {
				t.Fatalf("the signers changed by write from %+v to %+v\n in: %q", req, after, page)
			}
			if string(Strip(out)) != string(stripped) {
				t.Fatalf("Strip changed by write\n in: %q\nout: %q", page, out)
			}
			if fp2, err2 := Fingerprint("docs/p.md", out, all); (err2 == nil) != (ferr == nil) || fp2 != fp {
				t.Fatalf("fingerprint changed by write\n in: %q\nout: %q", page, out)
			}
			got, rerr := ReadSigned(out)
			if rerr != nil || len(got) != 1 {
				t.Fatalf("written block unreadable: %v %v\n%q", got, rerr, out)
			}
			if DiffSigned(out, out) != SignedSame {
				t.Fatal("a page differs from itself")
			}
			if again, err := WriteSigned(out, entries); err != nil || string(again) != string(out) {
				t.Fatalf("write is not idempotent on %q", out)
			}
		}
		_ = DiffSigned(page, other)
		c := MinorCorrection(Page{page, true}, Page{other, true}, Page{page, true})
		if c.Allowed() && c.Page == nil {
			t.Fatal("allowed with no page")
		}
		if !c.Allowed() && len(c.Refusals) == 0 {
			t.Fatal("refused with no reason")
		}
		if c.Allowed() {
			if again := MinorCorrection(Page{page, true}, Page{c.Page, true}, Page{page, true}); !again.Allowed() || string(again.Page) != string(c.Page) {
				t.Fatalf("correction is not idempotent\ntrunk: %q\ndraft: %q\nfirst: %q\nagain: %q", page, other, c.Page, again.Page)
			}
		}
		_ = MinorCorrection(Page{}, Page{other, true}, Page{})
		_ = Scope{ContentDir: "c", DefaultLanguage: "en", Languages: []string{"en", "de"}}.Covers(string(page))
		if string(page) != before {
			t.Fatal("input modified")
		}
	})
}
