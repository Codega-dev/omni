package ask

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Model is a language model: Chat, or a script in a test.
type Model interface {
	// Ask answers one prompt.
	Ask(ctx context.Context, prompt string) (string, error)
}

// jsonTries is how often a model is asked for JSON.
const jsonTries = 2

// JSON puts prompt to the model and decodes the JSON it answers into into. An answer
// that is no JSON is asked for a second time: models slip.
func JSON(ctx context.Context, m Model, prompt string, into any) error {
	for try := 1; ; try++ {
		raw, err := m.Ask(ctx, prompt)
		if err != nil {
			return err
		}
		if err = Decode(raw, into); err == nil || try == jsonTries {
			return err
		}
	}
}

// Decode decodes the JSON object in a model's answer, which may have a code fence or a
// word around it.
func Decode(raw string, into any) error {
	if i, j := strings.IndexByte(raw, '{'), strings.LastIndexByte(raw, '}'); i >= 0 && j > i {
		raw = raw[i : j+1]
	}
	if err := json.Unmarshal([]byte(raw), into); err != nil {
		return fmt.Errorf("the model's answer is not the JSON asked for: %w", err)
	}
	return nil
}
