package coverage

import (
	"fmt"
	"strings"
)

const voice = "The passages and the answer are written by the same organisation: \"we\", \"the vendor\", \"the supplier\" and its own name and product names all mean it.\n\n"

func judgePrompt(question, answer string, passages []Passage) string {
	var b strings.Builder
	b.WriteString("You compare an organisation's own documentation (the wiki) with an answer it once gave to somebody's question. Decide whether the wiki passages below already state every FACT of the answer. Compare facts, never wording: a paraphrase that states the same fact is support; a fact that only sounds alike is not.\n" + voice)
	fmt.Fprintf(&b, "=== QUESTION ===\n%s\n\n=== ANSWER ===\n%s\n\n", strings.TrimSpace(question), strings.TrimSpace(answer))
	writePassages(&b, passages, nil)
	b.WriteString(judgeRules)
	return b.String()
}

// writePassages writes those of passages that use has, all for nil, each under its
// number from 1.
func writePassages(b *strings.Builder, passages []Passage, use map[int]bool) {
	b.WriteString("=== WIKI PASSAGES ===\n")
	if len(passages) == 0 {
		b.WriteString("(none was found)\n")
	}
	for i, p := range passages {
		if use == nil || use[i+1] {
			fmt.Fprintf(b, "\n[%d] %s (%s)\n%s\n", i+1, p.Section, p.Path, clip(p.Text, maxPassage))
		}
	}
}

const judgeRules = `
=== HOW TO JUDGE ===
1. Break the answer into single facts that can each be checked. Read it together with the question: a bare "Yes." to "Do you lend films?" is the claim "The library lends films". Word each claim so that it makes sense alone (no "it", "this", "the above"). Split lists: a claim that names five partners, standards or formats is five claims.
2. Set aside what cannot be held against the wiki:
   - "fluff": nothing in it can be checked, such as "industry-leading", "we are committed to quality", "we look forward to working with you"; or it only says that a document, press release, webinar, article or video exists or covers a subject, without the fact itself. A fact that names its source stays a fact: "a 2024 study measured 98% agreement" is one. When in doubt, it can be checked.
   - "future": plans, intentions, willingness, or what could be arranged for somebody, instead of what is so today: "we are open to adding more formats", "the certificate is expected in autumn", "we will name a contact person", "can be discussed in the contract". A setting that exists is not future: "the time limit can be set per branch" can be checked.
   - "customer": how things are for ONE NAMED customer or partner, their own installation, contract, duties or process, and not how it is for everyone: "Northgate School cannot restart the server itself because it has no access". Not customer: somebody named only as an example or reference ("used at Northgate School"), or something true for everyone in a sentence that names a customer. When a sentence has both, make the general part a claim of its own.
3. For each other claim, look through every passage and pick one status:
   - "supported": a passage states the same fact. Set "source" to its number and "quote" to the shortest piece of it that states the fact, copied character for character (no paraphrase, no ellipsis, nothing added; under 300 characters). The quote alone must state the fact. Something more general or only related is NOT support: "loans can be renewed" does not support "loans can be renewed twice"; "data is encrypted" does not support "data is encrypted with AES-256"; what is said of one product does not support a claim about another.
   - "contradicted": a passage says otherwise: another number, version or date, the opposite yes or no, somebody else in the same role, or a list that is said to be complete and leaves the item out. Set "source" and "quote", copied character for character. A passage that does not mention the fact, or says more, is no contradiction.
   - "nitpick": no passage has it word for word, but it only says a claim you marked "supported" again, splits a piece off it or widens it slightly, and brings nothing new to check: "flags let staff review" when "flags let staff filter and follow up" is supported. NOT a nitpick: a new number or limit, a standard or version, a name, a certificate, a capability, a step of a process, or how often something is done. Those are "missing".
   - "missing": no passage states it. Set "missingFact" to one sentence that makes sense alone and could be added to a page as it is, with the fact exactly as the answer has it (keep its numbers and names).
4. "verdict": "contradicts" if any claim is contradicted; else "covered" if every claim that can be checked is supported; "missing" if no passage is about the subject at all; else "partial". When you are not sure whether a claim is supported, mark it missing: a wrong "supported" loses a fact for good, a wrong "missing" only proposes a sentence that a person reviews.
5. "rationale": two or three sentences on why, naming the claims that decide it.

Reply with ONLY JSON in this shape:
{"claims":[{"claim":"...","status":"supported","source":2,"quote":"..."},{"claim":"...","status":"missing","missingFact":"..."},{"claim":"...","status":"contradicted","source":1,"quote":"..."},{"claim":"...","status":"nitpick"}],"verdict":"partial","rationale":"..."}
`

// recheckPrompt asks about claims[facts[n]], for which the passages found[n] were found.
func recheckPrompt(question string, claims []Claim, facts []int, found [][]int, passages []Passage) string {
	use := map[int]bool{}
	for _, at := range found {
		for _, n := range at {
			use[n] = true
		}
	}
	var b strings.Builder
	b.WriteString("You check facts against an organisation's own documentation (the wiki). They come from an answer it once gave to somebody's question. A first search did not find them, so each was searched for again by its own words; the passages below are what that found. " + voice)
	fmt.Fprintf(&b, "=== QUESTION (for context) ===\n%s\n\n", strings.TrimSpace(question))
	writePassages(&b, passages, use)
	b.WriteString("\n=== FACTS TO CHECK ===\n")
	for n, i := range facts {
		at := "none"
		if len(found[n]) > 0 {
			at = strings.Trim(strings.Join(strings.Fields(fmt.Sprint(found[n])), ", "), "[]")
		}
		fmt.Fprintf(&b, "%d. %s\n   Passages found for it: %s\n", n+1, claims[i].Missing, at)
	}
	b.WriteString(recheckRules)
	return b.String()
}

const recheckRules = `
=== HOW TO CHECK ===
For each fact, ask: would somebody who reads these passages learn it? Read the passages found for it (any other above counts too) and pick one status:
- "stated": a passage says the same. Compare facts, never wording: a synonym, another term for the same thing, or a more specific statement that implies the fact all count: "copies are made every night" states "backups are taken daily". Set "source" to the passage's number and "quote" to the shortest piece that states it, copied character for character (no paraphrase, no ellipsis, nothing added; under 300 characters). The quote has to state the fact; never quote only a heading or a title.
- "partly": a passage is about it but leaves out something that can be checked: a number, limit or frequency; a version, standard or format; a name; a certificate; who does it; or it speaks of another product. Set "missing" to that detail, in a few words. If you cannot name one, the fact is "stated".
- "contradicted": a passage says otherwise: another number, version or date, the opposite yes or no, somebody else in the same role. Set "source" and "quote", character for character. A passage that does not mention the fact, or says more, is no contradiction.
- "absent": no passage is about it.

Reply with ONLY JSON, one entry for each fact's number:
{"facts":[{"id":1,"status":"stated","source":7,"quote":"..."},{"id":2,"status":"partly","missing":"..."},{"id":3,"status":"absent"}]}
`
