package validate

import "testing"

func TestConflictMarkers(t *testing.T) {
	const left = "<<<<<<< HEAD\nMoor at pier one.\n=======\nMoor at pier two.\n>>>>>>> other\n"
	for _, c := range []struct {
		name, body string
		lines      []int
	}{
		{"none", "Moor.\n\n=======\n", nil},
		{"one", "Moor.\n\n" + left, []int{6}},
		{"two", left + "\nAnd:\n\n" + left, []int{4, 12}},
		{"windows lines", "<<<<<<< a\r\nx\r\n=======\r\ny\r\n>>>>>>> b\r\n", []int{4}},
		{"in code", "```\n" + left + "```\n", nil},
		{"not finished", "<<<<<<< HEAD\nMoor.\n", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got []int
			for _, f := range harbourPage(t, c.body) {
				if f.Code != CodeConflictMarkers {
					continue
				}
				if f.Severity != SeverityError {
					t.Errorf("severity = %s", f.Severity)
				}
				got = append(got, f.Line)
			}
			if len(got) != len(c.lines) {
				t.Fatalf("lines = %v, want %v", got, c.lines)
			}
			for i := range got {
				if got[i] != c.lines[i] {
					t.Errorf("lines = %v, want %v", got, c.lines)
				}
			}
		})
	}
}
