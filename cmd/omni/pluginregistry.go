package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"sync"
)

// pluginRegistry holds in-memory API keys for registered plugins.
// Keys are generated on first bootstrap request for a given name and
// held for the server's lifetime — they vanish on restart and plugins
// re-bootstrap automatically on their next startup.
//
// **invariant:** byKey[k] == name iff keys[name] == k.
type pluginRegistry struct {
	mu    sync.RWMutex
	keys  map[string]string // name → key
	byKey map[string]string // key → name
}

func newPluginRegistry() *pluginRegistry {
	return &pluginRegistry{
		keys:  make(map[string]string),
		byKey: make(map[string]string),
	}
}

// lookup resolves an API key to a plugin name. Returns ("", false) for
// keys not issued by this registry.
func (r *pluginRegistry) lookup(key string) (name string, ok bool) {
	r.mu.RLock()
	name, ok = r.byKey[key]
	r.mu.RUnlock()
	return
}

// getOrCreate returns the API key for name, generating one on first call.
// Subsequent calls for the same name return the same key.
func (r *pluginRegistry) getOrCreate(name string) string {
	r.mu.RLock()
	key, ok := r.keys[name]
	r.mu.RUnlock()
	if ok {
		return key
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if key, ok = r.keys[name]; ok {
		return key // another goroutine won the race
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	key = base64.RawURLEncoding.EncodeToString(raw)
	r.keys[name] = key
	r.byKey[key] = name
	return key
}

// bootstrapHandler returns an http.Handler for POST /plugin/bootstrap.
// Only connections from 127.0.0.1 or ::1 are accepted; no authentication
// is required. Any plugin name is accepted — the registry is open.
func (r *pluginRegistry) bootstrapHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		host, _, err := net.SplitHostPort(req.RemoteAddr)
		if err != nil || (host != "127.0.0.1" && host != "::1") {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		var body struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Name == "" {
			http.Error(w, `{"error":"name is required"}`, http.StatusBadRequest)
			return
		}
		r.writeKey(w, body.Name)
	})
}

// writeKey answers a bootstrap request with name's key.
func (r *pluginRegistry) writeKey(w http.ResponseWriter, name string) {
	key := r.getOrCreate(name)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		APIKey string `json:"api_key"`
	}{key})
}
