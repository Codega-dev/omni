package kbdocs

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	listItemRE = regexp.MustCompile(`^\s*([-*+]|\d+\.)\s`)
	backtickRE = regexp.MustCompile("`([^`]+)`")
)

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("no go.mod found walking up from %s to the filesystem root", dir)
		}
		dir = parent
	}
}

func nonBlankLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

func TestClaudeMdIsAPointer(t *testing.T) {
	root := moduleRoot(t)

	data, err := os.ReadFile(filepath.Join(root, "CLAUDE.md"))
	if err != nil {
		t.Fatalf("CLAUDE.md: %v", err)
	}
	content := string(data)

	lines := nonBlankLines(content)
	if len(lines) > 15 {
		t.Errorf("CLAUDE.md has %d non-blank lines; the limit is 15", len(lines))
	}

	if !strings.Contains(content, "docs/kb/index.md") {
		t.Errorf("CLAUDE.md must point at docs/kb/index.md")
	}

	for _, m := range backtickRE.FindAllStringSubmatch(content, -1) {
		tok := m[1]
		if strings.ContainsAny(tok, " \t") {
			continue
		}
		if strings.Contains(tok, "/") || strings.HasSuffix(tok, ".md") {
			if _, err := os.Stat(filepath.Join(root, tok)); err != nil {
				t.Errorf("CLAUDE.md names %q, which does not exist relative to the repo root", tok)
			}
		}
	}

	h1, h2 := 0, 0
	for _, line := range strings.Split(content, "\n") {
		if listItemRE.MatchString(line) {
			t.Errorf("CLAUDE.md line %q is a list item; rules belong in docs/kb", line)
		}
		if strings.HasPrefix(line, "# ") {
			h1++
		}
		if strings.HasPrefix(line, "## ") {
			h2++
		}
	}
	if h1 > 1 || h2 > 1 {
		t.Errorf("CLAUDE.md has %d '# ' heading lines and %d '## ' heading lines; at most one of each", h1, h2)
	}

	agentsData, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if err != nil {
		t.Fatalf("AGENTS.md: %v", err)
	}
	agents := string(agentsData)
	if n := len(nonBlankLines(agents)); n > 6 {
		t.Errorf("AGENTS.md has %d non-blank lines; the limit is 6", n)
	}
	if !strings.Contains(agents, "CLAUDE.md") {
		t.Errorf("AGENTS.md must point at CLAUDE.md")
	}
}
