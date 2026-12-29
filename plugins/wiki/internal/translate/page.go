// Package translate translates a markdown page with a language model and checks what
// comes back.
//
// A model translates well and copies badly: it changes an address, drops a list item,
// or leaves a paragraph out, and the page still reads well. So what must not change is
// kept from it (mask), the front matter is never taken from it (reconcile), and the
// result is compared with the source (Check). A page that lost something is asked for
// again and then refused; what only a person can judge comes back as issues.
//
// When a page that has a translation changes, only the changed parts are translated
// again (Base), so the words somebody corrected in the rest stay.
//
// The package knows no files and no provider. The caller gives it the text and a Model.
package translate

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

// Model answers one prompt. It is asked for one page at a time, by many goroutines.
type Model interface {
	Ask(ctx context.Context, prompt string) (string, error)
}

// ModelFunc is a function as a Model.
type ModelFunc func(ctx context.Context, prompt string) (string, error)

// Ask calls f.
func (f ModelFunc) Ask(ctx context.Context, prompt string) (string, error) { return f(ctx, prompt) }

// Base is a page and its translation as they were when they said the same.
type Base struct {
	Source      string
	Translation string
}

// Page is what to translate.
type Page struct {
	// Source is the whole file, front matter included.
	Source string
	// From and To are language codes: "en", "pt_BR".
	From, To string
	// Guidance is the text of the language's guidance file, "" for none.
	Guidance string
	// Base allows an update of the parts that changed. The zero Base translates the page
	// whole.
	Base Base
}

// Result is a translated page.
type Result struct {
	// Text is the whole file.
	Text string
	// Issues are for a person to look at. None is Damaging.
	Issues []Issue
	// Updated is the number of parts that were translated again when the page was
	// updated from its Base, and -1 when it was translated whole.
	Updated int
}

// Translate translates p.
//
// **Ensures:** the result has every block, link, image and address of the source, and
// its front matter but for title and description. A page with nothing to translate is
// its own translation and asks nobody.
// **On a reply that loses something, twice more after the first:** an error that says
// what in the source the model could not keep. There is no result then: the page that is
// there is better.
// **On an error of the model:** that error, wrapped.
func Translate(ctx context.Context, m Model, p Page) (Result, error) {
	if strings.TrimSpace(p.Source) == "" {
		return Result{Text: p.Source, Updated: -1}, nil
	}
	if m == nil {
		return Result{}, errors.New("translate: no model")
	}
	p.Guidance = cleanGuidance(p.Guidance)
	rules := ParseRules(p.Guidance, p.To)
	if p.Base != (Base{}) {
		res, err := update(ctx, m, p, rules)
		if err == nil || !errors.Is(err, errWhole) {
			return res, err
		}
	}
	return whole(ctx, m, p, rules)
}

const (
	// repairAttempts is how often a reply is sent back with what is wrong with it. A
	// model that was told twice does not do better the third time.
	repairAttempts = 2
	// emphasisAttempts is the same when all that is wrong is added emphasis, which a
	// model tends to stand by.
	emphasisAttempts = 1
)

// whole translates the page in one piece.
func whole(ctx context.Context, m Model, p Page, rules Rules) (Result, error) {
	masked, spans := mask(p.Source, rules)
	prompt := pagePrompt(masked, p)

	// best is a reply that can be written though it is not perfect.
	var best *Result
	var complaints []Issue
	for attempt := 0; attempt <= repairAttempts; attempt++ {
		ask := prompt
		if attempt > 0 {
			if attempt > emphasisAttempts && onlyEmphasis(complaints) {
				break
			}
			ask = repairPrompt(prompt, complaints)
		}
		raw, err := m.Ask(ctx, ask)
		if err != nil {
			if best != nil && ctx.Err() == nil {
				break
			}
			if attempt > 0 {
				return Result{}, fmt.Errorf("asking again after %s: %w", describe(complaints), err)
			}
			return Result{}, err
		}
		res, err := finish(p, stripFence(raw), spans, rules)
		if err != nil {
			if len(complaints) == 0 {
				complaints = []Issue{{Kind: Structure, Line: 1, Message: err.Error()}}
			}
			continue
		}
		complaints = retryable(res.Issues)
		if len(complaints) == 0 {
			return res, nil
		}
		if best == nil && len(Damaging(res.Issues)) == 0 {
			best = &res
		}
	}
	if best != nil {
		return *best, nil
	}
	if damaging := Damaging(complaints); len(damaging) > 0 {
		complaints = damaging
	}
	return Result{}, fmt.Errorf("the translation is not written, for each reply lost or changed something: %s", describe(complaints))
}

// finish makes a page of a reply and checks it.
//
// **On a reply that repeats part of the prompt:** an error. What it holds is some
// mixture of orders and text.
func finish(p Page, reply string, spans []string, rules Rules) (Result, error) {
	if strings.TrimSpace(reply) == "" {
		return Result{}, errors.New("the model returned nothing")
	}
	if err := checkPromptEcho(reply); err != nil {
		return Result{}, err
	}
	if _, body := SplitMatter(reply); strings.TrimSpace(body) == "" {
		if _, source := SplitMatter(p.Source); strings.TrimSpace(source) != "" {
			return Result{}, errors.New("the model returned a page without text")
		}
	}
	text, lost := restore(reply, spans)
	text, kept := reconcile(p.Source, text)
	text = matchTrailingNewline(repairMarkdown(text), p.Source)
	res := settle(p, text, rules)
	for _, note := range kept {
		// Not Untranslated: asking again does not make a value that stands on several
		// lines one that can be put in its place.
		if strings.HasPrefix(note, "kept") {
			res.Issues = append(res.Issues, Issue{Kind: LeftoverPhrase, Line: 1, Message: note})
		}
	}
	if len(lost) > 0 {
		fm, _ := SplitMatter(res.Text)
		res.Issues = append(res.Issues, lostSpans(lost, strings.Count(fm, "\n"))...)
	}
	return res, nil
}

// settle does to a translated page what the rules can do by themselves and reports the
// rest.
func settle(p Page, text string, rules Rules) Result {
	text, _ = applyFixes(text, rules)
	text = stripInventedEmphasis(p.Source, text, rules)
	return Result{Text: text, Issues: Check(p.Source, text, rules), Updated: -1}
}

// describe puts issues in one line that points at the source: there is no translation to
// point at, but the author can make a table simpler.
func describe(issues []Issue) string {
	var parts []string
	for _, i := range issues {
		if i.SourceHint != "" {
			parts = append(parts, fmt.Sprintf("%s (source: %q)", i.Message, i.SourceHint))
			continue
		}
		parts = append(parts, i.Message)
	}
	return strings.Join(parts, "; ")
}

// checkPromptEcho reports a framing marker of the prompt in a reply.
func checkPromptEcho(reply string) error {
	for _, marker := range framing {
		if strings.Contains(reply, marker) {
			return fmt.Errorf("the reply repeats %s: it is a part of the instructions, not a translation", marker)
		}
	}
	return nil
}

// stripFence removes a code fence around a whole reply. A fence at either end may as
// well be the page's own, so a bare one goes only when it closes at the end and holds no
// other.
func stripFence(raw string) string {
	s := strings.TrimSpace(raw)
	open, body, ok := strings.Cut(s, "\n")
	if !ok || !strings.HasPrefix(open, "```") {
		return s
	}
	last := strings.LastIndexByte(body, '\n')
	closed := last >= 0 && strings.TrimSpace(body[last+1:]) == "```"
	switch strings.ToLower(strings.TrimSpace(open[3:])) {
	case "markdown", "md":
		if !closed {
			return strings.TrimSpace(body)
		}
	case "":
		if !closed {
			return s
		}
		for _, line := range strings.Split(body[:last], "\n") {
			if strings.TrimSpace(line) == "```" {
				return s
			}
		}
	default:
		return s
	}
	return strings.TrimSpace(body[:last])
}

// matchTrailingNewline gives text the line break at its end that model has, or takes it.
func matchTrailingNewline(text, model string) string {
	text = strings.TrimRight(text, "\n")
	if strings.HasSuffix(model, "\n") {
		return text + "\n"
	}
	return text
}

var (
	reRefDefLine = regexp.MustCompile(`^ {0,3}\[[^\]]+\]:\s+\S`)
	reListLine   = regexp.MustCompile(`^\s*([*+-]|\d+[.)])\s+\S`)
	reHardBreak  = regexp.MustCompile(`[ \t]{2,}$`)
)

// repairMarkdown undoes two things models do to markdown whatever they are told: a
// reference definition stuck to the paragraph above it, which is then text, gets its
// blank line back, and the two spaces after the last line of a list item, a break before
// nothing, go. Code is left alone.
func repairMarkdown(content string) string {
	lines := strings.Split(content, "\n")
	out := make([]string, 0, len(lines)+4)
	marker, width := byte(0), 0
	for i, line := range lines {
		c, n, info := fenceLine(line)
		if width > 0 {
			if c == marker && n >= width && info == "" {
				width = 0
			}
			out = append(out, line)
			continue
		}
		if n > 0 && !(c == '`' && strings.Contains(info, "`")) {
			marker, width = c, n
			out = append(out, line)
			continue
		}
		if reRefDefLine.MatchString(line) && len(out) > 0 {
			if prev := out[len(out)-1]; strings.TrimSpace(prev) != "" && !reRefDefLine.MatchString(prev) {
				out = append(out, "")
			}
		}
		if reListLine.MatchString(line) && reHardBreak.MatchString(line) {
			next := ""
			if i+1 < len(lines) {
				next = lines[i+1]
			}
			if strings.TrimSpace(next) == "" || reListLine.MatchString(next) || strings.HasPrefix(next, "#") {
				line = strings.TrimRight(line, " \t")
			}
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// imageExtensions are the files LocalImages finds: pictures. Anything else a page links
// to has a life of its own in each language.
var imageExtensions = wordSet(".png .jpg .jpeg .gif .webp .svg .avif")

// LocalImages are the image files a page shows by a path relative to itself, such as
// "images/pier.png", sorted. In a wiki with a folder for each language the translation
// looks for them beside itself, so they have to be there too. A path that leaves the
// page's folder is not one of them, nor is an address.
func LocalImages(content string) []string {
	found := map[string]int{}
	for _, re := range []*regexp.Regexp{reDestImage, reDestRefDef} {
		for target := range countDestinations(replaceFences(content, blankText), re) {
			target = strings.TrimPrefix(target, "./")
			if strings.Contains(target, ":") || strings.HasPrefix(target, "/") || strings.HasPrefix(target, "..") ||
				path.Clean(target) != target || !imageExtensions[strings.ToLower(path.Ext(target))] {
				continue
			}
			found[target]++
		}
	}
	return sortedKeys(found)
}

// LanguageName is the English name of a language code, "Brazilian Portuguese" for
// "pt_BR", or the code itself when it is none.
func LanguageName(code string) string {
	tag, err := language.Parse(strings.ReplaceAll(code, "_", "-"))
	if err != nil {
		return code
	}
	if name := display.English.Tags().Name(tag); name != "" {
		return name
	}
	return code
}
