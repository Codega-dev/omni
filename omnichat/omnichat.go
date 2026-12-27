package omnichat

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Transport is the GraphQL and plugin-call channel an application
// supplies. It owns the HTTP client, the credential and the GraphQL
// document framing; omnichat only says what to ask for. Query runs a
// GraphQL document and unmarshals its data into into. PluginCall
// invokes a plugin handler with body and returns the handler's raw
// reply. Upload stores one file and returns its file id.
//
// A Transport that can also run GraphQL subscriptions additionally
// implements Subscriber; omnichat uses it to watch server-run
// (mci/) turns. Keeping Subscribe off Transport lets existing
// transports keep working without a subscription channel: they
// simply do not get live server rows during a turn.
type Transport interface {
	Query(ctx context.Context, query string, vars map[string]any, into any) error
	PluginCall(ctx context.Context, handler string, body any) (json.RawMessage, error)
	Upload(ctx context.Context, name, mime string, data []byte) (fileID string, err error)
}

// Subscriber is the optional subscription channel a Transport may
// implement. Subscribe runs a GraphQL subscription until ctx ends,
// calling onEvent for each event payload.
type Subscriber interface {
	Subscribe(ctx context.Context, query string, vars map[string]any, onEvent func(json.RawMessage)) error
}

// Config is one person's connection to omni. Origin is the server's
// address without a path; the package adds /v1 and /mcp itself.
// Bearer is the person's credential. Transport carries the GraphQL
// and plugin calls.
type Config struct {
	Origin    string
	Bearer    string
	Transport Transport
}

func (c Config) base() string { return strings.TrimRight(c.Origin, "/") }

// MetaFiled is the ChatMessage.Meta key a tool row carries when the
// tool call created rows: the comma-joined ids of the rows created.
const MetaFiled = "filed"

// filedIDs extracts the ids of rows a mutate result created, from
// the result text. The rule is the one garnish's chatloop/filed.go
// keeps: the text is the JSON of the GraphQL response's data; every
// top-level field whose value is an object or an array of objects
// carrying an "id" contributes those ids, in order, duplicates kept
// only once. A result that is not JSON, or that creates no rows,
// yields "" — no Meta entry.
func filedIDs(resultText string) string {
	trimmed := strings.TrimSpace(resultText)
	if trimmed == "" || trimmed[0] != '{' {
		return ""
	}
	var resp struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(trimmed), &resp); err != nil || len(resp.Data) == 0 || resp.Data[0] != '{' {
		return ""
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(resp.Data, &fields); err != nil {
		return ""
	}
	// Preserve document order of fields.
	var ordered []string
	dec := json.NewDecoder(strings.NewReader(string(resp.Data)))
	if _, err := dec.Token(); err != nil {
		return ""
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		if key, ok := tok.(string); ok {
			ordered = append(ordered, key)
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return ""
		}
	}
	var ids []string
	seen := map[string]bool{}
	collect := func(obj map[string]json.RawMessage) {
		if raw, ok := obj["id"]; ok {
			var id string
			if err := json.Unmarshal(raw, &id); err == nil && id != "" && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	for _, name := range ordered {
		raw := fields[name]
		if len(raw) == 0 {
			continue
		}
		switch raw[0] {
		case '{':
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(raw, &obj); err == nil {
				collect(obj)
			}
		case '[':
			var arr []map[string]json.RawMessage
			if err := json.Unmarshal(raw, &arr); err == nil {
				for _, obj := range arr {
					collect(obj)
				}
			}
		}
	}
	return strings.Join(ids, ",")
}

// TitleOf cuts a title from the message's first line, as garnish's
// chatloop does: the first line, trimmed, cut to 40 runes with an
// ellipsis when longer. An empty first line yields "New chat".
func TitleOf(text string) string {
	first, _, _ := strings.Cut(text, "\n")
	first = strings.TrimSpace(first)
	if first == "" {
		return "New chat"
	}
	r := []rune(first)
	if len(r) > 40 {
		return string(r[:40]) + "…"
	}
	return first
}

// pluginCall runs one handler and unmarshals its reply into into.
// A nil into discards the reply.
func pluginCall(ctx context.Context, tr Transport, handler string, body any, into any) error {
	raw, err := tr.PluginCall(ctx, handler, body)
	if err != nil {
		return fmt.Errorf("omnichat: %s: %w", handler, err)
	}
	if into == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("omnichat: %s: decoding reply: %w", handler, err)
	}
	return nil
}
