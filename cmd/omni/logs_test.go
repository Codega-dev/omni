package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"example.com/omni/internal/logtail"
	"example.com/omni/internal/observability"
)

func TestLogsHandler(t *testing.T) {
	tail := logtail.New(10)
	obs := observability.New(tail, slog.LevelInfo)
	obs.Logger.Info("first")
	obs.Logger.Warn("second", "err", "disk full")
	operator := true
	h := logsHandler(&adminGate{allow: func(*http.Request) bool { return operator }}, tail)
	get := func(query string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/logs"+query, nil))
		return rec
	}
	var got logtail.Answer
	if err := json.Unmarshal(get("?contains=DISK").Body.Bytes(), &got); err != nil || len(got.Lines) != 1 || !strings.Contains(got.Lines[0], "second") {
		t.Errorf("with a text: %+v, %v", got, err)
	}
	if err := json.Unmarshal(get("").Body.Bytes(), &got); err != nil || len(got.Lines) != 2 {
		t.Errorf("all: %+v, %v", got, err)
	}
	if rec := get("?lines=none"); rec.Code != http.StatusBadRequest {
		t.Errorf("lines=none: %d", rec.Code)
	}
	operator = false
	if rec := get(""); rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "first") {
		t.Errorf("somebody else: %d %s", rec.Code, rec.Body)
	}
}

func TestReadyHandler(t *testing.T) {
	for _, c := range []struct {
		name     string
		probe    readyProbe
		remote   string
		status   int
		contains string
		without  string
	}{
		{"all well", readyProbe{}, "127.0.0.1:1", http.StatusOK, `"ready":true`, "waiting_for"},
		{"a plugin is away, asked on the machine", readyProbe{waiting: []string{"wiki"}}, "127.0.0.1:1", http.StatusOK, `"waiting_for":["wiki"]`, ""},
		{"a plugin is away, asked from outside", readyProbe{waiting: []string{"wiki"}}, "192.0.2.1:1", http.StatusOK, `"ready":true`, "wiki"},
		{"no database", readyProbe{err: fmt.Errorf("dial db.internal")}, "192.0.2.1:1", http.StatusServiceUnavailable, `"ready":false`, "db.internal"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/health/ready", nil)
			req.RemoteAddr = c.remote
			readyHandler(func(*http.Request) readyProbe { return c.probe }).ServeHTTP(rec, req)
			body := rec.Body.String()
			if rec.Code != c.status || !strings.Contains(body, c.contains) || (c.without != "" && strings.Contains(body, c.without)) {
				t.Errorf("%d %s", rec.Code, body)
			}
		})
	}
}
