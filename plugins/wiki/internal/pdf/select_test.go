package pdf

import (
	"reflect"
	"strings"
	"testing"
)

func testBook() []Entry {
	return []Entry{
		{Level: 1, Section: "Harbour", Intro: "intro/harbour.md", Title: "Ferry Harbour", Markdown: "Where the boats leave."},
		{Level: 2, Place: "going/morning.md", Title: "Morning sailings", Markdown: "The first boat leaves at dawn."},
		{Level: 2, Place: "going/night.md", Title: "Night sailings", Markdown: "Link [the timetable](../routes/left.md) and [the note](../notes/left.md) and [the same name](../notes/left.md#part) again."},
		{Level: 2, Section: "Routes", Intro: "routes/intro.md", Title: "Crossings", Markdown: "Ways across the water."},
		{Level: 3, Place: "routes/island.md", Title: "Island route", Markdown: "Calls at [the pier](../notes/left.md)."},
		{Level: 3, Place: "routes/left.md", Title: "Left in Routes", Markdown: "This page has the same file name in another folder."},
		{Level: 3, Section: "Winter timetable", Intro: "routes/winter.md", Title: "Winter timetable", Markdown: "Fewer boats in the cold months."},
		{Level: 4, Place: "routes/winter-weekday.md", Title: "Weekday winter", Markdown: "Sails on weekdays."},
		{Level: 4, Section: "Holiday sailings", Intro: "routes/holiday.md", Title: "Holiday sailings", Markdown: "Extra boats on holidays."},
		{Level: 5, Place: "routes/holiday-sunday.md", Title: "Sunday holiday", Markdown: "Sails on Sundays."},
		{Level: 3, Place: "routes/empty.md", Title: "Blank page", Markdown: " \n\t "},
		{Level: 2, Section: "Quiet pier"},
		{Level: 3, Place: "quiet/blank.md", Title: "Blank sheet", Markdown: "  \n"},
		{Level: 2, Section: "Tickets"},
		{Level: 3, Place: "tickets/desk.md", Title: "Ticket desk", Markdown: "Buy tickets here."},
		{Level: 2, Section: "Harbour notes"},
		{Level: 3, Place: "notes/left.md", Title: "Left note", Markdown: "This note is left out."},
		{Level: 3, Place: "notes/kept.md", Title: "Kept note", Markdown: "This note stays."},
	}
}

func TestSelect(t *testing.T) {
	book := testBook()

	t.Run("whole book titles and levels", func(t *testing.T) {
		got, leftOut := Select(book, nil)
		want := []Page{
			{Level: 1, Title: "Ferry Harbour", Place: "intro/harbour.md", Markdown: "Where the boats leave."},
			{Level: 2, Title: "Morning sailings", Place: "going/morning.md", Markdown: "The first boat leaves at dawn."},
			{Level: 2, Title: "Night sailings", Place: "going/night.md", Markdown: "Link [the timetable](../routes/left.md) and [the note](../notes/left.md) and [the same name](../notes/left.md#part) again."},
			{Level: 2, Title: "Crossings", Place: "routes/intro.md", Markdown: "Ways across the water."},
			{Level: 3, Title: "Island route", Place: "routes/island.md", Markdown: "Calls at [the pier](../notes/left.md)."},
			{Level: 3, Title: "Left in Routes", Place: "routes/left.md", Markdown: "This page has the same file name in another folder."},
			{Level: 3, Title: "Winter timetable", Place: "routes/winter.md", Markdown: "Fewer boats in the cold months."},
			{Level: 4, Title: "Weekday winter", Place: "routes/winter-weekday.md", Markdown: "Sails on weekdays."},
			{Level: 4, Title: "Holiday sailings", Place: "routes/holiday.md", Markdown: "Extra boats on holidays."},
			{Level: 5, Title: "Sunday holiday", Place: "routes/holiday-sunday.md", Markdown: "Sails on Sundays."},
			{Level: 2, Title: "Tickets"},
			{Level: 3, Title: "Ticket desk", Place: "tickets/desk.md", Markdown: "Buy tickets here."},
			{Level: 2, Title: "Harbour notes"},
			{Level: 3, Title: "Left note", Place: "notes/left.md", Markdown: "This note is left out."},
			{Level: 3, Title: "Kept note", Place: "notes/kept.md", Markdown: "This note stays."},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("pages:\n got %+v\nwant %+v", got, want)
		}
		if len(leftOut) != 0 {
			t.Errorf("leftOut: got %v, want none", leftOut)
		}
	})

	t.Run("intro fills its section", func(t *testing.T) {
		entries := []Entry{
			{Level: 1, Section: "Harbour", Intro: "intro/harbour.md", Title: "Ferry Harbour", Markdown: "Where the boats leave."},
			{Level: 2, Place: "going/morning.md", Title: "Morning sailings", Markdown: "The first boat leaves at dawn."},
		}
		got, _ := Select(entries, nil)
		want := []Page{
			{Level: 1, Title: "Ferry Harbour", Place: "intro/harbour.md", Markdown: "Where the boats leave."},
			{Level: 2, Title: "Morning sailings", Place: "going/morning.md", Markdown: "The first boat leaves at dawn."},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("pages: got %+v, want %+v", got, want)
		}
	})

	t.Run("empty page gives no page and empties its section", func(t *testing.T) {
		got, _ := Select(book, nil)
		for _, pg := range got {
			if pg.Title == "Blank page" || pg.Title == "Blank sheet" || pg.Title == "Quiet pier" {
				t.Errorf("empty page or emptied section kept: %+v", pg)
			}
		}
	})

	t.Run("excluding a page empties a section", func(t *testing.T) {
		got, leftOut := Select(book, []string{"tickets/desk.md"})
		for _, pg := range got {
			if pg.Title == "Ticket desk" || pg.Title == "Tickets" {
				t.Errorf("excluded page or emptied section kept: %+v", pg)
			}
		}
		if len(leftOut) != 0 {
			t.Errorf("leftOut: got %v, want none", leftOut)
		}
	})

	t.Run("excluding the only page of a nested section drops that section", func(t *testing.T) {
		got, _ := Select(book, []string{"routes/holiday-sunday.md"})
		for _, pg := range got {
			if pg.Title == "Holiday sailings" || pg.Title == "Sunday holiday" {
				t.Errorf("nested section or its page kept: %+v", pg)
			}
		}
		foundWinter := false
		for _, pg := range got {
			if pg.Title == "Winter timetable" {
				foundWinter = true
			}
		}
		if !foundWinter {
			t.Error("parent section Winter timetable was dropped")
		}
	})

	t.Run("excluding a section with hash includes nested sections", func(t *testing.T) {
		got, _ := Select(book, []string{"#Winter timetable"})
		for _, pg := range got {
			switch pg.Title {
			case "Winter timetable", "Weekday winter", "Holiday sailings", "Sunday holiday":
				t.Errorf("excluded section content kept: %+v", pg)
			}
		}
		foundRoutes := false
		for _, pg := range got {
			if pg.Title == "Crossings" {
				foundRoutes = true
			}
		}
		if !foundRoutes {
			t.Error("section outside the exclusion was dropped")
		}
	})

	t.Run("links into a left-out page print as plain text", func(t *testing.T) {
		got, leftOut := Select(book, []string{"notes/left.md"})
		var night, island Page
		var foundNight, foundIsland, foundLeft bool
		for _, pg := range got {
			switch pg.Place {
			case "going/night.md":
				night, foundNight = pg, true
			case "routes/island.md":
				island, foundIsland = pg, true
			case "notes/left.md":
				foundLeft = true
			}
		}
		if foundLeft {
			t.Error("excluded page notes/left.md was kept")
		}
		if !foundNight || !foundIsland {
			t.Fatalf("linking pages missing: night=%v island=%v", foundNight, foundIsland)
		}
		wantNight := "Link [the timetable](../routes/left.md) and the note and the same name again."
		if night.Markdown != wantNight {
			t.Errorf("night markdown:\n got %q\nwant %q", night.Markdown, wantNight)
		}
		wantIsland := "Calls at the pier."
		if island.Markdown != wantIsland {
			t.Errorf("island markdown: got %q, want %q", island.Markdown, wantIsland)
		}
		if !reflect.DeepEqual(leftOut, []string{"notes/left.md"}) {
			t.Errorf("leftOut: got %v, want [notes/left.md]", leftOut)
		}
	})

	t.Run("same named page in another folder is kept", func(t *testing.T) {
		got, leftOut := Select(book, []string{"notes/left.md"})
		var night Page
		found, foundLeft := false, false
		for _, pg := range got {
			if pg.Place == "going/night.md" {
				night, found = pg, true
			}
			if pg.Place == "routes/left.md" {
				foundLeft = true
			}
		}
		if !found {
			t.Fatal("going/night.md missing")
		}
		if !foundLeft {
			t.Fatal("routes/left.md should not match excluded notes/left.md")
		}
		const keptLink = "[the timetable](../routes/left.md)"
		if !contains(night.Markdown, keptLink) {
			t.Errorf("link to routes/left.md was not kept: %q", night.Markdown)
		}
		if len(leftOut) != 1 || leftOut[0] != "notes/left.md" {
			t.Errorf("leftOut: got %v, want [notes/left.md]", leftOut)
		}
	})

	t.Run("code, nested text, images and reference links", func(t *testing.T) {
		entries := []Entry{
			{Level: 1, Place: "guide/main.md", Title: "Main", Markdown: "Code `[wide](../notes/wide.md)` and\n```\n[wide](../notes/wide.md)\n```\n[both [two] names](../notes/wide.md), [![alt](pic.png)](../notes/left.md), [by ref][r], [shortcut], ![standalone](pic.png).\n\n[r]: ../notes/left.md\n[shortcut]: ../notes/left.md\n"},
			{Level: 1, Place: "notes/left.md", Title: "Left", Markdown: "Left out."},
			{Level: 1, Place: "notes/wide.md", Title: "Wide", Markdown: "Also left out."},
		}
		got, leftOut := Select(entries, []string{"notes/left.md", "notes/wide.md"})
		want := []Page{{
			Level: 1,
			Title: "Main",
			Place: "guide/main.md",
			Markdown: "Code `[wide](../notes/wide.md)` and\n```\n[wide](../notes/wide.md)\n```\n" +
				"both [two] names, ![alt](pic.png), by ref, shortcut, ![standalone](pic.png).\n\n" +
				"[r]: ../notes/left.md\n[shortcut]: ../notes/left.md\n",
		}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("pages:\n got %+v\nwant %+v", got, want)
		}
		wantLeft := []string{"notes/left.md", "notes/wide.md"}
		if !reflect.DeepEqual(leftOut, wantLeft) {
			t.Errorf("leftOut: got %v, want %v", leftOut, wantLeft)
		}
	})

	t.Run("links wrapping over a line break print as plain text", func(t *testing.T) {
		entries := []Entry{
			{Level: 1, Place: "guide/main.md", Title: "Main", Markdown: "See [the night\ncrossing](../notes/left.md) today and [the pier](\n../notes/left.md) too.\n"},
			{Level: 1, Place: "notes/left.md", Title: "Left", Markdown: "Left out."},
		}
		got, leftOut := Select(entries, []string{"notes/left.md"})
		want := []Page{{
			Level:    1,
			Title:    "Main",
			Place:    "guide/main.md",
			Markdown: "See the night\ncrossing today and the pier too.\n",
		}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("pages:\n got %+v\nwant %+v", got, want)
		}
		if !reflect.DeepEqual(leftOut, []string{"notes/left.md"}) {
			t.Errorf("leftOut: got %v, want [notes/left.md]", leftOut)
		}
	})

	t.Run("a link resolves to the earlier form even when a later form is left out", func(t *testing.T) {
		entries := []Entry{
			{Level: 1, Place: "guide/main.md", Title: "Main", Markdown: "See [r](../routes) here."},
			{Level: 1, Place: "routes.md", Title: "Routes", Markdown: "Routes page."},
			{Level: 1, Place: "routes/index.md", Title: "Routes index", Markdown: "Index page."},
		}
		got, leftOut := Select(entries, []string{"routes/index.md"})
		if len(got) != 2 || got[0].Markdown != "See [r](../routes) here." {
			t.Errorf("pages: got %+v, want the link kept and routes/index.md dropped", got)
		}
		if len(leftOut) != 0 {
			t.Errorf("leftOut: got %v, want none", leftOut)
		}
	})

	t.Run("code in blockquotes, indented fences and indented blocks", func(t *testing.T) {
		markdown := "> ```\n> [q](../notes/left.md)\n> ```\n\n    ```\n    [w](../notes/left.md)\n    ```\n\n    [c](../notes/left.md)\n\nSee [here](../notes/left.md).\n"
		entries := []Entry{
			{Level: 1, Place: "guide/main.md", Title: "Main", Markdown: markdown},
			{Level: 1, Place: "notes/left.md", Title: "Left", Markdown: "Left out."},
		}
		got, leftOut := Select(entries, []string{"notes/left.md"})
		wantMarkdown := strings.Replace(markdown, "See [here](../notes/left.md).", "See here.", 1)
		if len(got) != 1 || got[0].Markdown != wantMarkdown {
			t.Fatalf("pages: got %+v, want markdown %q", got, wantMarkdown)
		}
		if !reflect.DeepEqual(leftOut, []string{"notes/left.md"}) {
			t.Errorf("leftOut: got %v, want [notes/left.md]", leftOut)
		}
	})

	t.Run("running twice gives equal results", func(t *testing.T) {
		pages1, left1 := Select(book, []string{"notes/left.md", "tickets/desk.md"})
		pages2, left2 := Select(book, []string{"notes/left.md", "tickets/desk.md"})
		if !reflect.DeepEqual(pages1, pages2) {
			t.Errorf("pages differ between runs:\n%+v\n%+v", pages1, pages2)
		}
		if !reflect.DeepEqual(left1, left2) {
			t.Errorf("leftOut differ between runs: %v vs %v", left1, left2)
		}
	})
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
