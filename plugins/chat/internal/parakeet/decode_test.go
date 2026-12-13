package parakeet

import (
	"reflect"
	"strings"
	"testing"
)

// scriptedJoiner builds a joinFn that replays a fixed sequence of
// (token, duration) decisions, one per call. It lets the decode loop be tested
// exactly — the loop's job is to obey the network, and this is the network
// saying something known.
func scriptedJoiner(t *testing.T, blank, numDurations int, script []struct{ token, durIdx int }) (joinFn, *int) {
	t.Helper()
	calls := 0
	return func(enc, dec []float32) ([]float32, error) {
		if calls >= len(script) {
			t.Fatalf("joiner called %d times, script has %d steps — the loop is not terminating", calls+1, len(script))
		}
		step := script[calls]
		calls++
		logits := make([]float32, blank+1+numDurations)
		logits[step.token] = 1
		logits[blank+1+step.durIdx] = 1
		return logits, nil
	}, &calls
}

// countingPredict records how many times the prediction network advanced,
// which is how many tokens the loop believes it emitted.
func countingPredict(emitted *int) predictFn {
	return func(token int, state any) ([]float32, any, error) {
		*emitted++
		return []float32{float32(token)}, state, nil
	}
}

func frames(n int) [][]float32 {
	out := make([][]float32, n)
	for i := range out {
		out[i] = []float32{float32(i)}
	}
	return out
}

// TestDecodeTDT_EmitsTokensAndSkipsByDuration is the core of what makes this a
// token-and-DURATION transducer: a predicted duration of 2 must skip a frame,
// not decode it. Advancing by one regardless would still produce text — the
// wrong text, slowly — so this is the behaviour worth pinning.
func TestDecodeTDT_EmitsTokensAndSkipsByDuration(t *testing.T) {
	const blank = 5
	durations := []int{0, 1, 2, 3, 4}

	// Frame 0: token 1, duration 2 -> jumps to frame 2.
	// Frame 2: token 3, duration 2 -> jumps to frame 4 (past the end).
	join, calls := scriptedJoiner(t, blank, len(durations), []struct{ token, durIdx int }{
		{token: 1, durIdx: 2},
		{token: 3, durIdx: 2},
	})
	emitted := 0
	got, err := decodeTDT(frames(4), blank, durations, nil, countingPredict(&emitted), join)
	if err != nil {
		t.Fatalf("decodeTDT: %v", err)
	}
	if len(got) != 2 || got[0].id != 1 || got[1].id != 3 {
		t.Errorf("hypothesis = %v, want [1 3]", got)
	}
	if *calls != 2 {
		t.Errorf("joiner ran %d times, want 2 — the loop decoded frames the durations said to skip", *calls)
	}
	// One priming call plus one per emitted token.
	if emitted != 3 {
		t.Errorf("prediction network advanced %d times, want 3 (1 priming + 2 tokens)", emitted)
	}
}

// TestDecodeTDT_BlankAdvancesWithoutEmitting pins that a blank prediction moves
// time forward and contributes no text.
func TestDecodeTDT_BlankAdvancesWithoutEmitting(t *testing.T) {
	const blank = 5
	durations := []int{0, 1, 2, 3, 4}

	join, _ := scriptedJoiner(t, blank, len(durations), []struct{ token, durIdx int }{
		{token: blank, durIdx: 1},
		{token: 2, durIdx: 1},
		{token: blank, durIdx: 1},
	})
	emitted := 0
	got, err := decodeTDT(frames(3), blank, durations, nil, countingPredict(&emitted), join)
	if err != nil {
		t.Fatalf("decodeTDT: %v", err)
	}
	if len(got) != 1 || got[0].id != 2 {
		t.Errorf("hypothesis = %v, want [2]", got)
	}
	if emitted != 2 {
		t.Errorf("prediction network advanced %d times, want 2 (1 priming + 1 token) — a blank must not advance it", emitted)
	}
}

// TestDecodeTDT_ZeroDurationEmitsMultipleSymbolsAtOneFrame pins the legitimate
// use of duration 0: two tokens from the same encoder frame.
func TestDecodeTDT_ZeroDurationEmitsMultipleSymbolsAtOneFrame(t *testing.T) {
	const blank = 5
	durations := []int{0, 1, 2, 3, 4}

	join, _ := scriptedJoiner(t, blank, len(durations), []struct{ token, durIdx int }{
		{token: 1, durIdx: 0}, // same frame, another symbol
		{token: 2, durIdx: 1}, // now advance
	})
	emitted := 0
	got, err := decodeTDT(frames(1), blank, durations, nil, countingPredict(&emitted), join)
	if err != nil {
		t.Fatalf("decodeTDT: %v", err)
	}
	if len(got) != 2 || got[0].id != 1 || got[1].id != 2 {
		t.Errorf("hypothesis = %v, want [1 2]", got)
	}
}

// TestDecodeTDT_TerminatesOnDegenerateModel is the guard that turns a hang into
// a bounded result. A joiner that always says "another symbol, zero duration"
// would otherwise loop forever on a one-frame recording, and a wedged plugin
// handler is far worse than a truncated transcript.
func TestDecodeTDT_TerminatesOnDegenerateModel(t *testing.T) {
	const blank = 5
	durations := []int{0, 1, 2, 3, 4}

	join := func(enc, dec []float32) ([]float32, error) {
		logits := make([]float32, blank+1+len(durations))
		logits[1] = 1         // always a real token
		logits[blank+1+0] = 1 // always duration 0
		return logits, nil
	}
	emitted := 0
	got, err := decodeTDT(frames(2), blank, durations, nil, countingPredict(&emitted), join)
	if err != nil {
		t.Fatalf("decodeTDT: %v", err)
	}
	if len(got) > 2*maxSymbolsPerFrame {
		t.Errorf("emitted %d tokens, want at most %d — the per-frame guard did not hold", len(got), 2*maxSymbolsPerFrame)
	}
}

// TestDecodeTDTReportsFrames pins the timing the decode loop carries: every
// emitted token reports the encoder frame it was emitted at and the duration
// the joiner predicted — including the duration-0 symbols that share one frame
// and the frame a duration skips to.
func TestDecodeTDTReportsFrames(t *testing.T) {
	const blank = 5
	durations := []int{0, 1, 2, 3, 4}

	// Frame 0: token 1, duration 0 -> same frame, another symbol.
	// Frame 0: token 2, duration 0 -> same frame again.
	// Frame 0: blank, duration 1 -> frame 1.
	// Frame 1: token 3, duration 2 -> frame 3.
	// Frame 3: token 4, duration 1 -> frame 4, past the end.
	join, _ := scriptedJoiner(t, blank, len(durations), []struct{ token, durIdx int }{
		{token: 1, durIdx: 0},
		{token: 2, durIdx: 0},
		{token: blank, durIdx: 1},
		{token: 3, durIdx: 2},
		{token: 4, durIdx: 1},
	})
	got, err := decodeTDT(frames(4), blank, durations, nil, countingPredict(new(int)), join)
	if err != nil {
		t.Fatalf("decodeTDT: %v", err)
	}
	want := []decodedToken{
		{id: 1, frame: 0, duration: 0},
		{id: 2, frame: 0, duration: 0},
		{id: 3, frame: 1, duration: 2},
		{id: 4, frame: 3, duration: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("decoded = %+v, want %+v", got, want)
	}
}

// TestDecodeTDT_RejectsMismatchedLogitWidth catches the failure that says the
// token table and the model are from different exports — the one that would
// otherwise read durations out of the vocabulary's scores.
func TestDecodeTDT_RejectsMismatchedLogitWidth(t *testing.T) {
	join := func(enc, dec []float32) ([]float32, error) {
		return make([]float32, 3), nil // far too narrow
	}
	emitted := 0
	_, err := decodeTDT(frames(1), 5, []int{0, 1}, nil, countingPredict(&emitted), join)
	if err == nil {
		t.Fatal("decodeTDT accepted a joiner whose output width does not match the token table")
	}
	if !strings.Contains(err.Error(), "logits") {
		t.Errorf("error %q does not explain the width mismatch", err)
	}
}

func TestDecodeTDT_RejectsEmptyDurations(t *testing.T) {
	if _, err := decodeTDT(frames(1), 5, nil, nil, countingPredict(new(int)), nil); err == nil {
		t.Fatal("decodeTDT accepted a model with no durations")
	}
}
