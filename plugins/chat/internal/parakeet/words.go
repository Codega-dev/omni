package parakeet

import (
	"math"
	"strings"
)

// wordsFromTokens groups the decode hypothesis into words and times them.
//
// A word starts at a token whose piece begins with "▁" (the sentencepiece word
// marker) and continues through the tokens that follow it; this mirrors
// tokenTable.decode, so the words' texts in order equal strings.Fields of the
// decoded text. A token that collects no text — a bare "▁" piece, an id outside
// the table — contributes nothing and opens no word.
//
// The times come from the frame indexes the decode loop recorded. One encoder
// frame lasts audioMS/encFrames milliseconds: the audio's length over this run's
// encoder frame count, so the encoder's subsampling factor is whatever the
// encoder produced and never a constant. A word's StartMS is its first token's
// frame times that; its EndMS is its last token's frame plus that token's
// duration (at least one frame — a duration-0 token still covers the frame it
// was emitted at) times that, clamped to the audio length. Both are whole
// milliseconds from the start of the audio.
func wordsFromTokens(table *tokenTable, toks []decodedToken, audioMS float64, encFrames int) []Word {
	if len(toks) == 0 || encFrames < 1 {
		return nil
	}
	frameMS := audioMS / float64(encFrames)
	var words []Word
	for _, tk := range toks {
		piece := ""
		if tk.id >= 0 && tk.id < len(table.pieces) {
			piece = table.pieces[tk.id]
		}
		rest, isWordStart := strings.CutPrefix(piece, "▁")
		if !isWordStart {
			rest = piece
		}
		if isWordStart || len(words) == 0 {
			words = append(words, Word{StartMS: int(math.Round(float64(tk.frame) * frameMS))})
		}
		w := &words[len(words)-1]
		w.Text += rest
		endFrame := tk.frame + tk.duration
		if endFrame <= tk.frame {
			endFrame = tk.frame + 1
		}
		endMS := float64(endFrame) * frameMS
		if endMS > audioMS {
			endMS = audioMS
		}
		w.EndMS = int(math.Round(endMS))
	}
	// Drop the words that collected no text, so the list matches what
	// strings.Fields would find in the decoded text.
	out := make([]Word, 0, len(words))
	for _, w := range words {
		if w.Text != "" {
			out = append(out, w)
		}
	}
	return out
}
