package parakeet

import (
	"reflect"
	"strings"
	"testing"
)

// TestWordsFromTokens pins the timing rule and the invariants: the words'
// texts, in order, equal strings.Fields of the decoded text; start times never
// decrease from one word to the next; start is never after end; silence gives
// empty text and no words.
func TestWordsFromTokens(t *testing.T) {
	table, err := parseTokens("<blk> 0\n▁put 1\n▁the 2\n▁box 3\ndown 4\n▁ 5\n")
	if err != nil {
		t.Fatalf("parseTokens: %v", err)
	}
	// 100 encoder frames over 40 ms of audio: one frame lasts 0.4 ms.
	const audioMS, encFrames = 40.0, 100
	toks := []decodedToken{
		{id: 1, frame: 10, duration: 3},  // put — 4.0 .. 5.2 ms
		{id: 5, frame: 13, duration: 1},  // a bare "▁": text, so no word
		{id: 2, frame: 15, duration: 2},  // the — 6.0 .. 6.8 ms
		{id: 3, frame: 18, duration: 2},  // box
		{id: 4, frame: 20, duration: 1},  // down — continues box
		{id: 1, frame: 90, duration: 50}, // put again, runs past the audio's end
	}
	ids := make([]int, len(toks))
	for i, tk := range toks {
		ids[i] = tk.id
	}
	text := table.decode(ids)
	words := wordsFromTokens(table, toks, audioMS, encFrames)

	// The words' texts, in order, equal strings.Fields of the text.
	var gotTexts []string
	for _, w := range words {
		gotTexts = append(gotTexts, w.Text)
	}
	if want := strings.Fields(text); !reflect.DeepEqual(gotTexts, want) {
		t.Errorf("word texts = %q, want strings.Fields(%q) = %q", gotTexts, text, want)
	}
	// Start times never decrease; start is never after end.
	for i, w := range words {
		if i > 0 && w.StartMS < words[i-1].StartMS {
			t.Errorf("word %d (%q) starts at %d, before word %d at %d", i, w.Text, w.StartMS, i-1, words[i-1].StartMS)
		}
		if w.StartMS > w.EndMS {
			t.Errorf("word %d (%q) spans %d..%d ms, start after end", i, w.Text, w.StartMS, w.EndMS)
		}
	}
	// The exact times: frame 10 at 0.4 ms/frame starts at 4 ms and frame 13
	// plus duration 3 ends at 5.2 -> 5; the last word's end clamps to the
	// audio's length.
	wantWords := []Word{
		{Text: "put", StartMS: 4, EndMS: 5},
		{Text: "the", StartMS: 6, EndMS: 7},
		{Text: "boxdown", StartMS: 7, EndMS: 8},
		{Text: "put", StartMS: 36, EndMS: 40},
	}
	if !reflect.DeepEqual(words, wantWords) {
		t.Errorf("words = %+v, want %+v", words, wantWords)
	}
	// Silence: no tokens give no words, and the text stays empty.
	if got := wordsFromTokens(table, nil, audioMS, encFrames); len(got) != 0 {
		t.Errorf("silence gave %+v, want no words", got)
	}
	if got := table.decode(nil); got != "" {
		t.Errorf("silence decoded to %q, want empty", got)
	}
}
