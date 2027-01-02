// Package logtail keeps the last lines a process logged, so that an operator can
// read them without a shell on the machine. The log itself goes where it went
// before: this is a copy in memory, gone when the process ends.
//
// **invariant:** a Tail holds at most its number of lines of at most maxLine bytes.
package logtail

import (
	"bytes"
	"strings"
	"sync"
	"unicode/utf8"
)

// Keep is how many lines the server and each plugin keep.
const Keep = 3000

// maxLine is where a line is cut. A line is a log record, seldom over a kilobyte.
const maxLine = 4 << 10

// Tail is an io.Writer that keeps the last lines written to it. It is safe for
// concurrent use; use New.
type Tail struct {
	mu    sync.Mutex
	lines []string // a ring once it is full
	next  int      // where the next line goes in a full ring
	most  int
	part  []byte // the start of a line whose end has not come
}

// New returns a Tail of the last most lines.
func New(most int) *Tail { return &Tail{most: max(most, 1)} }

// Write implements io.Writer. It never fails.
func (t *Tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for rest := p; len(rest) > 0; {
		line, after, ended := bytes.Cut(rest, []byte("\n"))
		if room := maxLine - len(t.part); room > 0 {
			t.part = append(t.part, line[:min(len(line), room)]...)
		}
		if ended {
			t.add(strings.ToValidUTF8(string(t.part), string(utf8.RuneError)))
			t.part = t.part[:0]
		}
		rest = after
	}
	return len(p), nil
}

func (t *Tail) add(line string) {
	if len(t.lines) < t.most {
		t.lines = append(t.lines, line)
		return
	}
	t.lines[t.next] = line
	t.next = (t.next + 1) % t.most
}

// Request is what a reader of a log asks for, in the server's GET /logs and in a
// plugin's "<name>.logs.read".
type Request struct {
	Lines    int    `json:"lines"`    // the last so many; 200 when 0
	Contains string `json:"contains"` // only lines with this text, in any case
}

// Answer is the lines found, oldest first.
type Answer struct {
	Lines []string `json:"lines"`
}

const defaultLines = 200

// Read answers a request.
func (t *Tail) Read(req Request) Answer {
	want := req.Lines
	if want <= 0 {
		want = defaultLines
	}
	text := strings.ToLower(req.Contains)
	t.mu.Lock()
	defer t.mu.Unlock()
	found := []string{} // newest first
	for i := len(t.lines) - 1; i >= 0 && len(found) < want; i-- {
		line := t.lines[(t.next+i)%len(t.lines)]
		if text == "" || strings.Contains(strings.ToLower(line), text) {
			found = append(found, line)
		}
	}
	for i, j := 0, len(found)-1; i < j; i, j = i+1, j-1 {
		found[i], found[j] = found[j], found[i]
	}
	return Answer{Lines: found}
}
