package plugin

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"sync"

	"example.com/omni/internal/logtail"
)

// The process's log, which every plugin writes with package log, is kept in memory
// as well and served to operators as "<name>.logs.read": a plugin often runs where
// whoever looks after the server has no shell. A role template's wildcard does not
// reach it (cmd/omni/pluginenable.go), as the log is of every group's use.

const logsRead = ".logs.read"

var (
	keepLog sync.Once
	keptLog *logtail.Tail
)

// tailLog starts keeping what the process logs. The log goes where it went as well.
func tailLog() *logtail.Tail {
	keepLog.Do(func() {
		keptLog = logtail.New(logtail.Keep)
		log.SetOutput(io.MultiWriter(log.Writer(), keptLog))
	})
	return keptLog
}

// ensureLogsHandler registers "<name>.logs.read" unless the author has one.
func (p *Plugin) ensureLogsHandler() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Name == "" {
		return
	}
	if p.handleFns == nil {
		p.handleFns = map[string]HandleFunc{}
	}
	if _, ok := p.handleFns[p.Name+logsRead]; !ok {
		p.handleFns[p.Name+logsRead] = serveLogs
	}
}

// serveLogs answers {lines?, contains?} with {lines: [...]}, oldest first.
func serveLogs(_ context.Context, body []byte) ([]byte, error) {
	var req logtail.Request
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
	}
	return json.Marshal(tailLog().Read(req))
}
