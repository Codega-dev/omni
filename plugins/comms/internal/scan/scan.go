// Package scan verdicts attachment bytes with a fork-per-scan ClamAV
// invocation: one clamscan process per batch, staged files in a private
// temp dir, output parsed per path. Fork-per-scan trades latency for
// zero idle RAM (no clamd resident set) — the correct trade at
// helpdesk attachment volumes, where scans run unseen in a background
// poll loop. If volume ever justifies resident memory, a clamd INSTREAM
// backend slots in behind the Scanner interface unchanged.
//
// Sandboxing is stock tools, not code: prlimit caps address space (the
// scanner OOMs alone, never the plugin) and timeout bounds wall clock.
// Stale signature databases fail closed via --fail-if-cvd-older-than,
// so rotting definitions defer mail instead of blessing it.
//
// **invariant:** Scan never returns a clean verdict it did not read off
// the scanner's per-file lines; any transport, timeout, or parse anomaly
// is an error (the caller leaves the message unseen for retry).
package scan

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// File is one staged-for-verdict attachment.
type File struct {
	Name string
	Data []byte
}

// Verdict is the per-file outcome: exactly one of Clean, Infected, or
// Err reads true.
type Verdict struct {
	Name      string
	Clean     bool
	Infected  bool
	Signature string
	Err       error
}

// Scanner verdicts a batch of files.
type Scanner interface {
	Scan(ctx context.Context, files []File) ([]Verdict, error)
}

// Config tunes the fork: binary path, budgets, and DB freshness.
type Config struct {
	// Bin is the clamscan binary (COMMS_CLAMSCAN_BIN overrides default).
	Bin string
	// AddressSpace caps the child in bytes via prlimit (1GB default);
	// empty disables the cap (tests without prlimit).
	AddressSpace string
	// Timeout bounds one batch; the context still cancels first.
	Timeout time.Duration
	// MaxDBAgeDays fails closed past N-day-old signatures (7 default);
	// 0 disables the freshness gate.
	MaxDBAgeDays int
	// Runner executes the stage dir batch; nil runs the real fork. Tests
	// substitute canned output without a scanner installed.
	Runner func(ctx context.Context, cfg Config, dir string, names []string) (string, error)
}

func (c Config) withDefaults() Config {
	if c.Bin == "" {
		c.Bin = "clamscan"
	}
	if c.AddressSpace == "" {
		c.AddressSpace = "1073741824"
	}
	if c.Timeout <= 0 {
		c.Timeout = 5 * time.Minute
	}
	if c.MaxDBAgeDays <= 0 {
		c.MaxDBAgeDays = 7
	}
	return c
}

// forkScanner shells one batch: stage, scan, parse, clean up.
type forkScanner struct {
	cfg Config
}

// NewForkScanner builds the production scanner on cfg.
func NewForkScanner(cfg Config) Scanner {
	return &forkScanner{cfg: cfg.withDefaults()}
}

// fakeScanner allows exactly the canned verdicts in tests.
type fakeScanner struct {
	verdicts map[string]Verdict
	err      error
}

// NewFakeScanner builds a test Scanner keyed by file name.
func NewFakeScanner(verdicts map[string]Verdict, err error) Scanner {
	return &fakeScanner{verdicts: verdicts, err: err}
}

func (f *fakeScanner) Scan(ctx context.Context, files []File) ([]Verdict, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := make([]Verdict, 0, len(files))
	for _, file := range files {
		if v, ok := f.verdicts[file.Name]; ok {
			v.Name = file.Name
			out = append(out, v)
			continue
		}
		out = append(out, Verdict{Name: file.Name, Clean: true})
	}
	return out, nil
}

// Scan stages files to a private temp dir and verdicts them in one
// clamscan batch: the ~18s database load amortizes across the batch
// instead of once per file.
func (s *forkScanner) Scan(ctx context.Context, files []File) ([]Verdict, error) {
	if len(files) == 0 {
		return nil, nil
	}
	dir, err := os.MkdirTemp("", "comms-scan-")
	if err != nil {
		return nil, fmt.Errorf("scan: stage: %w", err)
	}
	defer os.RemoveAll(dir)
	names := make([]string, 0, len(files))
	seen := map[string]bool{}
	for _, f := range files {
		name := stageName(f.Name, seen)
		seen[name] = true
		if err := os.WriteFile(filepath.Join(dir, name), f.Data, 0600); err != nil {
			return nil, fmt.Errorf("scan: stage %q: %w", f.Name, err)
		}
		names = append(names, name)
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	out, err := s.run(ctx, dir, names)
	if err != nil {
		return nil, err
	}
	verdicts, err := parseOutput(out, names)
	if err != nil {
		return nil, err
	}
	// Map staged names back to caller names in order.
	for i := range verdicts {
		verdicts[i].Name = files[i].Name
	}
	return verdicts, nil
}

func (s *forkScanner) run(ctx context.Context, dir string, names []string) (string, error) {
	if s.cfg.Runner != nil {
		return s.cfg.Runner(ctx, s.cfg, dir, names)
	}
	args := []string{
		"--as=" + s.cfg.AddressSpace, s.cfg.Bin, "--no-summary",
		fmt.Sprintf("--fail-if-cvd-older-than=%d", s.cfg.MaxDBAgeDays),
	}
	args = append(args, names...)
	cmd := exec.CommandContext(ctx, "prlimit", args...)
	cmd.Dir = dir
	raw, err := cmd.CombinedOutput()
	out := string(raw)
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 {
			// Exit 1 is clamscan's "infections found", not a failure:
			// the per-file lines below carry the verdicts.
			return out, nil
		}
		return out, fmt.Errorf("scan: clamscan: %w: %.200s", err, out)
	}
	return out, nil
}

// stageName de-duplicates staged siblings: two "shot.png" parts must
// not overwrite each other before the batch runs.
func stageName(name string, seen map[string]bool) string {
	if !seen[name] {
		return name
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s-%d%s", base, i, ext)
		if !seen[candidate] {
			return candidate
		}
	}
}

// parseOutput reads clamscan's per-file lines: "<path>: OK" or
// "<path>: <SIGNATURE> FOUND". Every staged name must appear exactly
// once — a missing line is a parse error (fail closed), never a clean.
func parseOutput(out string, names []string) ([]Verdict, error) {
	got := map[string]Verdict{}
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "---") {
			continue
		}
		name, verdict, ok := strings.Cut(line, ": ")
		if !ok {
			continue
		}
		name = filepath.Base(strings.TrimSpace(name))
		verdict = strings.TrimSpace(verdict)
		switch {
		case verdict == "OK":
			got[name] = Verdict{Clean: true}
		case strings.HasSuffix(verdict, "FOUND"):
			got[name] = Verdict{
				Infected:  true,
				Signature: strings.TrimSpace(strings.TrimSuffix(verdict, "FOUND")),
			}
		default:
			return nil, fmt.Errorf("scan: unreadable line: %.120s", line)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan: output: %w", err)
	}
	verdicts := make([]Verdict, 0, len(names))
	for _, name := range names {
		v, ok := got[filepath.Base(name)]
		if !ok {
			return nil, fmt.Errorf("scan: no verdict for %q", name)
		}
		v.Name = name
		verdicts = append(verdicts, v)
	}
	return verdicts, nil
}
