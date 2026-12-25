package review

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/ricochet2200/glimmer/editors"
)

// Limits of one page's review state.
const (
	// MaxBytes bounds the stored JSON, and a request's.
	MaxBytes = 1 << 20
	// MaxItems bounds the threads, replies and suggestions together.
	MaxItems = 2000
	// MaxComment bounds one post's text, in bytes.
	MaxComment = 20000
	// MaxRemoved bounds the ids kept as removed. A request may not send more,
	// and past it the oldest stored ones are forgotten.
	MaxRemoved = 5000
	// maxID bounds one id, in bytes.
	maxID = 200
)

var (
	// ErrVersion is a review of a version this code does not know. Writing it
	// back would drop what was not understood.
	ErrVersion = errors.New("the review is of a newer version than this server knows")
	// ErrTooBig is a review over one of the limits.
	ErrTooBig = errors.New("the review is too big")
)

// Parse reads a stored review. No bytes are an empty review.
//
// **On a version above 1:** ErrVersion.
func Parse(raw []byte) (editors.Review, error) {
	var out editors.Review
	if len(raw) == 0 {
		return out, nil
	}
	var head struct {
		V int `json:"v"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return out, fmt.Errorf("the review is not valid: %w", err)
	}
	if head.V > 1 {
		return out, fmt.Errorf("%w (version %d)", ErrVersion, head.V)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return editors.Review{}, fmt.Errorf("the review is not valid: %w", err)
	}
	return out, nil
}

// Decode reads and checks a review a client sent.
//
// **Ensures:** every id is usable and names one item, every post has text, and
// every suggestion says what it inserts or deletes.
// **On error:** ErrVersion, ErrTooBig, or what is malformed.
func Decode(raw []byte) (editors.Review, error) {
	if len(raw) > MaxBytes {
		return editors.Review{}, fmt.Errorf("%w: %d bytes, at most %d", ErrTooBig, len(raw), MaxBytes)
	}
	r, err := Parse(raw)
	if err != nil {
		return r, err
	}
	if err := checkSize(r); err != nil {
		return r, err
	}
	seen := map[string]bool{}
	claim := func(id string) error {
		if err := checkID(id); err != nil {
			return err
		}
		if seen[id] {
			return fmt.Errorf("the id %q is used twice", id)
		}
		seen[id] = true
		return nil
	}
	post := func(id, text string) error {
		if err := claim(id); err != nil {
			return err
		}
		if strings.TrimSpace(text) == "" {
			return fmt.Errorf("the comment %q has no text", id)
		}
		if len(text) > MaxComment {
			return fmt.Errorf("%w: the comment %q is %d bytes, at most %d", ErrTooBig, id, len(text), MaxComment)
		}
		return nil
	}
	for _, t := range r.Comments {
		if err := post(t.ID, t.Text); err != nil {
			return r, err
		}
		for _, rp := range t.Replies {
			if err := post(rp.ID, rp.Text); err != nil {
				return r, err
			}
		}
	}
	for _, s := range r.Suggestions {
		if err := claim(s.ID); err != nil {
			return r, err
		}
		if err := checkSuggestion(s); err != nil {
			return r, err
		}
	}
	for id := range r.Removed {
		if err := checkID(id); err != nil {
			return r, err
		}
	}
	return r, nil
}

func checkID(id string) error {
	if id == "" || len(id) > maxID || strings.ContainsFunc(id, unicode.IsControl) {
		return fmt.Errorf("%.80q is not an id: 1 to %d bytes, no control characters", id, maxID)
	}
	return nil
}

func checkSuggestion(s editors.ReviewSuggestion) error {
	switch s.Kind {
	case editors.ReviewInsert:
		if s.Text == "" {
			return fmt.Errorf("the suggestion %q inserts nothing", s.ID)
		}
		if len(s.Runs) > 0 {
			var text strings.Builder
			for _, run := range s.Runs {
				text.WriteString(run.Text)
			}
			if text.String() != s.Text {
				return fmt.Errorf("the runs of suggestion %q are not its text", s.ID)
			}
		}
	case editors.ReviewDelete:
		if s.Anchor.Quote == "" {
			return fmt.Errorf("the suggestion %q deletes nothing", s.ID)
		}
	default:
		return fmt.Errorf("the suggestion %q is of no known kind (%.20q)", s.ID, s.Kind)
	}
	return nil
}

// checkSize holds r to MaxItems and MaxRemoved.
func checkSize(r editors.Review) error {
	n := len(r.Comments) + len(r.Suggestions)
	for _, t := range r.Comments {
		n += len(t.Replies)
	}
	if n > MaxItems {
		return fmt.Errorf("%w: %d comments and suggestions, at most %d", ErrTooBig, n, MaxItems)
	}
	if len(r.Removed) > MaxRemoved {
		return fmt.Errorf("%w: %d removed ids, at most %d", ErrTooBig, len(r.Removed), MaxRemoved)
	}
	return nil
}

// Encode is r in the form it is stored in.
//
// **On a review over a limit:** ErrTooBig.
func Encode(r editors.Review) ([]byte, error) {
	if err := checkSize(r); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxBytes {
		return nil, fmt.Errorf("%w: %d bytes, at most %d", ErrTooBig, len(raw), MaxBytes)
	}
	return raw, nil
}
