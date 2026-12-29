package translate

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// blocksOf splits a body and drops the lead.
func blocksOf(body string) []Block {
	_, blocks := SplitBlocks(body)
	return blocks
}

func TestAlignBlocks_SingleEditedParagraph(t *testing.T) {
	before := "# Title\n\nFirst paragraph.\n\nSecond paragraph.\n\nThird paragraph.\n"
	after := "# Title\n\nFirst paragraph.\n\nSecond paragraph, now revised.\n\nThird paragraph.\n"

	ops, ok := alignBlocks(blocksOf(before), blocksOf(after))
	if !ok {
		t.Fatal("alignment refused")
	}
	var changed []blockOp
	for _, op := range ops {
		if op.Kind != opEqual {
			changed = append(changed, op)
		}
	}
	if len(changed) != 1 {
		t.Fatalf("expected exactly one non-equal op, got %#v", changed)
	}
	if changed[0].Kind != opChanged || changed[0].Old != 2 || changed[0].New != 2 {
		t.Errorf("expected block 2 changed in place, got %#v", changed[0])
	}
}

func TestAlignBlocks_AdditionsRemovalsAndReorder(t *testing.T) {
	before := "A.\n\nB.\n\nC.\n"
	after := "A.\n\nB2.\n\nC.\n\nD.\n"
	ops, ok := alignBlocks(blocksOf(before), blocksOf(after))
	if !ok {
		t.Fatal("alignment refused")
	}
	kinds := map[opKind]int{}
	for _, op := range ops {
		kinds[op.Kind]++
	}
	if kinds[opEqual] != 2 || kinds[opChanged] != 1 || kinds[opAdded] != 1 {
		t.Errorf("unexpected op mix %v (%#v)", kinds, ops)
	}
}

func TestAlignBlocks_RemovalIsNotPairedWithADistantAddition(t *testing.T) {
	before := "A.\n\nB.\n\nC.\n"
	after := "A.\n\nC.\n"
	ops, _ := alignBlocks(blocksOf(before), blocksOf(after))
	for _, op := range ops {
		if op.Kind == opChanged {
			t.Errorf("a pure deletion must not be reported as a change: %#v", ops)
		}
	}
}

func TestAlignBlocks_WhitespaceOnlyChangeIsEqual(t *testing.T) {
	before := "A paragraph.\n\nAnother one.\n"
	after := "A paragraph.   \n\nAnother one.\n"
	ops, _ := alignBlocks(blocksOf(before), blocksOf(after))
	for _, op := range ops {
		if op.Kind != opEqual {
			t.Errorf("trailing whitespace should not count as an edit: %#v", ops)
		}
	}
}

func TestAlignBlocks_CoversEveryIndexExactlyOnce(t *testing.T) {
	before := "A.\n\nB.\n\nC.\n\nD.\n"
	after := "A.\n\nX.\n\nC.\n\nY.\n\nZ.\n"
	oldBlocks, newBlocks := blocksOf(before), blocksOf(after)
	ops, _ := alignBlocks(oldBlocks, newBlocks)

	seenOld := map[int]int{}
	seenNew := map[int]int{}
	for _, op := range ops {
		if op.Old >= 0 {
			seenOld[op.Old]++
		}
		if op.New >= 0 {
			seenNew[op.New]++
		}
	}
	for i := range oldBlocks {
		if seenOld[i] != 1 {
			t.Errorf("old block %d referenced %d times", i, seenOld[i])
		}
	}
	for i := range newBlocks {
		if seenNew[i] != 1 {
			t.Errorf("new block %d referenced %d times", i, seenNew[i])
		}
	}
}

func TestAlignBlocks_RefusesOversizedDocuments(t *testing.T) {
	huge := make([]Block, alignBlockLimit+1)
	if _, ok := alignBlocks(huge, nil); ok {
		t.Error("expected refusal beyond alignBlockLimit")
	}
}

// The quadratic diff must be bounded by the refusal and not by patience.
func TestExploratory_ThousandsOfBlocksDoNotHangTheAligner(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < alignBlockLimit+50; i++ {
		sb.WriteString("Paragraph number " + strconv.Itoa(i) + ".\n\n")
	}
	_, blocks := SplitBlocks(sb.String())

	done := make(chan bool, 1)
	go func() {
		_, ok := alignBlocks(blocks, blocks)
		done <- ok
	}()
	select {
	case ok := <-done:
		if ok {
			t.Error("a document past the limit should be refused, not aligned")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("alignBlocks did not return")
	}
}
