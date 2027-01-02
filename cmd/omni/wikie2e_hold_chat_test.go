//go:build e2e

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// chatModelAnswer is what the scripted model says once a tool has answered it.
const chatModelAnswer = "The harbour's pages say so: see [Setup](/guides/setup)."

// chatModelWords are the words the scripted model translates.
var chatModelWords = strings.NewReplacer("Coil them.", "Aufrollen.", "Paint", "Farbe", "Blue.", "Blau.", "Ropes", "Taue")

// chatModelTranslates is the scripted model's answer to a prompt of the wiki plugin's
// translator, for a whole page or for the parts of one.
func chatModelTranslates(prompt string) (string, bool) {
	if !strings.HasPrefix(prompt, "You are a professional translator") {
		return "", false
	}
	if _, doc, ok := strings.Cut(prompt, "<<<DOCUMENT>>>\n"); ok {
		doc, _, _ = strings.Cut(doc, "\n<<<END_DOCUMENT>>>")
		return chatModelWords.Replace(doc), true
	}
	const separator = "<<<PART_SEPARATOR>>>"
	var out []string
	for _, part := range strings.Split(prompt, "TRANSLATE THIS")[2:] { // the rules name it once
		_, text, _ := strings.Cut(part, ":\n")
		text, _, _ = strings.Cut(text, separator)
		out = append(out, strings.TrimSpace(chatModelWords.Replace(text)))
	}
	return strings.Join(out, "\n"+separator+"\n"), true
}

// chatModel is a model server for the chat plugin that always does the same: it looks
// for a page with wiki_find_pages, and answers with chatModelAnswer when it has seen
// what the tool found. Asked to translate a page, it answers with the page, each of
// chatModelWords in German. Asked anything else without tools, it is to
// improve a text (wiki.improve): it answers the text with "carefully" before the last
// full stop.
func chatModel(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string
				Content json.RawMessage
			}
			Tools  []any
			Stream bool
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !strings.HasSuffix(r.URL.Path, "/chat/completions") || len(req.Messages) == 0 {
			http.Error(w, "no", http.StatusNotFound)
			return
		}
		delta, reason := obj{"content": chatModelAnswer}, "stop"
		last := req.Messages[len(req.Messages)-1]
		var prompt string
		_ = json.Unmarshal(last.Content, &prompt) // a chat's content may be a list
		if text, ok := chatModelTranslates(prompt); ok {
			delta = obj{"content": text}
		} else if i := strings.LastIndex(prompt, "."); len(req.Tools) == 0 && i >= 0 {
			delta = obj{"content": prompt[:i] + " carefully" + prompt[i:]}
		} else if last.Role != "tool" {
			delta, reason = obj{"tool_calls": []obj{{"index": 0, "id": "call-1", "type": "function",
				"function": obj{"name": "wiki_find_pages", "arguments": `{"query":"setup"}`}}}}, "tool_calls"
		}
		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(obj{"choices": []obj{{"index": 0, "message": delta, "finish_reason": reason}}})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, choice := range []obj{{"index": 0, "delta": delta}, {"index": 0, "delta": obj{}, "finish_reason": reason}} {
			raw, _ := json.Marshal(obj{"choices": []obj{choice}})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// addChat installs the chat plugin on the running server, with chatModel behind it, and
// lets p use it, as an operator would later in the life of a server.
func (w *world) addChat(p *person) error {
	w.t.Helper()
	return w.addChatWith(p, chatModel(w.t))
}

// addChatWith is addChat with another model.
func (w *world) addChatWith(p *person, model *httptest.Server) error {
	w.t.Helper()
	build := exec.Command("go", "build", "-o", filepath.Join(w.e2eEnv.dir, "build", "chat"), ".")
	build.Dir = filepath.Join(w.repo, "plugins", "chat")
	if out, err := build.CombinedOutput(); err != nil {
		return fmt.Errorf("build plugins/chat: %w\n%s", err, out)
	}
	copyFile(w.t, filepath.Join(w.repo, "configs", "chat-plugin.ini"), filepath.Join(w.dir, "configs", "chat-plugin.ini"), 0o600)
	copyFile(w.t, filepath.Join(w.repo, "packaging", "plugins.d", "chat.json"), filepath.Join(w.dir, "plugins.d", "chat.json"), 0o600)
	writeFiles(w.t, filepath.Join(w.dir, "configs"), map[string]string{"chat-plugin.local.ini": "OMNI_ENDPOINT = " + w.base + "/query\n" +
		"CHAT_ENDPOINT = " + model.URL + "\nCHAT_MODEL = scripted\nCHAT_MODELS = scripted=Scripted\n"})
	w.installPlugin("chat")
	// omni reads its plugins.d as it starts.
	w.stop("omni", syscall.SIGTERM)
	w.startServer()
	w.answers(w.t, w.rita)
	w.start("chat")
	w.approve(w.op, "chat")
	if err := w.op.post("/plugins/enable", obj{"id": w.plugin(w.op, "chat").ID, "group_id": w.group}, nil, nil); err != nil {
		return err
	}
	var out struct{ GroupRoles []struct{ ID string } }
	w.graph(`query($g: UUID!) { groupRoles(filter: {groupId: {_eq: $g}, name: {_eq: "chat_user"}}) { id } }`, obj{"g": w.group}, &out)
	if len(out.GroupRoles) != 1 {
		return fmt.Errorf("chat_user of the group: %+v", out.GroupRoles)
	}
	return w.op.post("/access/add-people", obj{"group_id": w.group, "role_id": out.GroupRoles[0].ID, "entries": []string{p.email}}, nil, nil)
}
