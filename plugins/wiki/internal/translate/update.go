package translate

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// maxChanged is the share of the blocks that may have changed for an update to be worth
// it. Beyond it the page was rewritten, and reads better translated whole.
const maxChanged = 0.6

// contextLimit is how many bytes of a neighbour a prompt shows. Its beginning settles the
// words to use.
const contextLimit = 600

// errWhole says that a page cannot be updated part by part and is to be translated whole.
// It is never a fault of the page.
var errWhole = errors.New("translate the whole page")

// part is one piece of a page to translate: a block, or a value of the front matter.
type part struct {
	label  string // "block 4 (paragraph)"
	masked string
	spans  []string
	sig    signature // what the translation must keep; of a block only
	before neighbour
	after  neighbour
	block  int    // the block of the page it is
	key    string // or the key of the front matter
}

// neighbour is the text beside a part.
type neighbour struct {
	text       string
	translated bool
}

// update translates only what changed since p.Base and puts it into the translation that
// is there. Every other block keeps its translation, but for what settle does to it.
//
// A part that comes back wrong twice stays in the source language, with an issue: the
// rest of the page is better for the update.
//
// **On a base that has no translation, one whose translation does not have a block for
// each of the source's, or a page that mostly changed:** errWhole.
// **On a page that would lose something:** errWhole too; the whole page gets its own
// attempts.
func update(ctx context.Context, m Model, p Page, rules Rules) (Result, error) {
	if strings.TrimSpace(p.Base.Source) == "" || strings.TrimSpace(p.Base.Translation) == "" {
		return Result{}, errWhole
	}
	baseFM, baseBody := SplitMatter(p.Base.Source)
	transFM, transBody := SplitMatter(p.Base.Translation)
	newFM, newBody := SplitMatter(p.Source)
	_, baseBlocks := SplitBlocks(baseBody)
	_, transBlocks := SplitBlocks(transBody)
	lead, newBlocks := SplitBlocks(newBody)

	if len(baseBlocks) != len(transBlocks) {
		return Result{}, fmt.Errorf("%w: the source had %d blocks and its translation %d", errWhole, len(baseBlocks), len(transBlocks))
	}
	ops, ok := alignBlocks(baseBlocks, newBlocks)
	if !ok {
		return Result{}, errWhole
	}
	out, parts := planBlocks(ops, newBlocks, transBlocks, rules)
	if float64(len(parts)) > maxChanged*float64(len(newBlocks)) {
		return Result{}, errWhole
	}
	matter, carried := planMatter(baseFM, transFM, newFM, rules)
	parts = append(parts, matter...)

	results, left, err := translateParts(ctx, m, p, parts)
	if err != nil {
		return Result{}, err
	}
	for i, u := range parts {
		if u.key != "" {
			carried[u.key] = results[i]
		} else {
			out[u.block].Text = matchTrailingNewline(results[i], newBlocks[u.block].Text)
		}
	}
	fm := newFM
	for _, key := range translatedKeys {
		if value := carried[key]; strings.TrimSpace(value) != "" {
			fm, _ = setScalar(fm, key, value)
		}
	}
	body := newBody
	if strings.TrimSpace(newBody) != "" {
		body = JoinBlocks(lead, out)
	}
	// Of the whole page: a definition may be stuck to the block before it only now.
	res := settle(p, matchTrailingNewline(repairMarkdown(fm+body), p.Source), rules)
	res.Updated = len(parts)
	if len(Damaging(res.Issues)) > 0 {
		return Result{}, fmt.Errorf("%w: %s", errWhole, describe(Damaging(res.Issues)))
	}
	res.Issues = append(res.Issues, leftIssues(res, left)...)
	sort.SliceStable(res.Issues, func(a, b int) bool { return res.Issues[a].Line < res.Issues[b].Line })
	return res, nil
}

// leftIssues reports the parts that stay in the source language, where Check has not
// done so.
func leftIssues(res Result, left []leftPart) []Issue {
	fm, body := SplitMatter(res.Text)
	offset := strings.Count(fm, "\n")
	_, blocks := SplitBlocks(body)
	has := map[int]bool{}
	for _, i := range res.Issues {
		has[i.Line] = has[i.Line] || i.Kind == Untranslated
	}
	var issues []Issue
	for _, l := range left {
		line, target := 1, ""
		if l.key == "" && l.block < len(blocks) {
			line, target = offset+blocks[l.block].Line, anchorTarget(blocks[l.block].Kind, blocks[l.block].Text)
		}
		if l.key == "" && has[line] {
			continue
		}
		issues = append(issues, Issue{
			Kind: Untranslated, Line: line, Target: target,
			Message: fmt.Sprintf("%s was not translated: %s", l.label, l.why),
		})
	}
	return issues
}

// planBlocks lines up the new page: the blocks that did not change with the translation
// they have, the others with their source text and a part to translate. A block without a
// word in it is its own translation.
func planBlocks(ops []blockOp, newBlocks, transBlocks []Block, rules Rules) (out []Block, parts []part) {
	out = append([]Block{}, newBlocks...)
	translated := make([]bool, len(newBlocks))
	for _, op := range ops {
		if op.Kind == opEqual {
			out[op.New].Text = matchTrailingNewline(transBlocks[op.Old].Text, newBlocks[op.New].Text)
			translated[op.New] = true
		}
	}
	beside := func(i int) neighbour {
		if i < 0 || i >= len(out) {
			return neighbour{}
		}
		return neighbour{text: shorten(strings.TrimSpace(out[i].Text), contextLimit), translated: translated[i]}
	}
	for _, op := range ops {
		if op.Kind != opChanged && op.Kind != opAdded {
			continue
		}
		b := newBlocks[op.New]
		masked, spans := mask(b.Text, rules)
		if machineBlockKinds[b.Kind] || countWords(blankMachineText(masked)) == 0 {
			continue
		}
		parts = append(parts, part{
			label:  fmt.Sprintf("block %d (%s)", op.New+1, b.Kind),
			masked: masked,
			spans:  spans,
			// Of the masked text, as the reply's will be: masking may change the kind.
			sig:    signatureOf(oneBlock(masked)),
			before: beside(op.New - 1),
			after:  beside(op.New + 1),
			block:  op.New,
		})
	}
	return out, parts
}

// planMatter finds the title and description that changed, and the translations of those
// that did not.
func planMatter(baseFM, transFM, newFM string, rules Rules) (parts []part, carried map[string]string) {
	carried = map[string]string{}
	for _, key := range translatedKeys {
		value, ok := scalar(newFM, key)
		if !ok || strings.TrimSpace(value) == "" {
			continue
		}
		was, had := scalar(baseFM, key)
		trans, _ := scalar(transFM, key)
		if had && was == value && strings.TrimSpace(trans) != "" {
			carried[key] = trans
			continue
		}
		masked, spans := mask(value, rules)
		parts = append(parts, part{label: "the " + key, masked: masked, spans: spans, key: key})
	}
	return parts, carried
}

// leftPart is a part that could not be translated.
type leftPart struct {
	part
	why string
}

// translateParts asks for all parts at once, and once more for those that came back
// wrong. A part that is wrong again is left as it is in the source.
func translateParts(ctx context.Context, m Model, p Page, parts []part) (results []string, left []leftPart, err error) {
	results = make([]string, len(parts))
	pending := make([]int, len(parts))
	for i := range parts {
		pending[i] = i
	}
	for attempt := 1; attempt <= 2 && len(pending) > 0; attempt++ {
		batch := make([]part, len(pending))
		for i, idx := range pending {
			batch[i] = parts[idx]
		}
		raw, err := m.Ask(ctx, partsPrompt(batch, p))
		if err != nil {
			return nil, nil, err
		}
		replies := splitReply(raw, len(batch))
		var again []int
		for i, idx := range pending {
			u := parts[idx]
			text, lost := restore(replies[i], u.spans)
			problems := checkPart(u, replies[i], lost)
			switch {
			case len(problems) == 0:
				results[idx] = text
			case attempt == 1:
				again = append(again, idx)
			default:
				results[idx], _ = restore(u.masked, u.spans)
				left = append(left, leftPart{u, strings.Join(problems, "; ")})
			}
		}
		pending = again
	}
	return results, left, nil
}

// splitReply is the parts of a reply, "" for those that are missing. A reply with too
// many has none: which of them belongs where is a guess.
func splitReply(raw string, want int) []string {
	out := make([]string, want)
	got := strings.Split(stripFence(raw), partSeparator)
	if len(got) > want {
		return out
	}
	for i, t := range got {
		out[i] = strings.Trim(t, "\n")
	}
	return out
}

// checkPart says what is wrong with the translation of one part, whose reply is still
// masked; nil when it can be used.
func checkPart(u part, reply string, lost []string) []string {
	if strings.TrimSpace(reply) == "" {
		return []string{"the model returned nothing"}
	}
	if err := checkPromptEcho(reply); err != nil {
		return []string{err.Error()}
	}
	var problems []string
	for _, span := range lost {
		problems = append(problems, fmt.Sprintf("it lost %q", shorten(span, 60)))
	}
	if u.key != "" {
		if strings.Contains(strings.TrimSpace(reply), "\n") {
			problems = append(problems, "it came back as several lines")
		}
		return problems
	}
	_, blocks := SplitBlocks(reply)
	if len(blocks) != 1 {
		return []string{fmt.Sprintf("it came back as %d blocks", len(blocks))}
	}
	return append(problems, u.sig.diff(signatureOf(blocks[0]))...)
}

// oneBlock is the block that text is, or a paragraph when it is not one.
func oneBlock(text string) Block {
	if _, blocks := SplitBlocks(text); len(blocks) == 1 {
		return blocks[0]
	}
	return Block{Kind: BlockParagraph, Text: text}
}
