package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestContentConfig(t *testing.T) {
	icons := filepath.Join(t.TempDir(), "icons.json")
	if err := os.WriteFile(icons, []byte(`{"custom/save":"iVBO","half_old":""}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name            string
		values          map[string]string
		only            bool
		hosts           []string
		noInline        bool
		knows, notKnows []string
		sets            bool
		reason          string
	}{
		{name: "defaults", knows: []string{"menu", "home"}, notKnows: []string{"custom/save"}},
		{name: "anywhere", values: map[string]string{"WIKI_IMAGE_HOSTS": "*", "WIKI_INLINE_IMAGES": "Refuse"}, noInline: true, knows: []string{"menu"}},
		{name: "nowhere", values: map[string]string{"WIKI_IMAGE_HOSTS": "-"}, only: true},
		{name: "some", values: map[string]string{"WIKI_IMAGE_HOSTS": "a.example, b.example,"}, only: true, hosts: []string{"a.example", "b.example"}},
		{name: "an address", values: map[string]string{"WIKI_IMAGE_HOSTS": "https://a.example/"}, reason: "WIKI_IMAGE_HOSTS"},
		{name: "no choice", values: map[string]string{"WIKI_INLINE_IMAGES": "maybe"}, reason: "WIKI_INLINE_IMAGES"},
		{name: "icons", values: map[string]string{"WIKI_ICONS_FILE": icons}, knows: []string{"menu", "custom/save", "half_old"}, sets: true},
		{name: "no icons file", values: map[string]string{"WIKI_ICONS_FILE": icons + ".gone"}, notKnows: []string{"menu"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, reason := loadWikiConfigFrom(c.values)
			if c.reason != "" || reason != "" {
				if c.reason == "" || !strings.Contains(reason, c.reason) {
					t.Fatalf("reason %q, want one about %q", reason, c.reason)
				}
				return
			}
			p := cfg.Content.policy()
			if p.OnlyImageHosts != c.only || !slices.Equal(p.ImageHosts, c.hosts) || p.NoInlineImages != c.noInline || p.OwnIcons != c.sets {
				t.Errorf("policy only %v, hosts %q, no inline %v, sets %v", p.OnlyImageHosts, p.ImageHosts, p.NoInlineImages, p.OwnIcons)
			}
			for _, n := range c.knows {
				if !slices.Contains(p.Icons, n) {
					t.Errorf("icon %q is not known", n)
				}
			}
			for _, n := range c.notKnows {
				if slices.Contains(p.Icons, n) {
					t.Errorf("icon %q is known", n)
				}
			}
		})
	}
}
