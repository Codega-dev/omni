// Package merge folds the published copy of a page into a draft's, as pure
// functions. What only one side changed is taken. Where both changed the same
// text, the draft keeps its own and the published text becomes suggested edits,
// so a person settles it in the editor like any other suggestion. What cannot be
// a suggestion, a key of the front matter or a piece of a table or code block,
// is a Choice.
//
// **invariant:** nothing either side wrote is dropped without somebody having
// chosen: it is in the text, in a suggestion or in a Choice.
package merge

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ricochet2200/glimmer/editors"
)

// Side is one of the two copies.
type Side string

const (
	Draft     Side = "draft"
	Published Side = "published"
)

// Kind is what a Choice is about.
type Kind string

const (
	// Setting is a key of the front matter, or all of it when Key is "".
	Setting Kind = "setting"
	// Text is the places in the body that cannot be shown as suggestions.
	Text Kind = "text"
	// File is a whole file: one side deleted it, or it is no page.
	File Kind = "file"
)

// Choice is a clash somebody has to settle by taking one side.
type Choice struct {
	Path string `json:"path"`
	Kind Kind   `json:"kind"`
	Key  string `json:"key,omitempty"`
	// Draft and Published are what each side has there, "" where it has nothing.
	// A File has versions instead, "" on the side that deleted it.
	Draft            string `json:"draft"`
	Published        string `json:"published"`
	DraftVersion     string `json:"draft_version,omitempty"`
	PublishedVersion string `json:"published_version,omitempty"`
}

// Taken answers what was chosen for a clash, "" for nothing yet.
type Taken func(path string, kind Kind, key string) Side

// Result is a page after a merge. Open is not empty when it still needs
// choices, and then the rest means nothing.
type Result struct {
	Text []byte
	// Suggested holds the published side of the clashes as pending suggestions,
	// anchored in Text.
	Suggested []editors.ReviewSuggestion
	Open      []Choice
}

// Page merges the three copies of the page at path. by and now (Unix seconds)
// are who and when the suggestions say they are from.
//
// **Requires:** base is the copy both sides started from.
// **Ensures:** with no clash the result is what editors.Merge3 makes; text only
// one side touched is kept byte for byte.
// **On error:** front matter that a choice cannot be carried out in.
func Page(path string, base, draft, published []byte, taken Taken, by string, now int64) (Result, error) {
	b, d, p := string(base), string(draft), string(published)
	text, clashes := editors.Merge3(b, d, p)
	var out Result
	var body []editors.Clash
	for _, c := range clashes {
		if !c.Front {
			body = append(body, c)
			continue
		}
		switch taken(path, Setting, c.Key) {
		case Draft:
		case Published:
			var err error
			if text, err = takeSetting(text, p, c); err != nil {
				return Result{}, fmt.Errorf("%s: %w", path, err)
			}
		default:
			out.Open = append(out.Open, Choice{Path: path, Kind: Setting, Key: c.Key, Draft: c.Mine, Published: c.Theirs})
		}
	}
	if len(body) > 0 {
		// The same merge with the published text kept in the clashes. The two
		// differ from each other only there.
		_, d0 := editors.ParseFrontMatter(d)
		_, p0 := editors.ParseFrontMatter(p)
		_, b0 := editors.ParseFrontMatter(b)
		other, _ := editors.Merge3(b0, p0, d0)
		_, mine := editors.ParseFrontMatter(text)
		front := strings.TrimSuffix(text, mine)
		sugs, err := suggest(b0, mine, other, by, now)
		switch side := taken(path, Text, ""); {
		case err == nil:
			out.Suggested = sugs
		case !errors.Is(err, editors.ErrClashNotShown):
			return Result{}, fmt.Errorf("%s: %w", path, err)
		case side == Draft:
		case side == Published:
			text = front + other
		default:
			var ds, ps []string
			for _, c := range body {
				ds, ps = append(ds, c.Mine), append(ps, c.Theirs)
			}
			out.Open = append(out.Open, Choice{Path: path, Kind: Text, Draft: strings.Join(ds, "\n…\n"), Published: strings.Join(ps, "\n…\n")})
		}
	}
	out.Text = []byte(text)
	return out, nil
}

// suggest is what turns mine into theirs where both changed base, as
// suggestions on mine.
//
// **On a clash that cannot be shown, or whose suggestions do not find their
// place in mine again:** editors.ErrClashNotShown.
func suggest(base, mine, theirs, by string, now int64) ([]editors.ReviewSuggestion, error) {
	flavor := editors.MarkdownFlavor{} // these are bodies: a leading --- is a line
	ed := editors.NewEditorFromSource("merge", mine, flavor)
	res, err := ed.ApplyIncoming(base, theirs, by)
	if err != nil {
		return nil, err
	}
	if res.Clashes == 0 {
		return nil, fmt.Errorf("%w: it is only in how the text is written", editors.ErrClashNotShown)
	}
	sugs := ed.SavePoint().Review.Suggestions
	for i := range sugs {
		sugs[i].By, sugs[i].At, sugs[i].Updated = by, now, now
	}
	// The merge works on the text as the editor writes it. The draft's own
	// spelling is what is stored, so the suggestions must hold in that.
	check := editors.NewEditorFromSource("check", mine, flavor)
	if held := check.LoadReview(editors.Review{Suggestions: slices.Clone(sugs)}); len(held.Suggestions) > 0 || len(sugs) == 0 {
		return nil, fmt.Errorf("%w: a suggestion has no place in the draft", editors.ErrClashNotShown)
	}
	return sugs, nil
}

// takeSetting puts the published lines of clash c into the front matter of text.
func takeSetting(text, published string, c editors.Clash) (string, error) {
	meta, body := editors.ParseFrontMatter(text)
	pub, _ := editors.ParseFrontMatter(published)
	if c.Key == "" {
		return pub.Block() + body, nil // "" for a page without one
	}
	if meta == nil {
		if meta = pub.Clone(); meta == nil {
			return text, nil // neither has any
		}
		meta.SetText("")
	}
	had := meta.Keys()
	inner := "\n" + meta.Text()
	if !strings.HasSuffix(inner, "\n") {
		inner += "\n"
	}
	theirs := c.Theirs
	if theirs != "" && !strings.HasSuffix(theirs, "\n") {
		theirs += "\n"
	}
	if c.Mine == "" {
		inner += theirs
	} else {
		mine := strings.TrimSuffix(c.Mine, "\n") + "\n"
		at := strings.Index(inner, "\n"+mine)
		if at < 0 {
			return "", fmt.Errorf("the draft's %q was not found in its front matter", c.Key)
		}
		inner = inner[:at+1] + theirs + inner[at+1+len(mine):]
	}
	next := meta.Clone()
	next.SetText(strings.TrimPrefix(inner, "\n"))
	want, has := pub.Get(c.Key) // a nil pub has nothing
	got, ok := next.Get(c.Key)
	for _, k := range had {
		if _, still := next.Get(k); !still && k != c.Key {
			return "", fmt.Errorf("taking the published %q would lose %q", c.Key, k)
		}
	}
	if ok != has || fmt.Sprint(got) != fmt.Sprint(want) {
		return "", fmt.Errorf("the published %q could not be put into the draft's front matter", c.Key)
	}
	return next.Block() + body, nil
}
