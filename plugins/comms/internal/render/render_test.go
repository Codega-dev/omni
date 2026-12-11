package render

import (
	"strings"
	"testing"
)

func TestRenderStripsEmbedsAndSentinels(t *testing.T) {
	body := "Hello **there**\n\n```omni-table\nquery: table\ntable: secrets\n```\n\n{{chart:abc}}\n\n```go\nfmt.Println(1)\n```\n\nBye"
	text, htm := Render(body, nil)
	for _, bad := range []string{"omni-table", "secrets", "{{", "chart:abc", "```"} {
		if strings.Contains(text, bad) || strings.Contains(htm, bad) {
			t.Errorf("output leaks %q:\n%s\n%s", bad, text, htm)
		}
	}
	for _, want := range []string{"Hello there", "fmt.Println(1)", "Bye"} {
		if !strings.Contains(text, want) {
			t.Errorf("text missing %q: %q", want, text)
		}
	}
	if !strings.Contains(htm, "<strong>there</strong>") || !strings.Contains(htm, "<pre>fmt.Println(1)</pre>") {
		t.Errorf("html = %s", htm)
	}
}

func TestRenderMentionsBecomeNames(t *testing.T) {
	names := func(id string) string {
		if id == "u-1" {
			return "Grace Hopper"
		}
		return ""
	}
	text, htm := Render("cc [@gh](user:u-1) and [@zz](user:u-2) <script>", names)
	if !strings.Contains(text, "@Grace Hopper") || !strings.Contains(text, "@zz") || strings.Contains(text, "user:") {
		t.Errorf("text = %q", text)
	}
	if strings.Contains(htm, "user:") || strings.Contains(htm, "<script>") || !strings.Contains(htm, "@Grace Hopper") {
		t.Errorf("html = %q", htm)
	}
}

func TestRenderLinksOnlyHTTP(t *testing.T) {
	_, htm := Render("[ok](https://a.test/x) [bad](javascript:alert(1))", nil)
	if !strings.Contains(htm, `<a href="https://a.test/x">ok</a>`) || strings.Contains(htm, "javascript") {
		t.Errorf("html = %q", htm)
	}
}
