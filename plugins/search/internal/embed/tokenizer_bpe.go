package embed

import (
	"encoding/json"
	"fmt"
	"os"
	"unicode"
)

// embedMaxTokens caps the token count of a single embed input, specials
// included. The model (ALiBi) accepts up to 8192, so this is a CPU latency
// budget, not a model limit — raise it and index sweeps get slower
// linearly.
const embedMaxTokens = 1024

// BPETokenizer is a byte-level BPE tokenizer (the GPT-2/RoBERTa family)
// loaded from a HuggingFace tokenizer.json. jina-embeddings-v2-base-code
// ships one (tokenizer_class RobertaTokenizer); wordpiece models keep
// their vocab.txt path and are not handled here.
//
// Byte-level BPE maps every byte to a printable stand-in rune before
// merging, so every input tokenizes — there is no UNK on the encode path.
//
// **invariant:** every row Encode returns starts with bosID, ends with
// eosID, and has length ≤ embedMaxTokens.
type BPETokenizer struct {
	vocab  map[string]int64
	ranks  map[[2]string]int // merge pair → rank (lower merges first)
	b2r    [256]rune         // byte → stand-in rune
	bosID  int64             // <s>
	eosID  int64             // </s>
	padID  int64             // <pad>
	prefix bool              // add_prefix_space from the pre_tokenizer config
}

// tokenizerJSON is the subset of HuggingFace tokenizer.json this loader
// reads. merges entries are strings ("a b") in older files and [a, b]
// arrays in newer ones; both appear in the wild, so both are accepted.
type tokenizerJSON struct {
	AddedTokens []struct {
		ID      int64  `json:"id"`
		Content string `json:"content"`
	} `json:"added_tokens"`
	Model struct {
		Vocab  map[string]int64  `json:"vocab"`
		Merges []json.RawMessage `json:"merges"`
	} `json:"model"`
	PreTokenizer json.RawMessage `json:"pre_tokenizer"`
}

// NewBPETokenizer loads tokenizer.json from path.
func NewBPETokenizer(path string) (*BPETokenizer, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("tokenizer: %w", err)
	}
	var tj tokenizerJSON
	if err := json.Unmarshal(raw, &tj); err != nil {
		return nil, fmt.Errorf("tokenizer: parse %s: %w", path, err)
	}
	if len(tj.Model.Vocab) == 0 {
		return nil, fmt.Errorf("tokenizer: %s has no model.vocab", path)
	}

	t := &BPETokenizer{
		vocab: tj.Model.Vocab,
		ranks: make(map[[2]string]int, len(tj.Model.Merges)),
		b2r:   bytesToRunes(),
	}
	for rank, m := range tj.Model.Merges {
		var pair [2]string
		var s string
		if err := json.Unmarshal(m, &pair); err == nil {
			t.ranks[pair] = rank
			continue
		}
		if err := json.Unmarshal(m, &s); err != nil {
			return nil, fmt.Errorf("tokenizer: merge %d is neither string nor pair", rank)
		}
		l, r, ok := splitMerge(s)
		if !ok {
			return nil, fmt.Errorf("tokenizer: malformed merge %q", s)
		}
		t.ranks[[2]string{l, r}] = rank
	}

	special := func(content string) (int64, error) {
		for _, a := range tj.AddedTokens {
			if a.Content == content {
				return a.ID, nil
			}
		}
		if id, ok := t.vocab[content]; ok {
			return id, nil
		}
		return 0, fmt.Errorf("tokenizer: special token %q not found", content)
	}
	if t.bosID, err = special("<s>"); err != nil {
		return nil, err
	}
	if t.eosID, err = special("</s>"); err != nil {
		return nil, err
	}
	if t.padID, err = special("<pad>"); err != nil {
		return nil, err
	}
	t.prefix = jsonHasTrue(tj.PreTokenizer, "add_prefix_space")
	return t, nil
}

// PadID returns the padding token id — the ONNX runner pads batches with it.
func (t *BPETokenizer) PadID() int64 { return t.padID }

// Encode tokenizes each text into a bounded row of token ids:
// <s> content… </s>, truncated to embedMaxTokens with </s> kept.
func (t *BPETokenizer) Encode(texts []string) [][]int64 {
	rows := make([][]int64, len(texts))
	for i, text := range texts {
		rows[i] = t.encodeOne(text)
	}
	return rows
}

func (t *BPETokenizer) encodeOne(text string) []int64 {
	if t.prefix && text != "" && text[0] != ' ' {
		text = " " + text
	}
	out := make([]int64, 0, 64)
	out = append(out, t.bosID)
	for _, pre := range preTokenize(text) {
		for _, sym := range t.bpe(pre) {
			out = append(out, t.vocab[sym])
			if len(out) == embedMaxTokens-1 {
				return append(out, t.eosID)
			}
		}
	}
	return append(out, t.eosID)
}

// bpe maps one pre-token's bytes to stand-in runes and merges greedily by
// rank until no adjacent pair has a merge rule.
func (t *BPETokenizer) bpe(word string) []string {
	syms := make([]string, 0, len(word))
	for i := 0; i < len(word); i++ {
		syms = append(syms, string(t.b2r[word[i]]))
	}
	for len(syms) > 1 {
		best, bestRank := -1, int(^uint(0)>>1)
		for i := 0; i < len(syms)-1; i++ {
			if r, ok := t.ranks[[2]string{syms[i], syms[i+1]}]; ok && r < bestRank {
				best, bestRank = i, r
			}
		}
		if best < 0 {
			break
		}
		merged := syms[best] + syms[best+1]
		syms = append(syms[:best+1], syms[best+2:]...)
		syms[best] = merged
	}
	// A symbol with no vocab entry cannot occur for a well-formed byte-level
	// vocab (all 256 single-byte stand-ins are entries), so lookups in
	// encodeOne are direct.
	return syms
}

// preTokenize splits text the way the GPT-2 pattern does:
//
//	's|'t|'re|'ve|'m|'ll|'d | ?\p{L}+ | ?\p{N}+ | ?[^\s\p{L}\p{N}]+ | \s+(?!\S) | \s+
//
// implemented as a scanner because Go's regexp has no lookahead. The
// behavioural consequence of the lookahead: in a whitespace run before a
// word, the run's last space attaches to the word and the rest form their
// own token; a trailing run stays whole.
func preTokenize(text string) []string {
	runes := []rune(text)
	var out []string
	i := 0
	for i < len(runes) {
		// Whitespace runs (rule 5/6).
		if isSpaceRune(runes[i]) {
			j := i
			for j < len(runes) && isSpaceRune(runes[j]) {
				j++
			}
			if j == len(runes) { // trailing run: emit whole
				out = append(out, string(runes[i:j]))
				break
			}
			if j-i > 1 { // run before a word: keep last space for the word
				out = append(out, string(runes[i:j-1]))
			}
			i = j - 1 // the surviving space joins the next token below
		}

		start := i
		j := i
		if runes[j] == ' ' {
			j++
		}
		// Contractions ('s 't 're 've 'm 'll 'd) bind without a space.
		if j == start && runes[j] == '\'' && j+1 < len(runes) {
			if c := contractionLen(runes[j+1:]); c > 0 {
				out = append(out, string(runes[j:j+1+c]))
				i = j + 1 + c
				continue
			}
		}
		switch {
		case j < len(runes) && unicode.IsLetter(runes[j]):
			for j < len(runes) && unicode.IsLetter(runes[j]) {
				j++
			}
		case j < len(runes) && unicode.IsNumber(runes[j]):
			for j < len(runes) && unicode.IsNumber(runes[j]) {
				j++
			}
		case j < len(runes):
			for j < len(runes) && !isSpaceRune(runes[j]) &&
				!unicode.IsLetter(runes[j]) && !unicode.IsNumber(runes[j]) {
				j++
			}
		}
		if j == start { // lone space before another space run: emit it
			j++
		}
		out = append(out, string(runes[start:j]))
		i = j
	}
	return out
}

// contractionLen reports how many runes of rest form a contraction body
// (s, t, m, d, re, ve, ll), longest first; 0 when none.
func contractionLen(rest []rune) int {
	if len(rest) >= 2 {
		two := string(rest[:2])
		if two == "re" || two == "ve" || two == "ll" {
			return 2
		}
	}
	if len(rest) >= 1 {
		switch rest[0] {
		case 's', 't', 'm', 'd':
			return 1
		}
	}
	return 0
}

// isSpaceRune matches the regex \s class (not unicode.IsSpace, which is
// wider than \s in ways that don't matter for code corpora but are kept
// aligned anyway).
func isSpaceRune(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', 0x85, 0xA0:
		return true
	}
	return false
}

// bytesToRunes builds the GPT-2 byte→stand-in-rune table: printable
// latin-1 bytes map to themselves, everything else to 256+n in byte
// order, so all 256 byte values become distinct printable runes.
func bytesToRunes() [256]rune {
	var tbl [256]rune
	isKept := func(b int) bool {
		return (b >= '!' && b <= '~') || (b >= 0xA1 && b <= 0xAC) || (b >= 0xAE && b <= 0xFF)
	}
	n := 0
	for b := 0; b < 256; b++ {
		if isKept(b) {
			tbl[b] = rune(b)
		} else {
			tbl[b] = rune(256 + n)
			n++
		}
	}
	return tbl
}

// splitMerge splits a string-form merge "left right" on its separating
// space. Merge halves never contain a space themselves (byte-level BPE
// encodes space as Ġ), so the first space is the separator.
func splitMerge(s string) (string, string, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			return s[:i], s[i+1:], i > 0 && i < len(s)-1
		}
	}
	return "", "", false
}

// jsonHasTrue reports whether key appears with value true anywhere in the
// JSON fragment — used to read add_prefix_space out of a pre_tokenizer
// that may be a single object or a Sequence of them.
func jsonHasTrue(raw json.RawMessage, key string) bool {
	if len(raw) == 0 {
		return false
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return false
	}
	var walk func(any) bool
	walk = func(n any) bool {
		switch x := n.(type) {
		case map[string]any:
			if b, ok := x[key].(bool); ok && b {
				return true
			}
			for _, c := range x {
				if walk(c) {
					return true
				}
			}
		case []any:
			for _, c := range x {
				if walk(c) {
					return true
				}
			}
		}
		return false
	}
	return walk(v)
}
