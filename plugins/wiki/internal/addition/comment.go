package addition

import (
	"cmp"
	"fmt"
	"strings"
)

// Note is what whoever reviews a change should know of it.
type Note struct {
	// Text is the statement as it was asked for, and Rationale why it goes there.
	Text, Rationale string
	Duplicates      []Hit
	// Quote is the passage of a longer text that Text comes from.
	Quote    string
	Answered []Answer
}

const (
	// maxConflicts is how many conflicts a comment names, and maxQuote how many
	// characters of each side.
	maxConflicts, maxQuote = 3, 500
)

// Comment is the comment on a suggestion that carries out the changes notes are about.
func Comment(notes []Note) string {
	if len(notes) == 1 {
		return notes[0].String()
	}
	parts := []string{fmt.Sprintf("This suggestion combines %d changes to the same place, so they are accepted or declined together.", len(notes))}
	for i, n := range notes {
		parts = append(parts, fmt.Sprintf("Change %d of %d: %s", i+1, len(notes), n))
	}
	return strings.Join(parts, "\n\n")
}

func (n Note) String() string {
	parts := []string{cmp.Or(strings.TrimSpace(n.Rationale), "Somebody asked for this addition.")}
	var conflicts []string
	for _, d := range n.Duplicates {
		if d.Relation == Conflict && strings.TrimSpace(d.Existing) != "" && len(conflicts) < maxConflicts {
			conflicts = append(conflicts, fmt.Sprintf(
				"Conflict with existing text: the new text says “%s” but the page “%s” (%s) says “%s”. Decide which is correct before accepting this suggestion.",
				cut(n.Text, maxQuote), cmp.Or(strings.TrimSpace(d.Title), d.Path), d.Path, cut(d.Existing, maxQuote)))
		}
	}
	if len(conflicts) > 0 {
		parts = append(parts, strings.Join(conflicts, "\n"))
	}
	if q := strings.TrimSpace(n.Quote); q != "" {
		parts = append(parts, "Source: “"+clip(q, MaxSource)+"”")
	}
	var decided []string
	for _, a := range n.Answered {
		if q, a := strings.TrimSpace(a.Question), strings.TrimSpace(a.Answer); a != "" {
			decided = append(decided, "- "+q+" → "+a)
		}
	}
	if len(decided) > 0 {
		parts = append(parts, "Decisions:\n"+strings.Join(decided, "\n"))
	}
	return strings.Join(parts, "\n\n")
}
