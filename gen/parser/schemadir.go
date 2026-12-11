package parser

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"example.com/omni/gen/ir"
)

// MergeDir reads every *.dsl file in dir and concatenates them in file-name
// order into one DSL text — the single source every consumer parses.
//
// The whole directory is the schema. There is no privileged file: a schema
// split across core-tickets.dsl, core-files.dsl and a plugin's own fragment
// means exactly what the same blocks in one file would mean. Block order does
// not matter (a `ticket` kind may precede its anchor, a foreign key may point
// forward), so file names carry no semantics beyond sorting deterministically.
//
// This replaced a split where the seed path read schema.dsl alone while
// engine.LoadIR read every file EXCEPT schema.dsl — two loaders that had
// drifted into describing different schemas, one of them by years. One
// function now, so that cannot recur.
func MergeDir(dir string) ([]byte, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("parser.MergeDir: read %s: %w", dir, err)
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".dsl") {
			continue
		}
		files = append(files, e.Name())
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("parser.MergeDir: no *.dsl files in %s", dir)
	}
	sort.Strings(files)

	var buf strings.Builder
	for _, name := range files {
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("parser.MergeDir: read %s: %w", name, err)
		}
		// A banner per file so a parse error's line number can be traced
		// back to the file it came from — the cost of merging is that the
		// parser sees one stream with no filenames in it.
		fmt.Fprintf(&buf, "# --- %s ---\n", name)
		buf.Write(body)
		buf.WriteByte('\n')
	}
	return []byte(buf.String()), nil
}

// ParseDir merges dir (see MergeDir) and parses the result.
func ParseDir(dir string) (ir.Schema, error) {
	merged, err := MergeDir(dir)
	if err != nil {
		return ir.Schema{}, err
	}
	s, err := Parse(filepath.Join(dir, "<merged>"), merged)
	if err != nil {
		return ir.Schema{}, fmt.Errorf("parser.ParseDir: %w", err)
	}
	return s, nil
}

// Block is one top-level declaration in a DSL text, kept as its exact source
// so a block can be moved between files or fragments without re-emitting it
// (a re-emit would silently drop anything the writer does not reproduce).
type Block struct {
	Name string // the declared name, e.g. "Tickets" (for rename blocks, the target table)
	Kind string // table | ticket | series | file | rename
	Text string // exact source, header line through closing brace
}

// SplitBlocks parses src far enough to cut it into top-level blocks. Anything
// outside a block (comments, blank lines) is not returned — callers that move
// blocks around are responsible for their own headers.
//
// It deliberately does not validate: a block whose body the full parser would
// reject still splits, so a caller can route it to the fragment that owns it
// and let the merged parse produce the real error, with the real line numbers.
func SplitBlocks(src []byte) []Block {
	lines := strings.Split(string(src), "\n")
	var out []Block
	for i := 0; i < len(lines); i++ {
		m := blockHeader.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		j := i
		for j < len(lines) && strings.TrimRight(lines[j], "\r") != "}" {
			j++
		}
		if j >= len(lines) {
			break // unterminated; the merged parse will report it
		}
		out = append(out, Block{
			Name: m[2],
			Kind: m[1],
			Text: strings.Join(lines[i:j+1], "\n"),
		})
		i = j
	}
	return out
}

// blockHeader matches a top-level declaration's opening line. Anchored at
// column 0: a brace-opening line indented inside a block is never a header.
// The optional quoted group is the block's description, which SplitBlocks
// keeps as part of the exact source rather than reporting separately.
// `rename` headers name their target table and take no description.
// `channel` names may carry dots and a trailing `*` (a family pattern).
var blockHeader = regexp.MustCompile(`^(table|ticket|series|file|rename|channel)\s+([\w.*]+)\s*("[^"]*"\s*)?\{`)
