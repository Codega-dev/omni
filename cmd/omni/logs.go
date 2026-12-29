package main

import (
	"encoding/json"
	"net/http"
	"strconv"

	"example.com/omni/internal/logtail"
)

// logsHandler serves GET /logs?lines=&contains=: the last lines of the server's own
// log, for operators. A plugin's are its "<name>.logs.read" handler. Both are what the
// running process has said since it started, from memory; the log on the machine has it all.
func logsHandler(gate *adminGate, tail *logtail.Tail) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !gate.allowed(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		q := r.URL.Query()
		lines := 0
		if s := q.Get("lines"); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 1 {
				http.Error(w, "lines is not a number above 0", http.StatusBadRequest)
				return
			}
			lines = n
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(tail.Read(logtail.Request{Lines: lines, Contains: q.Get("contains")}))
	})
}
