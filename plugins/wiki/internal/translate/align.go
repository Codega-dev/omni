package translate

import "strings"

// opKind names how a block changed between two versions of a document.
type opKind string

const (
	// opEqual: the block is unchanged and its translation can be carried over.
	opEqual opKind = "equal"
	// opChanged: the block was edited in place and must be re-translated.
	opChanged opKind = "changed"
	// opAdded: the block is new and has no existing translation.
	opAdded opKind = "added"
	// opRemoved: the block is gone and its translation must be dropped.
	opRemoved opKind = "removed"
)

// blockOp is one entry in the alignment of an old block list to a new one.
// Old and New are indices into those lists, or -1 where the op has no
// counterpart.
type blockOp struct {
	Kind opKind
	Old  int
	New  int
}

// alignBlockLimit caps the size of the alignment problem. Beyond it the quadratic
// diff is not worth running: a document that large has almost certainly been
// rewritten rather than edited, and the caller's answer is a full translation
// either way.
const alignBlockLimit = 1500

// alignBlocks matches the blocks of an older version of a document to those of a
// newer one, so a translation can be updated block by block instead of being
// redone whole.
//
// Matching is by normalised block text, so a block that only had trailing
// whitespace touched still counts as equal. A run of removals immediately
// followed by a run of additions is paired positionally into opChanged ops:
// an edited paragraph is one change against a known predecessor, which is what
// lets the updater reuse that block's existing translation as context.
//
// **Requires:** both lists come from SplitBlocks.
// **Ensures:** the ops are in new-document order; every old index appears in
// exactly one op, as does every new index; ok is false when either list exceeds
// alignBlockLimit, in which case ops is nil and the caller should translate the
// whole document.
func alignBlocks(oldBlocks, newBlocks []Block) (ops []blockOp, ok bool) {
	if len(oldBlocks) > alignBlockLimit || len(newBlocks) > alignBlockLimit {
		return nil, false
	}
	oldKeys := blockKeys(oldBlocks)
	newKeys := blockKeys(newBlocks)
	return pairEdits(lcsOps(oldKeys, newKeys)), true
}

// blockKeys reduces blocks to the strings the diff compares.
func blockKeys(blocks []Block) []string {
	keys := make([]string, len(blocks))
	for i, b := range blocks {
		keys[i] = normalizeBlockText(b.Text)
	}
	return keys
}

// normalizeBlockText strips the whitespace differences that carry no meaning for
// a translator: trailing spaces on each line and blank padding around the block.
//
// **Requires:** nothing.
// **Ensures:** two blocks differing only in trailing or surrounding whitespace
// normalise to the same string.
func normalizeBlockText(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// lcsOps produces the equal/removed/added op sequence for two key lists using a
// longest-common-subsequence diff.
//
// **Requires:** both lists are within alignBlockLimit.
// **Ensures:** ops are in new-list order and reference every index of both lists
// exactly once.
func lcsOps(oldKeys, newKeys []string) []blockOp {
	n, m := len(oldKeys), len(newKeys)
	// table[i][j] is the LCS length of oldKeys[i:] and newKeys[j:].
	table := make([][]int, n+1)
	for i := range table {
		table[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if oldKeys[i] == newKeys[j] {
				table[i][j] = table[i+1][j+1] + 1
			} else if table[i+1][j] >= table[i][j+1] {
				table[i][j] = table[i+1][j]
			} else {
				table[i][j] = table[i][j+1]
			}
		}
	}

	var ops []blockOp
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case oldKeys[i] == newKeys[j]:
			ops = append(ops, blockOp{Kind: opEqual, Old: i, New: j})
			i++
			j++
		case table[i+1][j] >= table[i][j+1]:
			ops = append(ops, blockOp{Kind: opRemoved, Old: i, New: -1})
			i++
		default:
			ops = append(ops, blockOp{Kind: opAdded, Old: -1, New: j})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, blockOp{Kind: opRemoved, Old: i, New: -1})
	}
	for ; j < m; j++ {
		ops = append(ops, blockOp{Kind: opAdded, Old: -1, New: j})
	}
	return ops
}

// pairEdits rewrites each removal run that is immediately followed by an addition
// run into opChanged ops, so an in-place edit is reported as one change
// against its predecessor rather than as an unrelated delete and insert.
//
// **Requires:** ops come from lcsOps.
// **Ensures:** the returned ops cover the same old and new indices; a removal and
// an addition are paired only when they are adjacent in the sequence, and any
// surplus on either side stays a plain removal or addition.
func pairEdits(ops []blockOp) []blockOp {
	var out []blockOp
	for i := 0; i < len(ops); {
		if ops[i].Kind != opRemoved {
			out = append(out, ops[i])
			i++
			continue
		}
		removed := i
		for i < len(ops) && ops[i].Kind == opRemoved {
			i++
		}
		added := i
		for i < len(ops) && ops[i].Kind == opAdded {
			i++
		}
		nRemoved, nAdded := added-removed, i-added
		paired := min(nRemoved, nAdded)
		for k := 0; k < paired; k++ {
			out = append(out, blockOp{Kind: opChanged, Old: ops[removed+k].Old, New: ops[added+k].New})
		}
		for k := paired; k < nRemoved; k++ {
			out = append(out, ops[removed+k])
		}
		for k := paired; k < nAdded; k++ {
			out = append(out, ops[added+k])
		}
	}
	return out
}
