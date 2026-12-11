package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"example.com/omni-plugin-chat/internal/provider"
)

func digestTools(names ...string) []provider.Tool {
	var out []provider.Tool
	for _, n := range names {
		out = append(out, provider.Tool{Function: provider.ToolFunction{
			Name: n, Description: n + " things", Parameters: json.RawMessage(`{"type":"object"}`),
		}})
	}
	return out
}

func mustTurnRequest(t *testing.T, sys, turn string, tools []provider.Tool, effort string) TurnRequest {
	t.Helper()
	r, err := buildTurnRequest(sys, turn, tools, effort)
	if err != nil {
		t.Fatalf("buildTurnRequest: %v", err)
	}
	return r
}

func TestBuildTurnRequest_Stable(t *testing.T) {
	a := mustTurnRequest(t, "sys", "turn", digestTools("a", "b"), "high")
	b := mustTurnRequest(t, "sys", "turn", digestTools("a", "b"), "high")
	if a.Digest != b.Digest || a.ToolsDigest != b.ToolsDigest {
		t.Fatalf("same inputs gave %s/%s and %s/%s", a.Digest, a.ToolsDigest, b.Digest, b.ToolsDigest)
	}
	if len(a.Digest) != 64 || len(a.ToolsDigest) != 64 {
		t.Errorf("digests %q %q are not SHA-256 hex", a.Digest, a.ToolsDigest)
	}
}

func TestBuildTurnRequest_EachInputChangesDigest(t *testing.T) {
	base := mustTurnRequest(t, "sys", "turn", digestTools("a", "b"), "high")
	for name, r := range map[string]TurnRequest{
		"system prompt": mustTurnRequest(t, "sys2", "turn", digestTools("a", "b"), "high"),
		"turn system":   mustTurnRequest(t, "sys", "turn2", digestTools("a", "b"), "high"),
		"tools":         mustTurnRequest(t, "sys", "turn", digestTools("a", "c"), "high"),
		"effort":        mustTurnRequest(t, "sys", "turn", digestTools("a", "b"), "low"),
		"tool order":    mustTurnRequest(t, "sys", "turn", digestTools("b", "a"), "high"),
	} {
		if r.Digest == base.Digest {
			t.Errorf("changing the %s left the digest unchanged", name)
		}
	}
	if r := mustTurnRequest(t, "sys", "turn", digestTools("b", "a"), "high"); r.ToolsDigest == base.ToolsDigest {
		t.Error("reordering the tools left tools_digest unchanged")
	}
	if r := mustTurnRequest(t, "sys2", "turn2", digestTools("a", "b"), "low"); r.ToolsDigest != base.ToolsDigest {
		t.Error("tools_digest moved with something other than the tools")
	}
}

// The digest is over exactly the four keys, in order: nothing else (the
// transcript, the model id, the endpoint, the key) can enter it, since
// buildTurnRequest takes none of them.
func TestBuildTurnRequest_CanonicalFormIsTheFourKeys(t *testing.T) {
	tools := digestTools("a")
	r := mustTurnRequest(t, "sys", "turn", tools, "medium")
	toolsJSON, err := provider.WireToolsJSON(tools)
	if err != nil {
		t.Fatal(err)
	}
	canonical := `{"system_prompt":"sys","turn_system":"turn","tools":` + string(toolsJSON) + `,"reasoning_effort":"medium"}`
	sum := sha256.Sum256([]byte(canonical))
	if want := hex.EncodeToString(sum[:]); r.Digest != want {
		t.Errorf("digest = %s, want sha256(%s) = %s", r.Digest, canonical, want)
	}
	tsum := sha256.Sum256(toolsJSON)
	if want := hex.EncodeToString(tsum[:]); r.ToolsDigest != want {
		t.Errorf("tools_digest = %s, want %s", r.ToolsDigest, want)
	}
	if string(r.Tools) != `[{"type":"function","function":{"name":"a","description":"a things","parameters":{"type":"object"}}}]` {
		t.Errorf("tools = %s, want the wire form", r.Tools)
	}
}

func TestBuildTurnRequest_RecordsWhatWasSent(t *testing.T) {
	r := mustTurnRequest(t, "   ", "\n", nil, "default")
	if r.SystemPrompt != "" || r.TurnSystem != "" {
		t.Errorf("blank system texts recorded as %q / %q, want empty (none is sent)", r.SystemPrompt, r.TurnSystem)
	}
	if r.ReasoningEffort != "" {
		t.Errorf("effort = %q, want empty for default (the field is not sent)", r.ReasoningEffort)
	}
	if r.ToolsDigest != "" || string(r.Tools) != "[]" {
		t.Errorf("no tools recorded tools=%s tools_digest=%q, want [] and empty", r.Tools, r.ToolsDigest)
	}
	if mustTurnRequest(t, "", "", nil, "").Digest != r.Digest {
		t.Error("default and empty effort digest differently; neither sends the field")
	}
}
