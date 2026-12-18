package sign

import (
	"slices"
	"strings"
)

// WhoMustSign is who has to sign a change to a page before it is published:
// the one place that decides it. published is the page as it is on trunk and
// draft the page as the draft would leave it; either may not exist.
//
//   - Everyone the draft's copy names must sign.
//   - When the draft keeps none of the people the published copy names, because
//     it replaces them, drops the list or deletes the page, one of them must
//     sign too (AnyOf). When it keeps one, that person's own signature is the
//     approval of everything the draft does to the list, so there is no AnyOf.
//   - A page that is moved is deleted where it was, and new where it goes.
//
// Both lists are read by ParseRequirement, so the case, order, spacing,
// duplicates and key (`signatures:` or `approvers:`) of a list are not changes
// to it.
//
// **On a published list that cannot be read:** the draft's own signers are
// enough, so a draft can repair the page. A draft that names nobody, or deletes
// the page, is Unknown: the page is repaired first, and then whoever it names
// approves that. A published page with no signers key in what could not be read
// never named anybody, and asks for nothing. This cannot be used to shed a
// signer, because a draft whose own list cannot be read is Unknown and so never
// gets published.
//
// **Ensures:** the answer depends on the two copies and nothing else.
func WhoMustSign(published, draft Page) Requirement {
	req := Requirement{Status: None}
	if draft.Exists {
		req = ParseRequirement(draft.Bytes)
	}
	if req.Status == Unknown || !published.Exists {
		return req
	}
	was := ParseRequirement(published.Bytes)
	switch was.Status {
	case None:
		return req
	case Unknown:
		if req.Status == Required || !mentionsSigners(published.Bytes) {
			return req
		}
		return Requirement{Why: "the published page's list of signers can't be read (" + was.Why +
			"); publish the page with a list that can be read before removing the list or the page"}
	}
	if slices.ContainsFunc(was.Signers, func(s string) bool { return slices.Contains(req.Signers, s) }) {
		return req
	}
	return Requirement{Status: Required, Signers: req.Signers, AnyOf: was.Signers}
}

// mentionsSigners reports whether a page whose signers cannot be read has the
// name of a signers key anywhere in its front matter, or, when the block's end
// cannot be told, anywhere at all.
func mentionsSigners(page []byte) bool {
	text := string(page)
	if l := split(page); l.has {
		text = l.inner
	}
	text = strings.ToLower(text)
	return strings.Contains(text, "signatures") || strings.Contains(text, "approvers")
}
