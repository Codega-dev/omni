package sign

import (
	"cmp"
	"sort"
	"time"
)

// Kind is what an event row records.
type Kind string

// The kinds of event row.
const (
	KindSigned    Kind = "signed"
	KindWithdrawn Kind = "withdrawn"
	KindPublished Kind = "published"
	// KindCorrected: a publisher kept the page's signatures across a minor
	// correction, so its fingerprint no longer matches them by design.
	KindCorrected Kind = "corrected"
)

// Event is one row of a page's signature history in one draft. Rows are only
// ever added; State derives the present from them.
type Event struct {
	// ID identifies the row, and breaks ties between rows at the same instant.
	ID string
	// Seq is the row's place among the person's rows for the page, counted by
	// whoever records it. It orders rows before any clock does. 0 is a row with
	// no count, ordered by time alone.
	Seq  int
	Kind Kind
	// Email is the person the row is about, in any case.
	Email, Name, Title string
	Meaning            string
	// Fingerprint is what a signed row covered.
	Fingerprint string
	At          time.Time
	// RefersTo is the row a withdrawal or publish is about. State does not
	// need it: a person's latest row decides.
	RefersTo string
}

// Reason is why a signature no longer counts.
type Reason string

// The reasons a signature stops counting.
const (
	// ReasonPageChanged: the page or an image it shows changed after signing.
	ReasonPageChanged Reason = "page_changed"
	// ReasonWithdrawn: the person withdrew it.
	ReasonWithdrawn Reason = "withdrawn"
	// ReasonNoLongerRequired: the page no longer names the person as a signer.
	ReasonNoLongerRequired Reason = "no_longer_required"
)

// Stale is a person's latest row when it no longer counts, with the reason.
// For a withdrawal, Event is the withdrawing row.
type Stale struct {
	Event  Event
	Reason Reason
}

// State is who has signed a page, derived from its history.
type State struct {
	Requirement Requirement
	// Counting are the signed rows that count, one per person, sorted by
	// normalised email.
	Counting []Event
	// Missing are the required signers with no counting signature, sorted.
	Missing []string
	// Stale are the people whose latest row does not count, sorted by email.
	Stale []Stale
	// Satisfied is true when the page needs nobody, or everybody it names has
	// a counting signature. It is false when the requirement is Unknown.
	Satisfied bool
}

// Derive works out who has signed.
//
// A person's latest row among their signed and withdrawn rows decides. Rows
// are ordered by Seq, then by time; at the same instant a withdrawal comes after a
// signature, then the row ID decides, then every other field, so the order is
// total. Published and corrected rows say nothing about who has signed. A signed row counts
// when it is that latest row, matches fingerprint exactly, and the person is
// still required; otherwise it is Stale with the first reason that applies:
// withdrawn, no longer required, page changed.
//
// **Requires:** events are the rows of one draft and page.
//
// **Ensures:** the result depends on the set of events, not their order; a
// blank fingerprint matches nothing; rows with no email are ignored; nothing in
// events is modified. With an Unknown requirement nobody is Missing, nobody is
// Stale as no longer required, and Satisfied is false.
func Derive(req Requirement, fingerprint string, events []Event) State {
	sorted := make([]Event, 0, len(events))
	for _, e := range events {
		if (e.Kind == KindSigned || e.Kind == KindWithdrawn) && NormaliseEmail(e.Email) != "" {
			sorted = append(sorted, e)
		}
	}
	sort.SliceStable(sorted, func(i, j int) bool { return compareEvents(sorted[i], sorted[j]) < 0 })
	latest := map[string]Event{}
	for _, e := range sorted {
		latest[NormaliseEmail(e.Email)] = e
	}
	emails := make([]string, 0, len(latest))
	for em := range latest {
		emails = append(emails, em)
	}
	sort.Strings(emails)

	required := map[string]bool{}
	for _, s := range req.Signers {
		required[s] = true
	}
	st := State{Requirement: req}
	counted := map[string]bool{}
	for _, em := range emails {
		e := latest[em]
		var why Reason
		switch {
		case e.Kind == KindWithdrawn:
			why = ReasonWithdrawn
		case req.Status != Unknown && !required[em]:
			why = ReasonNoLongerRequired
		case fingerprint == "" || e.Fingerprint != fingerprint:
			why = ReasonPageChanged
		}
		if why != "" {
			st.Stale = append(st.Stale, Stale{Event: e, Reason: why})
			continue
		}
		counted[em] = true
		st.Counting = append(st.Counting, e)
	}
	if req.Status == Required {
		for _, s := range req.Signers {
			if !counted[s] {
				st.Missing = append(st.Missing, s)
			}
		}
	}
	st.Satisfied = req.Status == None || (req.Status == Required && len(st.Missing) == 0)
	return st
}

// compareEvents is the total order rows are applied in.
func compareEvents(a, b Event) int {
	if c := cmp.Compare(a.Seq, b.Seq); c != 0 {
		return c
	}
	if c := a.At.Compare(b.At); c != 0 {
		return c
	}
	if c := cmp.Compare(kindRank(a.Kind), kindRank(b.Kind)); c != 0 {
		return c
	}
	for _, p := range [][2]string{
		{a.ID, b.ID}, {a.RefersTo, b.RefersTo}, {a.Fingerprint, b.Fingerprint},
		{a.Email, b.Email}, {a.Name, b.Name}, {a.Title, b.Title}, {a.Meaning, b.Meaning},
	} {
		if c := cmp.Compare(p[0], p[1]); c != 0 {
			return c
		}
	}
	return 0
}

// kindRank puts a withdrawal after a signature made at the same instant.
func kindRank(k Kind) int {
	if k == KindWithdrawn {
		return 1
	}
	return 0
}
