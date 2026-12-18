package sign

import "testing"

func TestScopeCovers(t *testing.T) {
	multi := Scope{ContentDir: "content", DefaultLanguage: "en", Languages: []string{"en", "de", "pt-BR"}}
	tests := []struct {
		name  string
		scope Scope
		path  string
		want  bool
	}{
		{"default language", multi, "content/en/guide.md", true},
		{"other language", multi, "content/de/guide.md", false},
		{"deep other language", multi, "content/de/a/b/c.md", false},
		{"dash and case", multi, "content/PT-br/x.md", false},
		{"underscore form", Scope{ContentDir: "content", DefaultLanguage: "pt_BR", Languages: []string{"pt-br", "en"}}, "content/pt-BR/x.md", true},
		{"outside content dir", multi, "other/de/x.md", true},
		{"directly in content dir", multi, "content/readme.md", true},
		{"unlisted folder", multi, "content/fr/x.md", true},
		{"folder named like a page", multi, "content/guides/x.md", true},
		{"no default configured", Scope{ContentDir: "content", Languages: []string{"en", "de"}}, "content/de/x.md", true},
		{"no languages listed", Scope{ContentDir: "content", DefaultLanguage: "en"}, "content/de/x.md", true},
		{"root content dir", Scope{DefaultLanguage: "en", Languages: []string{"en", "de"}}, "de/x.md", false},
		{"dot content dir", Scope{ContentDir: ".", DefaultLanguage: "en", Languages: []string{"en", "de"}}, "en/x.md", true},
		{"slashes around dir", Scope{ContentDir: "/content/", DefaultLanguage: "en", Languages: []string{"en", "de"}}, "content/de/x.md", false},
		{"no folder at root", Scope{DefaultLanguage: "en", Languages: []string{"en", "de"}}, "x.md", true},
		{"empty path", multi, "", true},
	}
	for _, tc := range tests {
		if got := tc.scope.Covers(tc.path); got != tc.want {
			t.Errorf("%s: Covers(%q) = %v, want %v", tc.name, tc.path, got, tc.want)
		}
	}
}
