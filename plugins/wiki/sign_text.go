package main

import (
	"fmt"
	"strings"
)

// The text blocks the served signatures view shows (pages/signatures.glimmer.go):
// a view label holds a string, so the lists of wiki.signatures.state and
// wiki.signatures.history are also answered as lines.

// signTexts are the view's text blocks.
type signTexts struct {
	StatusText  string `json:"status_text"`
	SignersText string `json:"signers_text"`
	SignedText  string `json:"signed_text"`
	WaitingText string `json:"waiting_text"`
}

// stateTexts words a draft's state: per page, who must sign, who has and when,
// and who is still waited for.
//
// **Ensures:** a signature that no longer counts says so; a page whose signers
// cannot be read says why rather than naming nobody.
func stateTexts(o signState) signTexts {
	var signers, signed, waiting []string
	for _, p := range o.Pages {
		who := p.Signers
		if len(p.AnyOf) > 0 {
			who = append(append([]string{}, who...), "one of "+strings.Join(p.AnyOf, ", "))
		}
		if p.Requirement == "unknown" {
			signers = append(signers, fmt.Sprintf("%s: who must sign can't be read: %s", p.Path, p.Why))
		} else if len(who) > 0 {
			signers = append(signers, p.Path+": "+strings.Join(who, "; "))
		}
		for _, e := range p.Signed {
			signed = append(signed, fmt.Sprintf("%s: %s, %s", p.Path, signerText(e), e.At))
		}
		for _, e := range p.Stale {
			signed = append(signed, fmt.Sprintf("%s: %s, %s (no longer counts: %s)", p.Path, signerText(e), e.At,
				strings.ReplaceAll(string(e.Reason), "_", " ")))
		}
		left := p.Missing
		if len(p.MissingAnyOf) > 0 {
			left = append(append([]string{}, left...), "one of "+strings.Join(p.MissingAnyOf, ", "))
		}
		if len(left) > 0 {
			waiting = append(waiting, p.Path+": "+strings.Join(left, "; "))
		}
		if p.Problem != "" {
			waiting = append(waiting, p.Path+": nobody can sign: "+p.Problem)
		}
	}

	var status string
	switch {
	case !o.Available:
		status = o.Message
	case len(o.Pages) == 0:
		status = "No page needs signatures."
	case o.Satisfied:
		status = "Every page has the signatures it needs."
	case o.Requested:
		status = fmt.Sprintf("Signatures requested by %s, %s.", o.RequestedBy, o.RequestedAt)
	default:
		status = "Signatures have not been requested."
	}
	return signTexts{
		StatusText: status, SignersText: strings.Join(signers, "\n"),
		SignedText: strings.Join(signed, "\n"), WaitingText: strings.Join(waiting, "\n"),
	}
}

// historyTexts words a page's record, newest first. A published page's record
// names nobody it waits for, so SignersText and WaitingText stay empty.
func historyTexts(path, message string, rows []signHistoryRow, truncated bool) signTexts {
	var lines []string
	for _, r := range rows {
		line := fmt.Sprintf("%s: %s %s", r.At, signerText(r.signerOut), r.Kind)
		if r.Deletion {
			line += " (deletion)"
		}
		if !r.Recorded {
			line += " (never counted)"
		}
		lines = append(lines, line)
	}
	status := "Record of signatures on " + path + "."
	switch {
	case message != "":
		status = message
	case len(rows) == 0:
		status = "No signatures are recorded for " + path + "."
	case truncated:
		status += " Older records are not shown."
	}
	return signTexts{StatusText: status, SignedText: strings.Join(lines, "\n")}
}

// signerText is a person as their signature names them.
func signerText(e signerOut) string {
	out := e.Name
	if out == "" {
		out = e.Email
	} else if e.Email != "" {
		out += " <" + e.Email + ">"
	}
	if e.Title != "" {
		out += ", " + e.Title
	}
	return out
}
