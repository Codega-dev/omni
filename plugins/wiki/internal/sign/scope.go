package sign

import "strings"

// Scope says which pages are signed. Only pages in the default language are:
// a signer cannot approve text in a language they do not read, so
// translations carry no signature requirement.
type Scope struct {
	// ContentDir is the repository folder the language folders sit in, "" or
	// "." for the root.
	ContentDir string
	// DefaultLanguage is the code of the language that is signed. Empty means
	// no default is configured and every page is in scope.
	DefaultLanguage string
	// Languages are the codes of the repository's language folders.
	Languages []string
}

// Covers reports whether the page at pagePath ("/"-separated, relative to the
// repository root) is signed.
//
// Codes are compared ignoring case and treating "-" as "_". A page is out of
// scope only when a default language is set and the page sits directly in a
// folder of another listed language under ContentDir. Anything that cannot be
// classified, such as a path outside ContentDir, one with no folder, or one in
// a folder that is not a listed language, is in scope.
func (s Scope) Covers(pagePath string) bool {
	def := normLang(s.DefaultLanguage)
	if def == "" {
		return true
	}
	rest := pagePath
	if dir := strings.Trim(s.ContentDir, "/"); dir != "" && dir != "." {
		var ok bool
		if rest, ok = strings.CutPrefix(pagePath, dir+"/"); !ok {
			return true
		}
	}
	folder, _, ok := strings.Cut(rest, "/")
	if !ok {
		return true
	}
	lang := normLang(folder)
	for _, l := range s.Languages {
		if normLang(l) == lang {
			return lang == def
		}
	}
	return true
}

// normLang is the form language codes are compared in.
func normLang(code string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(code), "-", "_"))
}
