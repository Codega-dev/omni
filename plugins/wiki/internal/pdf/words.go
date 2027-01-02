package pdf

import (
	"strings"

	"github.com/ricochet2200/glimmer/editors"
)

// langWords holds the words a document adds, in one language.
type langWords struct {
	Contents         string
	Page             string
	Legal            string
	Callouts         editors.CalloutLabels
	Draft            string
	SignatureHeading string
	SigName          string
	SigTitle         string
	SigMeaning       string
	SigDate          string
	Cover            CoverWords
}

// CoverWords are the labels of the facts a cover may have, in one language.
type CoverWords struct{ Version, Approved, Owner, Generated string }

// CoverWordsFor is the labels for a language tag, as Document.Language is read.
func CoverWordsFor(lang string) CoverWords { return wordsFor(lang).Cover }

// wordsFor is the table for a language tag such as "de" or "de-AT".
func wordsFor(lang string) langWords {
	primary, _, _ := strings.Cut(strings.ReplaceAll(strings.ToLower(lang), "_", "-"), "-")
	switch primary {
	case "de":
		return langWords{
			Contents:         "Inhalt",
			Page:             "Seite %d von %d",
			Legal:            "© %s %s",
			Callouts:         editors.CalloutLabels{Note: "Hinweis", Tip: "Tipp", Important: "Wichtig", Warning: "Warnung", Caution: "Achtung"},
			Draft:            "Entwurf, nicht freigegeben",
			SignatureHeading: "Unterschriften",
			SigName:          "Name",
			SigTitle:         "Titel",
			SigMeaning:       "Bedeutung",
			SigDate:          "Datum",
			Cover:            CoverWords{Version: "Version", Approved: "Freigegeben", Owner: "Verantwortlich", Generated: "Erstellt"},
		}
	case "fr":
		return langWords{
			Contents:         "Sommaire",
			Page:             "Page %d sur %d",
			Legal:            "© %s %s",
			Callouts:         editors.CalloutLabels{Note: "Note", Tip: "Astuce", Important: "Important", Warning: "Avertissement", Caution: "Attention"},
			Draft:            "Brouillon, non approuvé",
			SignatureHeading: "Signatures",
			SigName:          "Nom",
			SigTitle:         "Titre",
			SigMeaning:       "Sens",
			SigDate:          "Date",
			Cover:            CoverWords{Version: "Version", Approved: "Approuvé", Owner: "Responsable", Generated: "Généré"},
		}
	case "es":
		return langWords{
			Contents:         "Índice",
			Page:             "Página %d de %d",
			Legal:            "© %s %s",
			Callouts:         editors.CalloutLabels{Note: "Nota", Tip: "Consejo", Important: "Importante", Warning: "Advertencia", Caution: "Precaución"},
			Draft:            "Borrador, no aprobado",
			SignatureHeading: "Firmas",
			SigName:          "Nombre",
			SigTitle:         "Cargo",
			SigMeaning:       "Significado",
			SigDate:          "Fecha",
			Cover:            CoverWords{Version: "Versión", Approved: "Aprobado", Owner: "Responsable", Generated: "Generado"},
		}
	case "it":
		return langWords{
			Contents:         "Indice",
			Page:             "Pagina %d di %d",
			Legal:            "© %s %s",
			Callouts:         editors.CalloutLabels{Note: "Nota", Tip: "Suggerimento", Important: "Importante", Warning: "Avviso", Caution: "Attenzione"},
			Draft:            "Bozza, non approvata",
			SignatureHeading: "Firme",
			SigName:          "Nome",
			SigTitle:         "Titolo",
			SigMeaning:       "Significato",
			SigDate:          "Data",
			Cover:            CoverWords{Version: "Versione", Approved: "Approvato", Owner: "Responsabile", Generated: "Generato"},
		}
	case "pt":
		return langWords{
			Contents:         "Sumário",
			Page:             "Página %d de %d",
			Legal:            "© %s %s",
			Callouts:         editors.CalloutLabels{Note: "Nota", Tip: "Dica", Important: "Importante", Warning: "Aviso", Caution: "Cuidado"},
			Draft:            "Rascunho, não aprovado",
			SignatureHeading: "Assinaturas",
			SigName:          "Nome",
			SigTitle:         "Cargo",
			SigMeaning:       "Significado",
			SigDate:          "Data",
			Cover:            CoverWords{Version: "Versão", Approved: "Aprovado", Owner: "Responsável", Generated: "Gerado"},
		}
	default: // en
		return langWords{
			Contents:         "Contents",
			Page:             "Page %d of %d",
			Legal:            "© %s %s",
			Callouts:         editors.CalloutLabels{Note: "Note", Tip: "Tip", Important: "Important", Warning: "Warning", Caution: "Caution"},
			Draft:            "Draft, not approved",
			SignatureHeading: "Signatures",
			SigName:          "Name",
			SigTitle:         "Title",
			SigMeaning:       "Meaning",
			SigDate:          "Date",
			Cover:            CoverWords{Version: "Version", Approved: "Approved", Owner: "Owner", Generated: "Generated"},
		}
	}
}
