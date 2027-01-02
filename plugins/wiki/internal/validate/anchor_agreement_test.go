package validate

import (
	"maps"
	"testing"

	"github.com/ricochet2200/glimmer/editors"
)

// A link to a heading passes the check exactly when the editor, and the printed
// page with it, finds a heading there: both read the same page here.
func TestHeadingAnchors_AgreeWithTheEditor(t *testing.T) {
	for _, c := range []struct {
		name, src string
		want      []string
	}{
		{"plain", "# Tide tables\n", []string{"tide-tables"}},
		{"accents", "## Über uns\n\n## Resumé\n", []string{"über-uns", "resumé"}},
		{"other scripts", "## Добрый день\n\n## 神真美好\n", []string{"добрый-день", "神真美好"}},
		{"underscore", "## mooring_line_2\n", []string{"mooring_line_2"}},
		{"escaped underscore", "## mooring\\_line\n", []string{"mooring_line"}},
		{"emphasis", "## _Moor_ **the** ~~old~~ boat\n", []string{"moor-the-old-boat"}},
		{"punctuation", "## Who, what & why? (v2.0)\n", []string{"who-what--why-v20"}},
		{"entity", "## Ropes &amp; knots &copy; &#66;\n", []string{"ropes--knots--b"}},
		{"code", "## Run `make_all --now`\n", []string{"run-make_all---now"}},
		{"entity in code", "## The `&amp;` sign\n", []string{"the-amp-sign"}},
		{"link", "## See [the chart](/charts/north_sea)\n", []string{"see-the-chart"}},
		{"repeated", "## Notes\n\n## Notes\n\n## notes!\n", []string{"notes", "notes-1", "notes-2"}},
		{"repeated and numbered", "## Pier\n\n## Pier\n\n## Pier 1\n", []string{"pier", "pier-1", "pier-1-1"}},
		{"emoji", "## 🤝 Welcome\n\n## 👁️ Lookout\n\n## Fire 🔥\n\n## 🔥\n", []string{"-welcome", "-lookout", "fire-"}},
		{"icon", "## ![Anchor](icon:anchor) Mooring\n", []string{"mooring"}},
		{"two spaces", "## Port  side\n", []string{"port--side"}},
		{"closing marks", "## Bow ##\n", []string{"bow"}},
		{"underlined", "Stern\n=====\n\nKeel\n----\n", []string{"stern", "keel"}},
		{"attribute", "## Setup {#install}\n", []string{"setup-install"}},
		{"quoted", "> ## Quoted\n\n- ## Listed\n", []string{"quoted", "listed"}},
		{"in code", "```\n# not one\n```\n", nil},
		{"front matter", "---\ntitle: x\n# a comment\n---\n\n# Hull\n", []string{"hull"}},
		{"address", "## <https://example.com/a_b>\n", []string{"httpsexamplecoma_b"}},
		{"tag", "## Press <kbd>Enter</kbd> now\n", []string{"press-enter-now"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			want := map[string]bool{}
			for _, a := range c.want {
				want[a] = true
			}
			checked, shown := map[string]bool{}, map[string]bool{}
			for a := range Parse([]byte(c.src)).Headings {
				checked[a] = true
			}
			for _, h := range editors.Headings(editors.MarkdownFlavor{FrontMatter: true}.Parse(c.src)) {
				if h.Anchor != "" {
					shown[h.Anchor] = true
				}
			}
			if !maps.Equal(checked, want) {
				t.Errorf("the check knows %v, want %v", checked, want)
			}
			if !maps.Equal(shown, want) {
				t.Errorf("the editor has %v, want %v", shown, want)
			}
		})
	}
}
