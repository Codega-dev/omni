package parakeet

import (
	"strings"
	"testing"
)

func TestParseTokens_ReadsPiecesAndBlank(t *testing.T) {
	table, err := parseTokens("<blk> 0\n▁hello 1\n▁world 2\n▁ 3\n")
	if err != nil {
		t.Fatalf("parseTokens: %v", err)
	}
	if len(table.pieces) != 4 {
		t.Fatalf("got %d pieces, want 4", len(table.pieces))
	}
	// The blank is the highest id — the layout the joiner's logits assume.
	if table.blank != 3 {
		t.Errorf("blank = %d, want 3", table.blank)
	}
	if table.pieces[1] != "▁hello" {
		t.Errorf("piece 1 = %q, want %q", table.pieces[1], "▁hello")
	}
}

// TestParseTokens_RejectsSparseIDs guards the assumption every lookup makes:
// ids index the slice directly, so a gap would silently shift every token
// above it to the wrong piece.
func TestParseTokens_RejectsSparseIDs(t *testing.T) {
	_, err := parseTokens("<blk> 0\n▁a 1\n▁c 3\n")
	if err == nil {
		t.Fatal("parseTokens accepted a table with a missing id")
	}
	if !strings.Contains(err.Error(), "2") {
		t.Errorf("error %q does not name the missing id", err)
	}
}

func TestParseTokens_RejectsMalformedLines(t *testing.T) {
	if _, err := parseTokens("<blk> 0\njust-a-piece\n"); err == nil {
		t.Fatal("parseTokens accepted a line with no id")
	}
	if _, err := parseTokens("<blk> 0\n▁a notanumber\n"); err == nil {
		t.Fatal("parseTokens accepted a non-numeric id")
	}
}

// TestTokenTable_DecodeJoinsSentencepiece pins the word-boundary convention:
// "▁" starts a word, everything else continues the current one.
func TestTokenTable_DecodeJoinsSentencepiece(t *testing.T) {
	table, err := parseTokens("<blk> 0\n▁file 1\n▁a 2\n▁bug 3\nging 4\n▁report 5\n")
	if err != nil {
		t.Fatalf("parseTokens: %v", err)
	}
	for _, tc := range []struct {
		name string
		ids  []int
		want string
	}{
		{"whole words", []int{1, 2, 3}, "file a bug"},
		{"continuation piece", []int{3, 4}, "bugging"},
		{"single word", []int{5}, "report"},
		{"nothing", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := table.decode(tc.ids); got != tc.want {
				t.Errorf("decode(%v) = %q, want %q", tc.ids, got, tc.want)
			}
		})
	}
}

// TestTokenTable_DecodeIgnoresOutOfRange keeps a malformed hypothesis from
// panicking the handler; the decode loop bounds ids, but this is the surface
// that would crash if it ever did not.
func TestTokenTable_DecodeIgnoresOutOfRange(t *testing.T) {
	table, err := parseTokens("<blk> 0\n▁ok 1\n")
	if err != nil {
		t.Fatalf("parseTokens: %v", err)
	}
	if got := table.decode([]int{1, 99, -1}); got != "ok" {
		t.Errorf("decode = %q, want %q", got, "ok")
	}
}
