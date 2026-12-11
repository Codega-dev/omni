package inbound

import (
	"regexp"
	"strings"
)

// authResultRe matches one method=result pair in an Authentication-Results
// value (RFC 8601), e.g. "dmarc=fail" or "dkim=pass".
var authResultRe = regexp.MustCompile(`(?i)\b(dkim|spf|dmarc)\s*=\s*([a-z]+)`)

// AuthVerdict reads the sender-authentication verdict — "pass", "fail" or
// "none" — from Authentication-Results headers, trusting only a header
// stamped by authservID (the first token of the value). Headers from any
// other server are ignored: the sender controls those. An empty
// authservID trusts nothing, so every message reads none. Any failing
// dkim/spf/dmarc result is fail; otherwise a passing dmarc or dkim is
// pass.
func AuthVerdict(m Message, authservID string) string {
	authservID = strings.ToLower(strings.TrimSpace(authservID))
	if authservID == "" {
		return "none"
	}
	pass, fail := false, false
	for _, v := range m.AuthResults {
		v = strings.TrimSpace(v)
		id := v
		if i := strings.IndexAny(v, "; \t"); i >= 0 {
			id = v[:i]
		}
		if strings.ToLower(strings.TrimSpace(id)) != authservID {
			continue
		}
		for _, mm := range authResultRe.FindAllStringSubmatch(v, -1) {
			method, result := strings.ToLower(mm[1]), strings.ToLower(mm[2])
			switch {
			case result == "fail":
				fail = true
			case result == "pass" && (method == "dmarc" || method == "dkim"):
				pass = true
			}
		}
	}
	switch {
	case fail:
		return "fail"
	case pass:
		return "pass"
	}
	return "none"
}

var wroteLeadIn = regexp.MustCompile(`(?i)^\s*on\s.+wrote:\s*$`)

// StripQuoted removes quoted earlier mail from a reply body: every
// ">"-prefixed line and the "On … wrote:" lead-in above it (also when
// the client wrapped the lead-in over two lines). What remains is what
// the sender newly wrote. Blank runs left behind collapse.
func StripQuoted(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		if strings.HasPrefix(strings.TrimLeft(l, " \t"), ">") {
			continue
		}
		if wroteLeadIn.MatchString(l) {
			continue
		}
		// Wrapped lead-in: "On Mon, 3 Nov 2026 at 10:00, Ada Lovelace" / "<a@b.c> wrote:".
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(l)), "on ") && i+1 < len(lines) &&
			strings.HasSuffix(strings.TrimSpace(lines[i+1]), "wrote:") {
			i++
			continue
		}
		out = append(out, l)
	}
	var kept []string
	blank := false
	for _, l := range out {
		if strings.TrimSpace(l) == "" {
			if blank {
				continue
			}
			blank = true
		} else {
			blank = false
		}
		kept = append(kept, strings.TrimRight(l, " \t"))
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// EscapeGLFM makes untrusted mail text inert in a GLFM comment body: no
// code fence (backtick or tilde) and no "{{…}}" widget sentinel can
// survive. Every backtick, tilde, and brace is backslash-escaped, so
// the text still reads the same but opens no fence and no sentinel.
func EscapeGLFM(text string) string {
	var b strings.Builder
	for _, r := range text {
		switch r {
		case '`', '~', '{', '}':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}
