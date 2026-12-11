package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"example.com/omni-plugin-chat/internal/provider"
)

// TurnRequest is what a turn sends the model besides the transcript: one
// ChatTurnRequests row.
//
// **invariant:** Digest is SHA-256 (hex) over the canonical form of
// SystemPrompt, TurnSystem, Tools and ReasoningEffort and nothing else;
// the transcript, the model id, the endpoint and the key never enter it.
type TurnRequest struct {
	UserID string
	// SystemPrompt is the configured system prompt as sent; "" when none
	// was sent.
	SystemPrompt string
	// TurnSystem is the turn's own system text as sent; "" when none was
	// sent.
	TurnSystem string
	// Tools is the tool array as sent, in the order sent; [] when the
	// turn sent none.
	Tools json.RawMessage
	// ReasoningEffort is the reasoning_effort sent; "" when the field was
	// not sent.
	ReasoningEffort string
	Digest          string
	// ToolsDigest is SHA-256 (hex) over Tools alone; "" when no tools
	// were sent.
	ToolsDigest string
}

// canonicalTurnRequest is the canonical form the digest is taken over:
// exactly these keys, in this order.
type canonicalTurnRequest struct {
	SystemPrompt    string          `json:"system_prompt"`
	TurnSystem      string          `json:"turn_system"`
	Tools           json.RawMessage `json:"tools"`
	ReasoningEffort string          `json:"reasoning_effort"`
}

// buildTurnRequest records what a turn sends besides the transcript, as
// requestMessages, requestTools and the provider put it on the wire, and
// digests it. effortSetting is the seat's configured reasoning effort;
// "default" records "".
func buildTurnRequest(configuredSystem, turnSystem string, tools []provider.Tool, effortSetting string) (TurnRequest, error) {
	// requestMessages sends a system text only when it is not blank.
	if strings.TrimSpace(configuredSystem) == "" {
		configuredSystem = ""
	}
	if strings.TrimSpace(turnSystem) == "" {
		turnSystem = ""
	}
	toolsJSON, err := provider.WireToolsJSON(tools)
	if err != nil {
		return TurnRequest{}, err
	}
	effort := provider.SentReasoningEffort(effortSetting)
	canonical, err := json.Marshal(canonicalTurnRequest{
		SystemPrompt:    configuredSystem,
		TurnSystem:      turnSystem,
		Tools:           toolsJSON,
		ReasoningEffort: effort,
	})
	if err != nil {
		return TurnRequest{}, err
	}
	var toolsDigest string
	if len(tools) > 0 {
		toolsDigest = sha256Hex(toolsJSON)
	}
	return TurnRequest{
		SystemPrompt:    configuredSystem,
		TurnSystem:      turnSystem,
		Tools:           toolsJSON,
		ReasoningEffort: effort,
		Digest:          sha256Hex(canonical),
		ToolsDigest:     toolsDigest,
	}, nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
