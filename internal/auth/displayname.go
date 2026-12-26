package auth

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxDisplayName is the longest name taken from a provider, in characters.
const maxDisplayName = 100

// ProfileNames are the name claims of a verified ID token (OIDC Core 5.1) as the
// provider wrote them, "" for one it left out. A provider often lets people type
// their own, so nothing about them is to be trusted but who they are about: use
// Display.
type ProfileNames struct {
	Name   string // name
	Given  string // given_name
	Family string // family_name
}

// Display is the name to put on an account: name, or given_name and family_name
// when name says nothing.
//
// **Ensures:** one line of at most maxDisplayName characters, with single spaces
// and none at the ends, holding a letter or a digit, and no character that is
// invisible or changes how the text around it reads (controls, bidirectional
// overrides and isolates, zero-width marks); or "" when the provider gave no
// such name. A value that is only an email address is no name.
func (n ProfileNames) Display() string {
	if name := cleanName(n.Name); name != "" {
		return name
	}
	return cleanName(n.Given + " " + n.Family)
}

func cleanName(raw string) string {
	if !utf8.ValidString(raw) {
		return ""
	}
	shown := strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case r == '\u200c' || r == '\u200d':
			return r // the joiners Persian and Indic names are spelled with
		case !unicode.IsGraphic(r), strings.ContainsRune(blankLetters, r):
			return -1
		}
		return r
	}, raw)
	name := strings.Join(strings.Fields(shown), " ")
	if utf8.RuneCountInString(name) > maxDisplayName {
		name = strings.TrimSpace(string([]rune(name)[:maxDisplayName]))
	}
	if !strings.ContainsFunc(name, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return ""
	}
	if strings.ContainsAny(name, "@\uff20") && !strings.Contains(name, " ") {
		return ""
	}
	return name
}

// blankLetters count as letters or symbols and are drawn as nothing: the Hangul
// fillers and the empty Braille pattern.
const blankLetters = "\u115f\u1160\u3164\uffa0\u2800"
