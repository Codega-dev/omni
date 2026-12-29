package validate

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// policySnap is snap for a wiki that holds its pages to p.
func policySnap(t *testing.T, p Policy, files map[string]string) *Snapshot {
	t.Helper()
	src := newFake()
	src.set("", files)
	s, err := NewEngine(src, WithPolicy(p)).Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// found lists the findings of one page with this code as "line:target#occurrence".
func found(t *testing.T, p Policy, body, code, severity string) []string {
	t.Helper()
	out := []string{}
	for _, f := range plain(policySnap(t, p, map[string]string{"a.md": page("A", body)})).Findings("a.md") {
		if f.Code != code {
			continue
		}
		if f.Severity != severity || f.Message == "" {
			t.Errorf("finding %+v, want severity %s and a message", f, severity)
		}
		out = append(out, fmt.Sprintf("%d:%s#%d", f.Line, f.Anchor.Target, f.Anchor.Occurrence))
	}
	return out
}

func TestOutsideImages(t *testing.T) {
	only := Policy{OnlyImageHosts: true}
	pier := Policy{OnlyImageHosts: true, ImageHosts: []string{"Pier.example"}}
	const mail = "https://mail.example/u/0?ik=59&attid=0.1&view=fimg&zw"
	for _, c := range []struct {
		name, body string
		p          Policy
		want       []string
	}{
		{"another site", "Text.\n\n![](" + mail + ")\n", only, []string{"6:" + mail + "#0"}},
		{"in angle brackets", "![](<https://files.example/a b.png>)\n", only, []string{"4:https://files.example/a b.png#0"}},
		{"without a scheme", "![](//cdn.example/a.png)\n", only, []string{"4://cdn.example/a.png#0"}},
		{"capitals", "![](HTTPS://CDN.example/a.png)\n", only, []string{"4:HTTPS://CDN.example/a.png#0"}},
		{"twice", "![](https://x.example/a.png)\n\n![](https://x.example/a.png)\n", only, []string{"4:https://x.example/a.png#0", "6:https://x.example/a.png#1"}},
		{"by reference", "![Map][m]\n\n[m]: https://x.example/a.png\n", only, []string{"4:https://x.example/a.png#0"}},
		{"in a table", "| a |\n| --- |\n| ![](https://x.example/a.png) |\n", only, []string{"6:https://x.example/a.png#0"}},
		{"no address at all", "![](https://%zz/a.png)\n", pier, []string{"4:https://%zz/a.png#0"}},
		{"a link", "[notes](https://x.example/notes)\n", only, nil},
		{"the wiki's own", "![](images/a.png) ![](/images/b.png) ![](../c.jpg) ![](icon:menu) ![](data:image/png;base64,iVBORw0KGgo=)\n", only, nil},
		{"in code", "```\n![](https://x.example/a.png)\n```\n\n`![](https://x.example/b.png)`\n", only, nil},
		{"a host that is allowed", "![](https://pier.example/a.png) ![](https://cam.pier.example:8080/a.png)\n", pier, nil},
		{"hosts that look like it", "![](https://notpier.example/a) ![](https://pier.example.evil.example/a)\n", pier,
			[]string{"4:https://notpier.example/a#0", "4:https://pier.example.evil.example/a#0"}},
		{"any host", "![](https://x.example/a.png)\n", Policy{}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			eq(t, found(t, c.p, c.body, CodeOutsideImage, SeverityError), c.want)
		})
	}
}

func TestUnknownIcons(t *testing.T) {
	built := []string{"menu", "menu_book", "save", "settings", "edit"}
	own := append([]string{"custom/add", "custom/reset_layers"}, built...)
	for _, c := range []struct {
		name, body string
		icons      []string
		sets       bool
		want       string // the address, "" for no finding
		fix        string // one of the fixes
	}{
		{name: "known", body: "![x](icon:menu) ![x](icon:edit?color=info&inverse)", icons: built},
		{name: "unknown", body: "![x](icon:no_such_icon)", icons: built, want: "icon:no_such_icon"},
		{name: "capitals", body: "![x](icon:Menu)", icons: built, want: "icon:Menu", fix: "icon:menu"},
		{name: "a slip keeps the rest", body: "![x](icon:menuu?color=1f6feb&inverse)", icons: built, want: "icon:menuu?color=1f6feb&inverse", fix: "icon:menu?color=1f6feb&inverse"},
		{name: "written another way", body: "![x](icon:menu-book)", icons: built, want: "icon:menu-book", fix: "icon:menu_book"},
		{name: "no name", body: "![x](icon:)", icons: built, want: "icon:"},
		{name: "a set nobody told of", body: "![x](icon:custom/none)", icons: built},
		{name: "a set's icon", body: "![x](icon:custom/add)", icons: own, sets: true},
		{name: "not in the set", body: "![x](icon:custom/addd)", icons: own, sets: true, want: "icon:custom/addd", fix: "icon:custom/add"},
		{name: "a space", body: "![x](<icon:custom/reset layers>)", icons: own, sets: true, want: "icon:custom/reset layers", fix: "icon:custom/reset_layers"},
		{name: "in code", body: "`![x](icon:zzz)`\n\n```\n![x](icon:zzz)\n```", icons: built},
		{name: "a link", body: "[x](icon:zzz)", icons: built},
		{name: "nobody knows the icons", body: "![x](icon:zzz)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got []Finding
			for _, f := range plain(policySnap(t, Policy{Icons: c.icons, OwnIcons: c.sets}, map[string]string{"a.md": page("A", c.body+"\n")})).Findings("a.md") {
				if f.Code == CodeUnknownIcon {
					got = append(got, f)
				}
			}
			if c.want == "" {
				if len(got) != 0 {
					t.Errorf("found %+v", got)
				}
				return
			}
			if len(got) != 1 || got[0].Severity != SeverityError || got[0].Anchor.Kind != AnchorImage || got[0].Anchor.Target != c.want || got[0].Line != 4 {
				t.Fatalf("found %+v, want one error at %q", got, c.want)
			}
			if len(got[0].Fixes) > maxIconFixes {
				t.Errorf("%d fixes", len(got[0].Fixes))
			}
			ok := c.fix == ""
			for _, f := range got[0].Fixes {
				ok = ok || f.Replace == c.fix
			}
			if !ok {
				t.Errorf("fixes %+v lack %q", got[0].Fixes, c.fix)
			}
		})
	}
}

func TestHiddenHTML(t *testing.T) {
	for _, c := range []struct {
		name, body string
		tags       []string
		slashes    []string
	}{
		{"placeholder", "Welcome to <your company> today.\n", []string{"4:<your company>#0"}, nil},
		{"twice in a line", "See <link to A-1> and\n<your company>, <your company>.\n", []string{"4:<link to A-1>#0", "5:<your company>#0", "5:<your company>#1"}, nil},
		{"draws nothing", "a <script>x</script> b\n", []string{"4:<script>#0", "4:</script>#0"}, nil},
		{"a block", "<your-name>\n\n<div>\n<nobody>\n</div>\n", []string{"4:<your-name>#0", "7:<nobody>#0"}, nil},
		{"elements, code, addresses", "<b>x</b> `<your company>` \\<your company> <https://x.example> <a@x.example> <First Name, Last Name>\n\n```\n<your company>\n```\n\n<!-- <your company> -->\n", nil, nil},
		{"ends a paragraph", "Moor here\\\n\nThen eat.\n", nil, []string{"4:\\#0"}},
		{"alone", "a\n\n\\\n\nb\n", nil, []string{"6:\\#0"}},
		{"ends the page", "a\\\n", nil, []string{"4:\\#0"}},
		{"in a list, a quote, a heading", "- one\\\n- two\n\n> three\\\n\n# four\\\n", nil, []string{"4:\\#0", "7:\\#1", "9:\\#2"}},
		{"in bold", "**a\\\\\\**\n", nil, nil},
		{"breaks a line", "a\\\nb\n", nil, nil},
		{"breaks a line on its own", "a\n\\\nb\n", nil, nil},
		{"escaped", "a\\\\\n", nil, nil},
		{"in code", "`a\\`\n", nil, nil},
		{"in the middle", "C:\\dir\\file.txt\n", nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			eq(t, found(t, Policy{}, c.body, CodeHiddenHTML, SeverityWarning), c.tags)
			eq(t, found(t, Policy{}, c.body, CodeStrayBackslash, SeverityWarning), c.slashes)
		})
	}
}

func TestInlineImages(t *testing.T) {
	refuse := Policy{NoInlineImages: true}
	const old, fresh = "data:image/png;base64,T0xESU1BR0U=", "data:image/png;base64,TkVXSU1BR0U="
	long := "data:image/png;base64," + strings.Repeat("QUJD", 5000)
	trunk := map[string]string{"a.md": page("A", "Text.\n"), "old.md": page("Old", "![]("+old+")\n")}
	for _, c := range []struct {
		name    string
		p       Policy
		overlay map[string]string
		removed []string
		want    []string // path:line:occurrence
	}{
		{"added", refuse, map[string]string{"a.md": "Text.\n\n![](" + fresh + ")"}, nil, []string{"a.md:6:0"}},
		{"added to a new page", refuse, map[string]string{"new.md": "![](" + fresh + ")"}, nil, []string{"new.md:4:0"}},
		{"beside one that was there", refuse, map[string]string{"old.md": "![](" + old + ")\n\n![](" + fresh + ")"}, nil, []string{"old.md:6:0"}},
		{"twice", refuse, map[string]string{"a.md": "![](" + fresh + ") ![](" + fresh + ")"}, nil, []string{"a.md:4:0", "a.md:4:1"}},
		{"was there", refuse, map[string]string{"old.md": "New words.\n\n![](" + old + ")"}, nil, nil},
		{"moved", refuse, map[string]string{"moved.md": "![](" + old + ")"}, []string{"old.md"}, nil},
		{"in code", refuse, map[string]string{"a.md": "```\n![](" + fresh + ")\n```"}, nil, nil},
		{"allowed", Policy{}, map[string]string{"a.md": "![](" + fresh + ")"}, nil, nil},
		{"long", refuse, map[string]string{"a.md": "![](" + long + ")"}, nil, []string{"a.md:4:0"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := policySnap(t, c.p, trunk)
			overlay, seeds := map[string]string{}, append([]string{}, c.removed...)
			for p, body := range c.overlay {
				overlay[p] = page("T", body+"\n")
				seeds = append(seeds, p)
			}
			res := Validate(plain(s), NewView(s, overlay, c.removed), seeds)
			var got []string
			for _, f := range res.Files {
				for _, fd := range f.Findings {
					if fd.Code != CodeInlineImage {
						continue
					}
					if !fd.New || fd.Severity != SeverityError || len(fd.Anchor.Target) > maxTarget+len("…") || !strings.HasPrefix(fd.Anchor.Target, "data:image/png") {
						t.Errorf("finding %+v", fd)
					}
					got = append(got, fmt.Sprintf("%s:%d:%d", f.Path, fd.Line, fd.Anchor.Occurrence))
				}
			}
			eq(t, got, c.want)
			if res.Counts.NewErrors != len(c.want) || res.Counts.Errors != len(c.want) {
				t.Errorf("counts %+v, want %d errors", res.Counts, len(c.want))
			}
		})
	}
}

// What the policy forbids and the wiki has already is reported, and stops nobody.
func TestPolicy_BlamesOnlyTheChange(t *testing.T) {
	s := policySnap(t, Policy{OnlyImageHosts: true, Icons: []string{"menu"}}, map[string]string{
		"a.md": page("A", "![](https://x.example/a.png) ![](icon:none)\n"),
	})
	edit := map[string]string{"a.md": page("A", "New words.\n\n![](https://x.example/a.png) ![](icon:none) ![](icon:nope)\n")}
	res := Validate(plain(s), NewView(s, edit, nil), []string{"a.md"})
	var fresh []string
	for _, f := range res.Files[0].Findings {
		if f.New {
			fresh = append(fresh, f.Code+":"+f.Anchor.Target)
		}
	}
	eq(t, fresh, []string{"unknown_icon:icon:nope"})
	if res.Counts.Errors != 3 {
		t.Errorf("counts %+v, want the two that were there as well", res.Counts)
	}
}

func TestEverything(t *testing.T) {
	src := newFake()
	src.set("", map[string]string{
		"b.md":     page("B", "[x](gone.md) <your name>\n"),
		"a.md":     page("A", "[x]()\n"),
		"clean.md": page("Clean", "[b](b.md)\n"),
		"data.csv": "a,b",
		"a.list":   "gone.md",
	})
	lists := FileKind{Ext: ".list", Parse: func(src []byte) any { return string(src) }, Check: func(v *View, files map[string]any) map[string][]Finding {
		out := map[string][]Finding{}
		for p, target := range files {
			out[p] = []Finding{{Code: "missing_page", Severity: SeverityWarning, Message: target.(string)}}
		}
		return out
	}}
	s, err := NewEngine(src, WithFiles(lists)).Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	res := s.Everything()
	var got []string
	for _, f := range res.Files {
		for _, fd := range f.Findings {
			if fd.New {
				t.Errorf("%s: %+v is new", f.Path, fd)
			}
			got = append(got, f.Path+":"+fd.Code)
		}
	}
	eq(t, got, []string{"a.list:missing_page", "a.md:empty_link", "b.md:broken_link", "b.md:hidden_html"})
	if res.Counts != (Counts{Errors: 1, Warnings: 3}) {
		t.Errorf("counts %+v", res.Counts)
	}
}
