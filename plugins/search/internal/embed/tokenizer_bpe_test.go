package embed

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeFixtureTokenizer builds a tiny but structurally faithful
// tokenizer.json: byte-level single-char entries for the ASCII range plus
// a few merges, RoBERTa specials in added_tokens, and a ByteLevel
// pre_tokenizer with add_prefix_space=false. Vocab ids 0-3 are the
// specials, matching the real file's layout.
func writeFixtureTokenizer(t *testing.T, merges any) string {
	t.Helper()
	vocab := map[string]int64{"<s>": 0, "<pad>": 1, "</s>": 2, "<unk>": 3}
	id := int64(4)
	// Ġ is the byte-level stand-in for space (0x20 → 256-range rune Ġ=288).
	base := []string{"Ġ"}
	for b := '!'; b <= '~'; b++ {
		base = append(base, string(b))
	}
	for _, s := range base {
		vocab[s] = id
		id++
	}
	for _, m := range []string{"fu", "fun", "func", "Ġf", "Ġfu", "Ġfun", "Ġfunc"} {
		if _, ok := vocab[m]; !ok {
			vocab[m] = id
			id++
		}
	}
	doc := map[string]any{
		"added_tokens": []map[string]any{
			{"id": 0, "content": "<s>"},
			{"id": 1, "content": "<pad>"},
			{"id": 2, "content": "</s>"},
			{"id": 3, "content": "<unk>"},
		},
		"pre_tokenizer": map[string]any{
			"type": "ByteLevel", "add_prefix_space": false, "trim_offsets": true,
		},
		"model": map[string]any{
			"type": "BPE", "vocab": vocab, "merges": merges,
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "tokenizer.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// stringMerges is the older tokenizer.json form; pairMerges the newer.
// Rank order matters: BPE merges lowest rank first, so the Ġ-prefixed
// path must interleave ahead of the bare path (as a learned vocab would)
// or "Ġ func" never forms once "f u" fires first.
var stringMerges = []string{"Ġ f", "f u", "Ġf u", "fu n", "Ġfu n", "fun c", "Ġfun c"}

func pairMerges() [][2]string {
	out := make([][2]string, len(stringMerges))
	for i, s := range stringMerges {
		l, r, _ := strings.Cut(s, " ")
		out[i] = [2]string{l, r}
	}
	return out
}

func loadFixture(t *testing.T, merges any) *BPETokenizer {
	t.Helper()
	tok, err := NewBPETokenizer(writeFixtureTokenizer(t, merges))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestBPETokenizer_MergesAndSpecials(t *testing.T) {
	for _, tc := range []struct {
		name   string
		merges any
	}{
		{"string merges", stringMerges},
		{"pair merges", pairMerges()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tok := loadFixture(t, tc.merges)
			rows := tok.Encode([]string{"func func"})
			if len(rows) != 1 {
				t.Fatalf("rows = %d", len(rows))
			}
			row := rows[0]
			// <s> "func" "Ġfunc" </s> — the merges collapse each word to one
			// symbol, the second carrying its leading space.
			if row[0] != tok.bosID || row[len(row)-1] != tok.eosID {
				t.Fatalf("row not wrapped in specials: %v", row)
			}
			if len(row) != 4 {
				t.Fatalf("row = %v, want <s> func Ġfunc </s> (len 4)", row)
			}
			if row[1] != tok.vocab["func"] || row[2] != tok.vocab["Ġfunc"] {
				t.Fatalf("row = %v, want ids for func=%d Ġfunc=%d",
					row, tok.vocab["func"], tok.vocab["Ġfunc"])
			}
		})
	}
}

func TestBPETokenizer_PartialMergeFallsBackToPieces(t *testing.T) {
	tok := loadFixture(t, stringMerges)
	// "fud": merges give "fu", then no "fu d" rule — stays two symbols.
	row := tok.Encode([]string{"fud"})[0]
	if len(row) != 4 { // <s> fu d </s>
		t.Fatalf("row = %v, want <s> fu d </s>", row)
	}
	if row[1] != tok.vocab["fu"] || row[2] != tok.vocab["d"] {
		t.Fatalf("row = %v, want fu=%d d=%d", row, tok.vocab["fu"], tok.vocab["d"])
	}
}

func TestBPETokenizer_EveryByteEncodes(t *testing.T) {
	tok := loadFixture(t, stringMerges)
	// Bytes outside the fixture vocab (multibyte UTF-8, control chars) must
	// still produce a row — byte-level BPE has no UNK path. The fixture
	// vocab lacks the stand-ins for those bytes, so ids may be 0 here; the
	// property under test is "no panic, specials intact, non-empty".
	row := tok.Encode([]string{"héllo\x00world"})[0]
	if row[0] != tok.bosID || row[len(row)-1] != tok.eosID || len(row) < 3 {
		t.Fatalf("row = %v", row)
	}
}

func TestBPETokenizer_TruncatesAtBudget(t *testing.T) {
	tok := loadFixture(t, stringMerges)
	long := strings.Repeat("x ", embedMaxTokens*2)
	row := tok.Encode([]string{long})[0]
	if len(row) != embedMaxTokens {
		t.Fatalf("len = %d, want exactly embedMaxTokens %d", len(row), embedMaxTokens)
	}
	if row[len(row)-1] != tok.eosID {
		t.Fatal("truncated row must still end with </s>")
	}
}

func TestPreTokenize_GPT2Splitting(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"func main", []string{"func", " main"}},
		{"don't", []string{"don", "'t"}},
		{"we're", []string{"we", "'re"}},
		{"x=1", []string{"x", "=", "1"}},
		{"a  b", []string{"a", " ", " b"}}, // run keeps last space for the word
		// The " ?" in the word rules matches a literal space only, so a tab
		// never attaches to the word after it — it stays its own token.
		{"a \tb", []string{"a", " ", "\t", "b"}},
		{"tab\tword", []string{"tab", "\t", "word"}},
		{"end  ", []string{"end", "  "}},       // trailing run stays whole
		{"café", []string{"café"}},             // letters include non-ASCII
		{"a1b2", []string{"a", "1", "b", "2"}}, // letter/number alternation splits
	} {
		got := preTokenize(tc.in)
		if len(got) != len(tc.want) {
			t.Errorf("preTokenize(%q) = %q, want %q", tc.in, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("preTokenize(%q)[%d] = %q, want %q", tc.in, i, got[i], tc.want[i])
			}
		}
	}
}

func TestBytesToRunes_BijectiveOver256(t *testing.T) {
	tbl := bytesToRunes()
	seen := map[rune]bool{}
	for b := 0; b < 256; b++ {
		if seen[tbl[b]] {
			t.Fatalf("byte %d maps to duplicate rune %q", b, tbl[b])
		}
		seen[tbl[b]] = true
	}
	if tbl[' '] != 'Ġ' {
		t.Fatalf("space maps to %q, want Ġ", tbl[' '])
	}
}
