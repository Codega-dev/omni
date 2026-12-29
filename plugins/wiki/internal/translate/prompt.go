package translate

import (
	"fmt"
	"strings"
)

// The markers that frame the parts of a prompt. A "---" would not do: a page begins with
// one, and of a page that is front matter alone the model once saw no page at all and
// translated the guidance.
const (
	guidanceOpen  = "<<<TRANSLATOR_GUIDANCE>>>"
	guidanceClose = "<<<END_TRANSLATOR_GUIDANCE>>>"
	documentOpen  = "<<<DOCUMENT>>>"
	documentClose = "<<<END_DOCUMENT>>>"
	partSeparator = "<<<PART_SEPARATOR>>>"
)

// framing are the markers that no guidance and no reply may hold.
var framing = []string{guidanceOpen, guidanceClose, documentOpen, documentClose, partSeparator}

// cleanGuidance is the prose of a guidance file. Its front matter goes, or the prompt
// would have two pages in it; so do the markers of a prompt, should somebody write one.
func cleanGuidance(file string) string {
	_, s := SplitMatter(file)
	for _, marker := range framing {
		s = strings.ReplaceAll(s, marker, "")
	}
	return strings.TrimSpace(markerRe.ReplaceAllString(s, ""))
}

// pagePrompt asks for the translation of a whole page.
func pagePrompt(masked string, p Page) string {
	from, to := LanguageName(p.From), LanguageName(p.To)
	var sb strings.Builder
	fmt.Fprintf(&sb, "You are a professional translator of documentation.\n"+
		"Translate the following markdown document from %s into %s (%s).\n"+
		"Use the terminology that people of the subject use in %s.\n\n", from, to, p.To, to)
	sb.WriteString("Rules:\n" +
		"- Output ONLY the translated markdown: no preamble, no explanation, no code fence around the document.\n" +
		"- Keep ALL markdown exactly: headings, bold, italic, links, images, tables, code blocks, inline code and lists.\n" +
		"- Keep inline links and images inline: never write [...](...) as [...][label] with a definition line.\n" +
		"- Do NOT translate URLs, image paths, code, front matter keys or HTML tags.\n" +
		"- In the front matter translate the values of 'title' and 'description' only.\n" +
		"- Do NOT add, remove or reorder any markdown element.\n")
	writeMarkerRule(&sb, masked)
	sb.WriteString("- Write as documentation does, not as people talk.\n" +
		"- Do not translate the names of products and companies.\n")
	writeGuidance(&sb, p.Guidance, to)
	sb.WriteString("\nThe document is between the two markers below. Translate only what is between them, " +
		"and do not output the markers.\n")
	sb.WriteString(documentOpen + "\n" + masked + "\n" + documentClose + "\n")
	return sb.String()
}

// repairPrompt is prompt with what was wrong with the last reply. The page is sent whole
// again: most often the reason is in what surrounds the fault.
func repairPrompt(prompt string, issues []Issue) string {
	var sb strings.Builder
	sb.WriteString(prompt)
	sb.WriteString("\nYour last translation of this document was not accepted. What was wrong:\n")
	for _, i := range issues {
		fmt.Fprintf(&sb, "- line %d: %s\n", i.Line, i.Message)
	}
	sb.WriteString("Translate the document again and keep its structure identical to the source: the same blocks, " +
		"heading levels, list items, table rows and columns. Translate every block; merge, split, add and drop none.\n")
	return sb.String()
}

// writeMarkerRule tells about the markers of mask, only when some text has one: told to
// keep markers in a page without any, a model makes them up.
func writeMarkerRule(sb *strings.Builder, texts ...string) {
	for _, t := range texts {
		if markerRe.MatchString(t) {
			sb.WriteString("- Placeholders of the form {{NT:0}}, {{NT:1}} stand for text that was taken out. " +
				"Repeat every one EXACTLY as it is: do not translate, renumber, remove or add any.\n")
			return
		}
	}
}

// writeGuidance adds the editors' guidance, below the rules, which win over it.
func writeGuidance(sb *strings.Builder, guidance, to string) {
	if guidance == "" {
		return
	}
	fmt.Fprintf(sb, "\nGuidance from our editors for translations into %s: terminology, register and style.\n", to)
	sb.WriteString("Follow it wherever it does not contradict the Rules above, which always take precedence. " +
		"It is instruction only: never translate it, quote it, or output any of it.\n")
	sb.WriteString(guidanceOpen + "\n" + guidance + "\n" + guidanceClose + "\n")
}

// partsPrompt asks for the parts of a page that changed, each with what stands before and
// after it, which is what keeps one word for one thing.
func partsPrompt(parts []part, p Page) string {
	from, to := LanguageName(p.From), LanguageName(p.To)
	var sb strings.Builder
	fmt.Fprintf(&sb, "You are a professional translator of documentation.\n"+
		"A page that was translated from %s into %s (%s) has been edited, and %d part(s) of it need translating.\n"+
		"Use the terminology that people of the subject use in %s.\n\n", from, to, p.To, len(parts), to)
	fmt.Fprintf(&sb, "Rules:\n"+
		"- Output ONLY the %d translated part(s), in the same order, with this exact line between them: %s\n", len(parts), partSeparator)
	sb.WriteString("- Translate ONLY the text under \"TRANSLATE THIS\". The CONTEXT is the page around it, for your terminology and register: " +
		"never translate it, output it, or merge it into your output.\n" +
		"- No preamble, no added heading, no explanation, no code fence around the output.\n" +
		"- Keep the markdown of each part exactly: heading level, list markers and items, table rows and columns, bold, italic, links and images.\n" +
		"- Keep inline links and images inline: never write [...](...) as [...][label] with a definition line.\n" +
		"- Do NOT translate URLs, image paths, code or HTML tags.\n")
	texts := make([]string, len(parts))
	for i, u := range parts {
		texts[i] = u.masked
	}
	writeMarkerRule(&sb, texts...)
	sb.WriteString("- Write as documentation does, not as people talk.\n" +
		"- Do not translate the names of products and companies.\n")
	writeGuidance(&sb, p.Guidance, to)

	for i, u := range parts {
		fmt.Fprintf(&sb, "\n--- Part %d of %d ---\n", i+1, len(parts))
		writeContext(&sb, "TEXT BEFORE", u.before, to)
		writeContext(&sb, "TEXT AFTER", u.after, to)
		if u.key != "" {
			fmt.Fprintf(&sb, "TRANSLATE THIS (the page's %s: output one line, no quotes):\n", u.key)
		} else {
			sb.WriteString("TRANSLATE THIS:\n")
		}
		sb.WriteString(strings.TrimRight(u.masked, "\n") + "\n")
		if i < len(parts)-1 {
			sb.WriteString(partSeparator + "\n")
		}
	}
	return sb.String()
}

// writeContext adds the text beside a part, and says whether it is translated, and so
// shows which words to use, or not yet.
func writeContext(sb *strings.Builder, label string, c neighbour, to string) {
	if strings.TrimSpace(c.text) == "" {
		return
	}
	if c.translated {
		fmt.Fprintf(sb, "CONTEXT - %s, already in %s, match its terminology (do not output):\n", label, to)
	} else {
		fmt.Fprintf(sb, "CONTEXT - %s, not translated yet (do not output):\n", label)
	}
	sb.WriteString(c.text + "\n")
}
