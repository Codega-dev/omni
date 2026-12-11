// Package render turns one ticket comment's GLFM body into the plain-text
// and HTML parts of an outbound mail.
//
// **invariant:** the output is built from the comment's own body and
// nothing else. Fence embeds (live widgets such as omni-table) and
// {{kind:id}} widget sentinels are dropped — a mail reader has no way to
// run them and their bodies can name internal queries — and user: mention
// links become the person's display name, never a link into the app.
package render

import (
	"html"
	"regexp"
	"strings"
)

var (
	sentinelRe = regexp.MustCompile(`\{\{[^{}]*\}\}`)
	mentionRe  = regexp.MustCompile(`\[([^\]]*)\]\(user:([^)\s]+)\)`)
	linkRe     = regexp.MustCompile(`\[([^\]]*)\]\(([^)\s]+)\)`)
	boldRe     = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	codeRe     = regexp.MustCompile("`([^`]+)`")
	headingRe  = regexp.MustCompile(`^#{1,6}\s+`)
)

// Names resolves a user id to a display name; "" means unknown (the
// mention's own link text is used instead).
type Names func(userID string) string

// isEmbed reports whether a fence info string names a live-widget embed
// rather than a code language. Embed kinds carry the "omni-" prefix.
func isEmbed(info string) bool {
	word := strings.ToLower(strings.TrimSpace(info))
	if i := strings.IndexAny(word, " \t"); i >= 0 {
		word = word[:i]
	}
	return strings.HasPrefix(word, "omni-")
}

// MentionIDs lists the user ids a body mentions, for batch resolution.
func MentionIDs(body string) []string {
	var ids []string
	for _, m := range mentionRe.FindAllStringSubmatch(body, -1) {
		ids = append(ids, m[2])
	}
	return ids
}

// Render returns the text and HTML renderings of body.
func Render(body string, names Names) (text, htmlOut string) {
	var tb, hb strings.Builder
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	inFence, embed, inList := false, false, false
	var fenceMark string
	para := []string{}
	flush := func() {
		if len(para) == 0 {
			return
		}
		pl := make([]string, len(para))
		for i, l := range para {
			pl[i] = plain(l, names)
		}
		tb.WriteString(strings.Join(pl, "\n") + "\n\n")
		hb.WriteString("<p>" + strings.Join(inlineHTML(para, names), "<br>\n") + "</p>\n")
		para = para[:0]
	}
	closeList := func() {
		if inList {
			hb.WriteString("</ul>\n")
			inList = false
		}
	}
	var codeText []string
	for _, raw := range lines {
		trim := strings.TrimSpace(raw)
		if inFence {
			if strings.HasPrefix(trim, fenceMark) && strings.Trim(trim, fenceMark[:1]) == "" {
				if !embed {
					tb.WriteString(strings.Join(codeText, "\n") + "\n\n")
					hb.WriteString("<pre>" + html.EscapeString(strings.Join(codeText, "\n")) + "</pre>\n")
				}
				inFence, embed, codeText = false, false, nil
				continue
			}
			codeText = append(codeText, raw)
			continue
		}
		if strings.HasPrefix(trim, "```") || strings.HasPrefix(trim, "~~~") {
			flush()
			closeList()
			fenceMark = trim[:3]
			inFence = true
			embed = isEmbed(strings.TrimLeft(trim, "`~"))
			continue
		}
		line := sentinelRe.ReplaceAllString(raw, "")
		if strings.TrimSpace(line) == "" {
			if strings.TrimSpace(raw) != "" {
				continue // a line that was only a sentinel
			}
			flush()
			closeList()
			continue
		}
		if headingRe.MatchString(strings.TrimSpace(line)) {
			flush()
			closeList()
			h := headingRe.ReplaceAllString(strings.TrimSpace(line), "")
			tb.WriteString(plain(h, names) + "\n\n")
			hb.WriteString("<p><strong>" + inlineHTML([]string{h}, names)[0] + "</strong></p>\n")
			continue
		}
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") {
			flush()
			if !inList {
				hb.WriteString("<ul>\n")
				inList = true
			}
			item := strings.TrimSpace(t[2:])
			tb.WriteString("- " + plain(item, names) + "\n")
			hb.WriteString("<li>" + inlineHTML([]string{item}, names)[0] + "</li>\n")
			continue
		}
		closeList()
		para = append(para, line)
	}
	flush()
	closeList()
	return strings.TrimSpace(tb.String()), strings.TrimSpace(hb.String())
}

// plain renders inline markup as text: mentions as @name, links as
// "text (url)", emphasis and code ticks removed.
func plain(s string, names Names) string {
	s = mentionRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := mentionRe.FindStringSubmatch(m)
		return "@" + mentionName(sub[1], sub[2], names)
	})
	s = linkRe.ReplaceAllString(s, "$1 ($2)")
	s = boldRe.ReplaceAllString(s, "$1")
	s = codeRe.ReplaceAllString(s, "$1")
	return s
}

func mentionName(linkText, id string, names Names) string {
	if names != nil {
		if n := strings.TrimSpace(names(id)); n != "" {
			return n
		}
	}
	return strings.TrimPrefix(strings.TrimSpace(linkText), "@")
}

// inlineHTML escapes each line and maps inline markup to tags. Only
// http(s) links become anchors.
func inlineHTML(lines []string, names Names) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		// Resolve mentions before escaping so the name is escaped once.
		l = mentionRe.ReplaceAllStringFunc(l, func(m string) string {
			sub := mentionRe.FindStringSubmatch(m)
			return "\x00" + mentionName(sub[1], sub[2], names) + "\x01"
		})
		l = linkRe.ReplaceAllStringFunc(l, func(m string) string {
			sub := linkRe.FindStringSubmatch(m)
			if strings.HasPrefix(sub[2], "http://") || strings.HasPrefix(sub[2], "https://") {
				return "\x02" + sub[2] + "\x03" + sub[1] + "\x04"
			}
			return sub[1]
		})
		e := html.EscapeString(l)
		e = strings.NewReplacer("\x00", "<strong>@", "\x01", "</strong>", "\x04", "</a>").Replace(e)
		e = regexp.MustCompile("\x02([^\x03]*)\x03").ReplaceAllString(e, `<a href="$1">`)
		e = boldRe.ReplaceAllString(e, "<strong>$1</strong>")
		e = codeRe.ReplaceAllString(e, "<code>$1</code>")
		out[i] = e
	}
	return out
}
