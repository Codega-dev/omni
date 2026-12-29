package translate

import (
	"fmt"
	"regexp"
	"strings"

	"example.com/omni-plugin-wiki/internal/frontmatter"
	"go.yaml.in/yaml/v3"
)

// translatedKeys are the only front matter values a translation changes. Every other key, value, comment and blank line in the block is
// copied from the source as it is (reconcile).
var translatedKeys = []string{"title", "description"}

// SplitMatter splits a file into its front matter, with both "---" lines, and its body.
// The block is where frontmatter.Split has it, but only when it holds a YAML mapping or
// something that is no YAML at all: a page that begins with a paragraph between two
// thematic breaks has the same shape, and its paragraph is to be translated.
//
// **Ensures:** the two parts are content, byte for byte.
func SplitMatter(content string) (matter, body string) {
	parts, ok := frontmatter.Split([]byte(content))
	if !ok || !isMapping(parts.Block) {
		return "", content
	}
	matter = parts.BOM + parts.Block
	return matter, content[len(matter):]
}

// isMapping reports whether a delimited block's contents are metadata
// rather than prose.
//
// **Requires:** fm is a "---" delimited block.
// **Ensures:** returns true for an empty block, for a YAML mapping, and for
// contents YAML cannot parse; returns false only when the contents parse as some
// other kind of value — a scalar or a list — which is what a paragraph between
// two thematic breaks looks like.
func isMapping(fm string) bool {
	text := inner(fm)
	if strings.TrimSpace(text) == "" {
		return true
	}
	var value any
	if err := yaml.Unmarshal([]byte(text), &value); err != nil {
		return true // broken metadata is still metadata
	}
	if value == nil {
		return true
	}
	_, ok := value.(map[string]any)
	return ok
}

// cutLine splits s at the first newline.
//
// **Requires:** nothing.
// **Ensures:** line is the first line without its terminator; rest is everything
// after the terminator ("" when the line is unterminated); ok is false only when
// s is empty.
func cutLine(s string) (line, rest string, ok bool) {
	if s == "" {
		return "", "", false
	}
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i], s[i+1:], true
	}
	return s, "", true
}

// inner returns the YAML text inside a front matter block, without
// the two "---" delimiter lines.
//
// **Requires:** fm is a block as returned by SplitMatter, or "".
// **Ensures:** returns the lines between the delimiters; returns "" when fm is
// empty or holds no lines between the delimiters.
func inner(fm string) string {
	if fm == "" {
		return ""
	}
	_, rest, ok := cutLine(fm)
	if !ok {
		return ""
	}
	// Drop the closing delimiter line (the last non-empty line of the block).
	lines := strings.Split(rest, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == "---" {
			return strings.Join(lines[:i], "\n")
		}
	}
	return rest
}

// scalar reads a top-level string value out of a raw front matter
// block.
//
// **Requires:** fm is a block as returned by SplitMatter, or "".
// **Ensures:** returns the decoded value and true when key is present at the top
// level with a scalar string value; returns ("", false) when the block is empty,
// unparseable, missing the key, or the key's value is not a string.
func scalar(fm, key string) (string, bool) {
	text := inner(fm)
	if strings.TrimSpace(text) == "" {
		return "", false
	}
	var meta map[string]any
	if err := yaml.Unmarshal([]byte(text), &meta); err != nil {
		return "", false
	}
	v, ok := meta[key]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

// topLevelKeyLine matches a top-level (unindented) mapping key line. Nested keys,
// sequence items and block-scalar continuation lines are all indented, so the
// absence of leading whitespace is what makes a match top-level.
var topLevelKeyLine = regexp.MustCompile(`^([A-Za-z0-9_.-]+)[ \t]*:`)

// setScalar replaces the value of a top-level scalar key in a raw
// front matter block, leaving every other byte of the block untouched.
//
// The value is re-emitted as a single-line YAML scalar: plain when that reads
// back unambiguously as the same string, double-quoted otherwise. Nothing else
// in the block is re-serialised, so key order, comments, quoting style and
// indentation of every other entry survive exactly.
//
// **Requires:** fm is a block as returned by SplitMatter.
// **Ensures:** on success the returned block differs from fm only in the value
// on key's line, and parses back to value for key.
// **On key absent, duplicated, or spanning multiple lines:** returns (fm, false).
// **On a value that cannot be written on one line** (it contains a newline or
// carriage return): returns (fm, false).
func setScalar(fm, key, value string) (string, bool) {
	literal, ok := yamlScalarLiteral(value)
	if !ok {
		return fm, false
	}
	_, rest, ok := cutLine(fm)
	if !ok {
		return fm, false
	}
	openLen := len(fm) - len(rest)
	lines := strings.Split(rest, "\n")

	matched := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "---" {
			break // closing delimiter — stop before the body
		}
		sub := topLevelKeyLine.FindStringSubmatch(line)
		if sub == nil || sub[1] != key {
			continue
		}
		if matched >= 0 {
			return fm, false // duplicated key: too ambiguous to edit
		}
		matched = i
	}
	if matched < 0 {
		return fm, false
	}

	line := lines[matched]
	colon := strings.IndexByte(line, ':')
	rawValue := strings.TrimSpace(line[colon+1:])
	// A block scalar ("|", ">") or an empty value continues onto later lines; a
	// one-line replacement would silently orphan those continuation lines.
	if rawValue == "" || strings.HasPrefix(rawValue, "|") || strings.HasPrefix(rawValue, ">") {
		return fm, false
	}
	lines[matched] = line[:colon+1] + " " + literal
	return fm[:openLen] + strings.Join(lines, "\n"), true
}

// yamlScalarLiteral renders s as a single-line YAML scalar.
//
// yaml.Marshal is not used here because its emitter folds long plain scalars
// across lines at column 80, which would break the single-line replacement
// setScalar performs.
//
// **Requires:** nothing.
// **Ensures:** returns a literal that parses back to exactly s, on one line —
// plain when that is unambiguous, double-quoted with escapes otherwise.
// **On a value containing a newline, carriage return or tab:** returns ("", false).
func yamlScalarLiteral(s string) (string, bool) {
	if strings.ContainsAny(s, "\n\r\t") {
		return "", false
	}
	if isPlainSafeScalar(s) {
		return s, true
	}
	return quoteYAMLDouble(s), true
}

// isPlainSafeScalar reports whether s can be written as an unquoted YAML scalar
// that reads back as the identical string.
//
// **Requires:** s contains no newline, carriage return or tab.
// **Ensures:** returns true only when s has no leading/trailing space, starts
// with no YAML indicator character, contains no ": " or " #" sequence, does not
// end in ":", and does not parse as a non-string scalar (number, bool, null,
// timestamp).
func isPlainSafeScalar(s string) bool {
	if s == "" || s != strings.TrimSpace(s) {
		return false
	}
	if strings.ContainsRune("-?:,[]{}#&*!|>'\"%@`", rune(s[0])) {
		return false
	}
	if strings.Contains(s, ": ") || strings.HasSuffix(s, ":") || strings.Contains(s, " #") {
		return false
	}
	var v any
	if err := yaml.Unmarshal([]byte(s), &v); err != nil {
		return false
	}
	_, isString := v.(string)
	return isString
}

// quoteYAMLDouble wraps s in a YAML double-quoted scalar.
//
// **Requires:** nothing.
// **Ensures:** the result is one line and parses back to exactly s; backslashes
// and double quotes are escaped and control characters are written as \xNN.
func quoteYAMLDouble(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r < 0x20:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// reconcile makes the page out of a reply: the source's front matter with the reply's
// title and description in it, and the reply's body. A model has the whole page, and may
// translate a key, reorder the block, or read the front matter of a page that has nothing
// else as an order to write one; none of that shows in the reply.
//
// **Ensures:** the front matter is the source's but for the values of translatedKeys; a
// page without a body, or without front matter, stays so; where the reply has no body
// the source's is kept. warnings name what was dropped or kept in the source language.
func reconcile(source, translated string) (string, []string) {
	var warnings []string
	srcFM, srcBody := SplitMatter(source)
	transFM, transBody := SplitMatter(translated)

	if srcFM == "" {
		if transFM != "" {
			warnings = append(warnings, "dropped a front matter block the translation invented")
			translated = transBody
		}
		return translated, warnings
	}

	out := srcFM
	for _, key := range translatedKeys {
		srcVal, ok := scalar(srcFM, key)
		if !ok || strings.TrimSpace(srcVal) == "" {
			continue
		}
		transVal, ok := scalar(transFM, key)
		if !ok || strings.TrimSpace(transVal) == "" {
			warnings = append(warnings, fmt.Sprintf("kept the source %s: the translation returned none", key))
			continue
		}
		if transVal == srcVal {
			continue
		}
		replaced, ok := setScalar(out, key, transVal)
		if !ok {
			warnings = append(warnings, fmt.Sprintf("kept the source %s: its value is on several lines", key))
			continue
		}
		out = replaced
	}

	switch {
	case strings.TrimSpace(srcBody) == "":
		if strings.TrimSpace(transBody) != "" {
			warnings = append(warnings, fmt.Sprintf("discarded %d line(s) of body invented for a page that is front matter only",
				strings.Count(strings.TrimSpace(transBody), "\n")+1))
		}
		return out + srcBody, warnings
	case strings.TrimSpace(transBody) == "":
		warnings = append(warnings, "kept the untranslated source body: the translation returned an empty one")
		return out + srcBody, warnings
	default:
		return out + transBody, warnings
	}
}
