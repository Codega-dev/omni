package urlize

import "testing"

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"Getting Started!":            "getting-started",
		"Support Team":                "support-team",
		"  ":                          "untitled",
		"":                            "untitled",
		"Q&A notes":                   "qa-notes",
		"Ünïcode Title":               "ünïcode-title",
		"日本語 ページ":                     "日本語-ページ",
		"Tom & Jerry: a (short) tale": "tom-jerry-a-short-tale",
		"a - b":                       "a-b",
		"snake_case_name":             "snake-case-name",
		"  padded   spaces  ":         "padded-spaces",
		"C++ & C# tips":               "c++-c#-tips",
		"mail me@example.com":         "mail-me@example.com",
		"v1.2 notes":                  "v1.2-notes",
		"a/b\\c":                      "abc",
		"!!!":                         "untitled",
		"--lead and trail--":          "lead-and-trail",
		"Resumé: 100%":                "resumé-100",
		"tab\tseparated":              "tab-separated",
		"non\u00a0breaking":           "non-breaking",
		"Cafe\u0301":                  "cafe\u0301",
		"emoji 🎉 party":               "emoji-party",
	} {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUnique(t *testing.T) {
	existing := []string{"guides/getting-started.md", "guides/faq/_index.md", "Guides/Setup.md"}
	for _, tc := range []struct {
		folder, title string
		folderPage    bool
		path, slug    string
	}{
		{"guides", "Getting Started!", false, "guides/getting-started-2.md", "guides/getting-started-2"},
		{"guides", "New page", false, "guides/new-page.md", "guides/new-page"},
		{"", "Home", false, "home.md", "home"},
		// a folder with that name is a collision too
		{"guides", "FAQ", false, "guides/faq-2.md", "guides/faq-2"},
		// case-insensitive: Guides/Setup.md is taken
		{"Guides", "setup", false, "Guides/setup-2.md", "Guides/setup-2"},
		{"guides", "Getting Started", true, "guides/getting-started-2/_index.md", "guides/getting-started-2/_index"},
		{"guides", "Billing & Refunds", true, "guides/billing-refunds/_index.md", "guides/billing-refunds/_index"},
	} {
		p, s := Unique(tc.folder, tc.title, tc.folderPage, existing)
		if p != tc.path || s != tc.slug {
			t.Errorf("Unique(%q,%q,%v) = %q,%q want %q,%q", tc.folder, tc.title, tc.folderPage, p, s, tc.path, tc.slug)
		}
	}
	// several collisions in a row
	got, _ := Unique("", "a", false, []string{"a.md", "a-2.md", "a-3.md"})
	if got != "a-4.md" {
		t.Errorf("got %q", got)
	}
}
