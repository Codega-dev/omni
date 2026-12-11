package pluginproto

import (
	"strings"
	"testing"

	"example.com/omni/workflow"
)

// The seeded evidence guards below mirror the vocabulary's set verbatim
// (mci internal/vocab/vocab.go) — the guards the converge code passes
// through workflow.ParseGuard at seed time. Plan 39 step 2 verified
// there is no v1 parsing branch left to delete: ParseGuard emits the v2
// envelope and Eval denies anything else as an unknown version (see the
// guard column comment in schema/core-tickets.dsl). These tests pin that:
// every seeded guard still parses, and a v1 envelope is history that
// denies rather than something the parser still reads.
const (
	seededPlaced      = `v2:{"op":"and","args":[{"op":"not_empty","ref":"ticket.component","msg":"no component — producer must place this finding"},{"op":"ne","ref":"ticket.component","val":"unknown","msg":"component is unplaceable — fix the producer path"}]}`
	seededBugConfirm  = `v2:{"op":"and","args":[{"op":"not_empty","ref":"ticket.component","msg":"no component — producer must place this finding"},{"op":"ne","ref":"ticket.component","val":"unknown","msg":"component is unplaceable — fix the producer path"},{"op":"or","msg":"no reviewable evidence — backfill page, rule, or description","args":[{"op":"and","args":[{"op":"eq","ref":"ticket.source","val":"visual"},{"op":"or","args":[{"op":"not_empty","ref":"ticket.filePath"},{"op":"not_empty","ref":"data.glimmer_file"},{"op":"not_empty","ref":"data.page"}]}]},{"op":"and","args":[{"op":"eq","ref":"ticket.source","val":"conformance"},{"op":"not_empty","ref":"data.rule","msg":"conformance finding needs its rule"}]},{"op":"and","args":[{"op":"in","ref":"ticket.source","val":["runtime","coverage","human"]},{"op":"not_empty","ref":"ticket.description","msg":"needs a written description"}]},{"op":"empty","ref":"ticket.source"}]}]}`
	seededFixArtifact = `v2:{"op":"or","msg":"no fix artifact — re-propose before approving","args":[{"op":"not_empty","ref":"data.patch"},{"op":"not_empty","ref":"data.fixSha"},{"op":"gt","ref":"data.files_count","val":"0"}]}`
	seededLabelPair   = `v2:{"op":"and","args":[{"op":"not_empty","ref":"ticket.premise","msg":"no quoted premise — nothing to judge"},{"op":"not_empty","ref":"ticket.hypothesis","msg":"no quoted claim — nothing to judge"}]}`
)

func seededGuards() map[string]string {
	return map[string]string{
		"placed":      seededPlaced,
		"bugConfirm":  seededBugConfirm,
		"fixArtifact": seededFixArtifact,
		"labelPair":   seededLabelPair,
	}
}

// TestSeededGuardsStillParse runs every seeded guard through the converge
// path (workflow.ParseGuard, the exact call the vocabulary converge
// makes per transition) and through the version gate (workflow.Eval).
func TestSeededGuardsStillParse(t *testing.T) {
	for name, guard := range seededGuards() {
		canonical, err := workflow.ParseGuard(guard)
		if err != nil {
			t.Errorf("seeded guard %s does not parse: %v", name, err)
			continue
		}
		if !strings.HasPrefix(canonical, "v2:") {
			t.Errorf("seeded guard %s canonical form = %q, want the v2 envelope", name, canonical)
		}
		// The version gate must recognise it: evaluated against an
		// empty ticket it denies on the merits ("blocked ...",
		// "no component ..."), never as an unknown version.
		res := workflow.Eval(canonical, workflow.Context{})
		if res.Message == "unknown guard version" {
			t.Errorf("seeded guard %s denied as unknown version — the grammar moved under it", name)
		}
	}
}

// TestEmptyGuardStaysUnguarded: filing paths and escape hatches carry no
// guard by design, and empty must remain valid.
func TestEmptyGuardStaysUnguarded(t *testing.T) {
	if out, err := workflow.ParseGuard(""); err != nil || out != "" {
		t.Errorf("ParseGuard(\"\") = %q, %v; want empty, nil", out, err)
	}
	if res := workflow.Eval("", workflow.Context{}); !res.Allowed {
		t.Errorf("empty guard denied: %q", res.Message)
	}
}

// TestV1EnvelopeDeniesAsUnknownVersion: a v1 envelope reaches no parser
// branch — it is history only, and denies as an unknown version.
func TestV1EnvelopeDeniesAsUnknownVersion(t *testing.T) {
	res := workflow.Eval(`v1:{"op":"and","args":[]}`, workflow.Context{})
	if res.Allowed || res.Message != "unknown guard version" {
		t.Errorf("v1 envelope = %+v, want deny as unknown guard version", res)
	}
}
