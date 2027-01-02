package translate

import (
	"fmt"
	"strings"
)

// registerForm is one entry in a built-in register pack: a form that the declared
// register rules out, and what to use instead.
type registerForm struct {
	// wrong is the form that must not appear.
	wrong string
	// right is the form to use instead.
	right string
	// anchored marks a form that is only wrong in a particular position — a verb
	// that is an informal imperative at the start of a sentence but an ordinary
	// third-person present elsewhere ("el sistema selecciona"). These are matched
	// only at the start of a line or sentence.
	anchored bool
	// autoFix marks a substitution that is right in every context it can match.
	// Forms without it are reported with their replacement as a suggestion, for a
	// human to accept, because the correct correction depends on the sentence.
	autoFix bool
	// note explains the rule in the message a reviewer sees.
	note string
}

// spanishFormalForms are the second-person-singular forms that the formal
// "usted" register rules out, with their formal equivalents.
//
// The list is deliberately curated rather than generated. Spanish informal and
// formal verb forms overlap with third-person forms in ways no rule of thumb
// survives: "puedes" is unambiguously informal, but "selecciona" is the informal
// imperative *and* the third-person present, so it is only wrong where a sentence
// starts (anchored), and even then a machine substitution is a judgement call
// (not autoFix). Editors extend this through the guidance file's "Never use"
// table, which has the same two tiers: a row with a replacement is applied, a row
// without one is reported.
var spanishFormalForms = []registerForm{
	// Pronouns and possessives: informal in every context.
	{wrong: "tú", right: "usted", autoFix: true, note: "informal pronoun"},
	{wrong: "ti", right: "usted", autoFix: true, note: "informal pronoun"},
	{wrong: "contigo", right: "con usted", autoFix: true, note: "informal pronoun"},
	{wrong: "tu", right: "su", autoFix: true, note: "informal possessive"},
	{wrong: "tus", right: "sus", autoFix: true, note: "informal possessive"},
	{wrong: "tuyo", right: "suyo", autoFix: true, note: "informal possessive"},
	{wrong: "tuya", right: "suya", autoFix: true, note: "informal possessive"},
	{wrong: "tuyos", right: "suyos", autoFix: true, note: "informal possessive"},
	{wrong: "tuyas", right: "suyas", autoFix: true, note: "informal possessive"},
	// The clitic "te" is informal wherever it appears, but its formal counterpart
	// is le, lo or la depending on the verb — reported, never substituted.
	{wrong: "te", right: "", note: "informal clitic — use le/lo/la as the verb requires"},

	// Present indicative, second person singular: no third-person form collides
	// with these, so they are unambiguous.
	{wrong: "puedes", right: "puede", autoFix: true, note: "informal verb form"},
	{wrong: "debes", right: "debe", autoFix: true, note: "informal verb form"},
	{wrong: "tienes", right: "tiene", autoFix: true, note: "informal verb form"},
	{wrong: "obtienes", right: "obtiene", autoFix: true, note: "informal verb form"},
	{wrong: "quieres", right: "quiere", autoFix: true, note: "informal verb form"},
	{wrong: "necesitas", right: "necesita", autoFix: true, note: "informal verb form"},
	{wrong: "haces", right: "hace", autoFix: true, note: "informal verb form"},
	{wrong: "sabes", right: "sabe", autoFix: true, note: "informal verb form"},
	{wrong: "eres", right: "es", autoFix: true, note: "informal verb form"},
	{wrong: "estás", right: "está", autoFix: true, note: "informal verb form"},
	{wrong: "vas", right: "va", autoFix: true, note: "informal verb form"},
	{wrong: "seleccionas", right: "selecciona", autoFix: true, note: "informal verb form"},
	{wrong: "ingresas", right: "ingresa", autoFix: true, note: "informal verb form"},
	{wrong: "guardas", right: "guarda", autoFix: true, note: "informal verb form"},
	{wrong: "revisas", right: "revisa", autoFix: true, note: "informal verb form"},
	{wrong: "usas", right: "usa", autoFix: true, note: "informal verb form"},
	{wrong: "utilizas", right: "utiliza", autoFix: true, note: "informal verb form"},
	{wrong: "encuentras", right: "encuentra", autoFix: true, note: "informal verb form"},
	{wrong: "deseas", right: "desea", autoFix: true, note: "informal verb form"},

	// Future and conditional, second person singular.
	{wrong: "verás", right: "verá", autoFix: true, note: "informal verb form"},
	{wrong: "podrás", right: "podrá", autoFix: true, note: "informal verb form"},
	{wrong: "deberás", right: "deberá", autoFix: true, note: "informal verb form"},
	{wrong: "tendrás", right: "tendrá", autoFix: true, note: "informal verb form"},
	{wrong: "harás", right: "hará", autoFix: true, note: "informal verb form"},
	{wrong: "recibirás", right: "recibirá", autoFix: true, note: "informal verb form"},
	{wrong: "querrás", right: "querrá", autoFix: true, note: "informal verb form"},

	// Irregular imperatives that exist only as informal commands.
	{wrong: "haz", right: "haga", anchored: true, note: "informal imperative"},
	{wrong: "pon", right: "ponga", autoFix: true, note: "informal imperative"},
	{wrong: "ten", right: "tenga", autoFix: true, note: "informal imperative"},
	{wrong: "ven", right: "venga", anchored: true, note: "informal imperative"},
	// "sal" is also the noun for salt and "ven" the third-person plural of ver,
	// so neither substitution is safe to make unattended.
	{wrong: "sal", right: "salga", anchored: true, note: "informal imperative"},

	// Imperatives with an enclitic pronoun: informal wherever they appear.
	{wrong: "asegúrate", right: "asegúrese", autoFix: true, note: "informal imperative"},
	{wrong: "regístrate", right: "regístrese", autoFix: true, note: "informal imperative"},
	{wrong: "comunícate", right: "comuníquese", autoFix: true, note: "informal imperative"},
	{wrong: "dirígete", right: "diríjase", autoFix: true, note: "informal imperative"},
	{wrong: "ponte", right: "póngase", autoFix: true, note: "informal imperative"},

	// Regular imperatives, which are spelled like the third-person present. Only
	// wrong where a sentence starts, and reported rather than rewritten.
	{wrong: "selecciona", right: "seleccione", anchored: true, note: "informal imperative"},
	{wrong: "ingresa", right: "ingrese", anchored: true, note: "informal imperative"},
	{wrong: "abre", right: "abra", anchored: true, note: "informal imperative"},
	{wrong: "cierra", right: "cierre", anchored: true, note: "informal imperative"},
	{wrong: "guarda", right: "guarde", anchored: true, note: "informal imperative"},
	{wrong: "revisa", right: "revise", anchored: true, note: "informal imperative"},
	{wrong: "elige", right: "elija", anchored: true, note: "informal imperative"},
	{wrong: "escribe", right: "escriba", anchored: true, note: "informal imperative"},
	{wrong: "busca", right: "busque", anchored: true, note: "informal imperative"},
	{wrong: "agrega", right: "agregue", anchored: true, note: "informal imperative"},
	{wrong: "crea", right: "cree", anchored: true, note: "informal imperative"},
	{wrong: "envía", right: "envíe", anchored: true, note: "informal imperative"},
	{wrong: "marca", right: "marque", anchored: true, note: "informal imperative"},
	{wrong: "verifica", right: "verifique", anchored: true, note: "informal imperative"},
	{wrong: "descarga", right: "descargue", anchored: true, note: "informal imperative"},
	{wrong: "configura", right: "configure", anchored: true, note: "informal imperative"},
	{wrong: "usa", right: "use", anchored: true, note: "informal imperative"},
	{wrong: "utiliza", right: "utilice", anchored: true, note: "informal imperative"},
	{wrong: "haz clic", right: "haga clic", autoFix: true, note: "informal imperative"},
}

// registerPack returns the built-in forbidden forms for a language and register.
//
// There is one for formal Spanish. Other languages have what their guidance rules out.
//
// **Requires:** nothing; either argument may be empty.
// **Ensures:** returns rules whose matchers compiled; returns nil when no pack
// covers the language and register.
func registerPack(lang, register string) []ForbiddenRule {
	if register != "formal" || !strings.HasPrefix(strings.ToLower(lang), "es") {
		return nil
	}
	rules := make([]ForbiddenRule, 0, len(spanishFormalForms))
	for _, form := range spanishFormalForms {
		rule := ForbiddenRule{
			Pattern:     form.wrong,
			Replacement: form.right,
			Notes:       form.note + ": the guidance asks for the formal register",
			AutoFix:     form.autoFix,
		}
		if form.anchored {
			rule.matcher = compileTerm(fmt.Sprintf(`/(?m)(?:^|[.!?:;]\s+)(%s)(?:[^\p{L}\p{N}_]|$)/`, form.wrong)).
				withLiteral(form.wrong)
		} else {
			rule.matcher = compileTerm(form.wrong)
		}
		if rule.matcher == nil {
			continue
		}
		rules = append(rules, rule)
	}
	return rules
}
