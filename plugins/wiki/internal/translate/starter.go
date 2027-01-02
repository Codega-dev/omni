package translate

import "fmt"

// StarterGuidance is a guidance file to fill in for a language: what ParseRules reads is
// there in its place, and beside it the questions a translator would ask.
func StarterGuidance(lang string) string {
	name := LanguageName(lang)
	return fmt.Sprintf(`---
title: Translator guidance (%[1]s)
hidden: true
---

# Translator guidance: %[1]s

What the translator should know: who reads these pages, the tone, the words you have
settled on. Write it as you would tell a person; paragraphs and lists both work.

The two lines below and the two tables are read by the checks that every translation goes
through as well, so keep their form.

register: formal

italics: translate

## Readers and tone

- Say here who reads these pages and what they know already.
- Use a formal tone throughout.

## Style

- Do not translate product names: 

## Preferred terms

Where the page has the term on the left, the translation must have yours.

| Term | %[1]s | Notes |
| --- | --- | --- |
|  |  |  |

## Never use

What must not be in a translation. With a replacement it is corrected at once, without one
it is reported to whoever reviews the translation. Between slashes it is a regular
expression.

| Pattern | Replacement | Notes |
| --- | --- | --- |
|  |  |  |
`, name)
}
