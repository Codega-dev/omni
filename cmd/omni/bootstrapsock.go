package main

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
)

// Peer-checked bootstrap. The loopback HTTP route hands a plugin's key to
// any local process that names the plugin, so any OS user on the host (or
// anything that can make the server call 127.0.0.1) could take an approved
// plugin's identity. In production the server instead serves bootstrap on
// a Unix socket, where the kernel reports which OS user is calling, and
// issues a plugin's key only to that plugin's own system user. Plugins stay
// keyless: they still just ask at startup.

// errBootstrapSocketUnsupported means this platform cannot report a Unix
// socket peer's OS user, so the server keeps the loopback route.
var errBootstrapSocketUnsupported = errors.New("peer-checked bootstrap socket is not supported on this platform")

// bootstrapNameAllowed reports whether OS user osUser may bootstrap the
// plugin identity name. Packaged plugins bootstrap as "<x>-plugin" and run
// as system user "omni-<x>" (packaging/sysusers.d), so the name must match
// the caller's account.
func bootstrapNameAllowed(name, osUser string) bool {
	base := strings.TrimSuffix(name, "-plugin")
	return base != "" && osUser == "omni-"+base
}

// peerBootstrapHandler serves POST /plugin/bootstrap on the peer-checked
// socket. osUser reports the calling process's OS user, which the
// listener read from the kernel when the connection was accepted.
func peerBootstrapHandler(reg *pluginRegistry, osUser func(*http.Request) (string, bool), log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/plugin/bootstrap" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		var body struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&body); err != nil || body.Name == "" {
			http.Error(w, `{"error":"name is required"}`, http.StatusBadRequest)
			return
		}
		user, ok := osUser(req)
		if !ok || !bootstrapNameAllowed(body.Name, user) {
			log.Warn("plugin bootstrap refused: caller is not the plugin's system user",
				"plugin", body.Name, "osUser", user)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		reg.writeKey(w, body.Name)
	})
}
