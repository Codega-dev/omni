package addition

import (
	"strings"
	"testing"
)

const placed = "# Guide\n\nIntro *paragraph* here.\n\n## **Cards and Loans**\n\nLoans body.\n\nTwice.\n\nTwice.\n\n---\n\n| Item | Value |\n| --- | --- |\n| Book | 3 |\n| Film | 1 |\n\nAfter the table.\n\n- one\n  - inner\n\n```sh\n# comment\ncurl x\n```\n\nAfter the code.\n"

func TestVerifyAnchor(t *testing.T) {
	for proposed, want := range map[string]string{
		"## Cards and Loans":     "## **Cards and Loans**",  // the marks left out
		"Intro paragraph   here": "Intro *paragraph* here.", // part of a line, other spaces
		"- inner":                "- inner",
		"After the code.":        "After the code.",
	} {
		got, at, err := verifyAnchor(placed, proposed)
		if err != nil || got != want || placed[at:at+len(got)] != got {
			t.Errorf("%q: %q at %d, %v; want %q", proposed, got, at, err, want)
		}
	}
	for proposed, want := range map[string]string{
		"  ":                       "no anchor",
		"A line somebody made up.": "does not appear",
		"Twice.":                   "more than once",
		"curl x":                   "code block",
		"# comment":                "code block",
		"| --- | --- |":            "separator",
	} {
		_, _, err := verifyAnchor(placed, proposed)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", proposed, err, want)
		}
	}
	if _, _, err := verifyAnchor("Above.\n\n---\n\nBelow.\n", "---"); err == nil || !strings.Contains(err.Error(), "no words") {
		t.Errorf("a rule: %v", err)
	}
}

func TestFitAnchor(t *testing.T) {
	for name, tc := range map[string]struct{ anchor, insertion, want, err string }{
		"a row stays":           {"| Book | 3 |", "| Map | 2 |", "| Book | 3 |", ""},
		"a row too wide":        {"| Book | 3 |", "| Map | 2 | x |", "", "columns"},
		"a separator":           {"| Book | 3 |", "| --- | --- |\n| Map | 2 |", "", "separator"},
		"prose below the table": {"| Item | Value |", "Some prose.", "| Film | 1 |", ""},
		"prose after the last":  {"| Film | 1 |", "Some prose.", "| Film | 1 |", ""},
		"no table":              {"Loans body.", "More.", "Loans body.", ""},
		"nothing to insert":     {"| Book | 3 |", "", "| Book | 3 |", ""},
	} {
		anchor, at, err := verifyAnchor(placed, tc.anchor)
		if err != nil {
			t.Fatal(err)
		}
		got, at, err := fitAnchor(placed, anchor, at, tc.insertion)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: %v, want %q", name, err, tc.err)
			}
			continue
		}
		if err != nil || got != tc.want || placed[at:at+len(got)] != got {
			t.Errorf("%s: %q, %v; want %q", name, got, err, tc.want)
		}
	}
}

func TestReplaceCoversWholeLines(t *testing.T) {
	const doc = "# Steps\n\n1. Create the ticket.\n2. **Review it:**\n  - nested item here\n3. Ship it.\n"
	for proposed, ok := range map[string]bool{
		"1. Create the ticket.": true,
		"2. **Review it:":       false,
		"2. **Review it:**":     true,
		"1. Create the":         false,
		"ticket.":               false,
		"  - nested item here":  true,
		"- nested item here":    true,
		"1. Create the ticket.\n2. **Review it:**": true,
		"Create the ticket.\n2. **Review it:**":    false,
	} {
		_, _, err := findAnchor(doc, proposed, Replace, "x")
		if ok != (err == nil) || (err != nil && !strings.Contains(err.Error(), "whole line")) {
			t.Errorf("%q: %v, want ok %v", proposed, err, ok)
		}
	}
	long := "a\nb\nc\nd\ne\nf\ng\n"
	if _, _, err := findAnchor(long, strings.TrimSpace(long), Replace, "x"); err == nil || !strings.Contains(err.Error(), "limit is 6") {
		t.Errorf("seven lines: %v", err)
	}
	wide := strings.Repeat("word ", 200)
	if _, _, err := findAnchor(wide, wide, Replace, "x"); err == nil || !strings.Contains(err.Error(), "limit is 800") {
		t.Errorf("a long line: %v", err)
	}
	if _, _, err := findAnchor(doc, "3. Ship it.", Replace, " 3. Ship it. "); err == nil || !strings.Contains(err.Error(), "identical") {
		t.Errorf("no change: %v", err)
	}
}

func TestJoined(t *testing.T) {
	for _, tc := range [][3]string{
		{"| a | b |", "| c | d |", "| a | b |\n| c | d |"},
		{"- one", "* two", "- one\n* two"},
		{"1. one", "2. two", "1. one\n2. two"},
		{"- one", "Prose.", "- one\n\nProse."},
		{"## H", "Prose.", "## H\n\nProse."},
		{"**Bold** line", "**Another** line", "**Bold** line\n\n**Another** line"},
		{`Ends with a break.\`, "New.", "Ends with a break.\n\nNew."},
	} {
		if got := joined(tc[0], tc[1]); got != tc[2] {
			t.Errorf("%q + %q = %q", tc[0], tc[1], got)
		}
	}
	if cells(`| a \| b | c |`) != 2 || !isSeparator("|---|") || isSeparator("---") || isRow("a | b") || isRow("|") {
		t.Error("a line of a table was misread")
	}
}
