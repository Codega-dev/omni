package pipeline

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The SaaS feature corpus (src/saas-corpus) is indexed through this
// pipeline with zero corpus-specific code: feature files are plain
// markdown with YAML frontmatter, parsed by MarkdownParser and chunked
// by Chunkify like any other doc. These tests pin the properties the
// corpus relies on, so a parser or chunker refactor fails here instead
// of silently changing what tier-1 retrieves.

// corpusFixture mirrors features/<area>/<id>.md exactly: frontmatter,
// H1 title, and the four corpus sections.
const corpusFixture = `---
id: sla-management
name: SLA management
app_types: [helpdesk]
entities: [sla-policies, timers]
synonyms: [SLA, response time]
depth: stub
---
# SLA management

## What it is
Promises response and resolution times.

## Seen in the wild
Not yet audited.

## Boundaries
Not triage-assignment: triage decides who.

## Acceptance signals
- enterprise tickets carry a target
`

// TestCorpusFrontmatterSurvivesParsing pins the frontmatter decision: the
// `---` block is not a heading, so it parses as the Level-0 section —
// embedded verbatim, never dropped. The corpus counts on this: frontmatter
// synonyms are recall-bearing text, and stripping them would break parity
// with the offline eval. If this behavior ever becomes undesirable, change
// it deliberately here AND in saas-corpus/docs/wiring-search.md.
func TestCorpusFrontmatterSurvivesParsing(t *testing.T) {
	secs := MarkdownParser{}.Parse([]byte(corpusFixture))
	if len(secs) == 0 {
		t.Fatal("no sections parsed")
	}
	if secs[0].Level != 0 {
		t.Fatalf("first section level = %d, want 0 (frontmatter is pre-heading text)", secs[0].Level)
	}
	for _, want := range []string{"id: sla-management", "synonyms:", "depth: stub"} {
		if !strings.Contains(secs[0].Content, want) {
			t.Errorf("frontmatter section missing %q:\n%s", want, secs[0].Content)
		}
	}
}

// TestCorpusSectionsCarryBreadcrumb pins the per-section shape the corpus
// needs: each ## section keeps the H1 title as its parent, so chunk
// EmbedInputs read "SLA management > Boundaries" and retrieve with the
// feature identity attached.
func TestCorpusSectionsCarryBreadcrumb(t *testing.T) {
	secs := MarkdownParser{}.Parse([]byte(corpusFixture))
	var bodies []Section
	for _, s := range secs {
		if s.Level == 2 {
			bodies = append(bodies, s)
		}
	}
	if len(bodies) != 4 {
		t.Fatalf("level-2 sections = %d, want the 4 corpus sections", len(bodies))
	}
	for _, s := range bodies {
		if len(s.Parents) != 1 || s.Parents[0] != "SLA management" {
			t.Errorf("section %q parents = %v, want [SLA management]", s.Title, s.Parents)
		}
	}
	chunks := Chunkify(secs, "saas-corpus features/helpdesk/sla-management.md", "markdown")
	// Six, not five: the body-less H1 parses as a title-only section of
	// its own (parser contract), alongside frontmatter + 4 bodies.
	if len(chunks) != 6 {
		t.Fatalf("chunks = %d, want 6 (frontmatter + H1 title + 4 sections, all under budget)", len(chunks))
	}
	for _, c := range chunks {
		if c.EmbedInput == "" || c.Content == "" {
			t.Errorf("empty EmbedInput or Content in chunk %+v", c)
		}
	}
	var boundary *Chunk
	for i := range chunks {
		if chunks[i].SectionTitle == "Boundaries" {
			boundary = &chunks[i]
		}
	}
	if boundary == nil {
		t.Fatal("no Boundaries chunk")
	}
	if !strings.Contains(boundary.EmbedInput, "SLA management > Boundaries") {
		t.Errorf("breadcrumb missing in EmbedInput:\n%s", boundary.EmbedInput)
	}
}

// TestCorpusLiveFilesKeepShape runs the same assertions over the real
// checkout when it sits beside omni (src/saas-corpus). It skips anywhere
// else — CI for the plugin must not depend on a sibling repo existing.
func TestCorpusLiveFilesKeepShape(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "..", "saas-corpus", "features")
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Skipf("no adjacent saas-corpus checkout: %v", err)
	}
	wantSections := map[string]bool{
		"What it is": false, "Seen in the wild": false,
		"Boundaries": false, "Acceptance signals": false,
	}
	files := 0
	for _, area := range entries {
		if !area.IsDir() {
			continue
		}
		mds, err := filepath.Glob(filepath.Join(root, area.Name(), "*.md"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range mds {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			secs := MarkdownParser{}.Parse(raw)
			got := map[string]bool{}
			for _, s := range secs {
				if s.Level == 2 {
					got[s.Title] = true
				}
			}
			for title := range wantSections {
				if !got[title] {
					t.Errorf("%s: missing ## %s section", path, title)
				}
			}
			for _, c := range Chunkify(secs, "saas-corpus "+filepath.Base(path), "markdown") {
				if c.EmbedInput == "" || c.Content == "" {
					t.Errorf("%s: empty chunk text", path)
				}
			}
			files++
		}
	}
	if files == 0 {
		t.Error("adjacent saas-corpus has no feature files")
	} else {
		t.Logf("checked %d live feature files", files)
	}
}
