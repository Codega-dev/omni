package workflow

// LinkKind describes one canonical ticket-link kind in outward/inward
// terms (Jira's inward/outward labels). Only one kind per relationship
// is stored; the inward side is derived in code.
//
// **invariant:** LinkKinds is the single vocabulary for TicketLinks.kind —
// the DSL enum in schema/core-tickets.dsl must match it (pinned by
// schema/schema_links_test.go). Only relates_to is symmetric.
type LinkKind struct {
	Kind      string
	Outward   string
	Inward    string
	InwardRef string
	Symmetric bool
}

// LinkKinds is the canonical link vocabulary.
var LinkKinds = []LinkKind{
	{Kind: "relates_to", Outward: "relates to", Inward: "relates to", InwardRef: "relates_to", Symmetric: true},
	{Kind: "blocks", Outward: "blocks", Inward: "is blocked by", InwardRef: "blocked_by"},
	{Kind: "validates", Outward: "validates", Inward: "is validated by", InwardRef: "validated_by"},
	{Kind: "mitigates", Outward: "mitigates", Inward: "is mitigated by", InwardRef: "mitigated_by"},
	{Kind: "duplicates", Outward: "duplicates", Inward: "is duplicated by", InwardRef: "duplicated_by"},
	{Kind: "part_of", Outward: "is part of", Inward: "has part", InwardRef: "has_part"},
}

// Lookup returns the LinkKind for kind, or false when unknown.
func Lookup(kind string) (LinkKind, bool) {
	for _, k := range LinkKinds {
		if k.Kind == kind {
			return k, true
		}
	}
	return LinkKind{}, false
}

// ValidLinkKind reports whether kind is in the canonical vocabulary.
func ValidLinkKind(kind string) bool {
	_, ok := Lookup(kind)
	return ok
}

// Label returns the human label for kind: the outward label when
// outward is true, the inward label otherwise. Unknown kinds echo.
func Label(kind string, outward bool) string {
	if k, ok := Lookup(kind); ok {
		if outward {
			return k.Outward
		}
		return k.Inward
	}
	return kind
}

// Edge is one TicketLinks row reduced to its endpoints and kind.
type Edge struct {
	FromTicketID string
	ToTicketID   string
	Kind         string
}

// CanonicalEndpoints normalises symmetric kinds (relates_to) to
// from < to (string order) so the unique index catches A~B vs B~A.
// Directional kinds are returned unchanged.
func CanonicalEndpoints(from, to, kind string) (string, string) {
	if k, ok := Lookup(kind); ok && k.Symmetric {
		if to < from {
			return to, from
		}
	}
	return from, to
}

// LinkCounts folds edges involving ticketID into the guard-context
// Links map: outward edges count under their Kind, inward edges under
// their InwardRef — so a `links.blocked_by` guard is satisfied by an
// inward `blocks` edge. Symmetric kinds count under Kind on both sides.
func LinkCounts(ticketID string, edges []Edge) map[string]int {
	out := map[string]int{}
	for _, e := range edges {
		k, ok := Lookup(e.Kind)
		if !ok {
			continue
		}
		switch {
		case e.FromTicketID == ticketID && e.ToTicketID == ticketID:
			// Self links are rejected at write time; count once if seen.
			out[k.Kind]++
		case e.FromTicketID == ticketID:
			out[k.Kind]++
		case e.ToTicketID == ticketID:
			if k.Symmetric {
				out[k.Kind]++
			} else {
				out[k.InwardRef]++
			}
		}
	}
	return out
}
