package validate

import "testing"

func TestLinkMentions(t *testing.T) {
	names := []Mention{{"Pump", "/pump/"}, {"Pump setup", "/pump/setup/"}, {"R&D plan", "/plan/"}, {"Übersicht", "/uebersicht/"}}
	for _, c := range []struct {
		name, src, want string
		n               int
	}{
		{"nothing named", "Turn it on.", "Turn it on.", 0},
		{"as written", "See the pump setup first.", "See the [pump setup](/pump/setup/) first.", 1},
		{"the first mention only", "Pump, pump and pump.", "[Pump](/pump/), pump and pump.", 1},
		{"the longer name and the shorter", "Pump setup before the pump runs.", "[Pump setup](/pump/setup/) before the [pump](/pump/) runs.", 2},
		{"whole words", "Pumps and a pumpkin, a_pump.", "Pumps and a pumpkin, a_pump.", 0},
		{"a sign in the name", "It is in the R&D plan.", "It is in the [R&D plan](/plan/).", 1},
		{"letters of two bytes", "Die übersicht, äpump.", "Die [übersicht](/uebersicht/), äpump.", 1},
		{"linked already", "The [thing](/pump/) is a pump.", "The [thing](/pump/) is a pump.", 0},
		{"not in these", "# Pump\n\n`pump` ![pump](a.png) [the pump](/x/) <b title=\"pump\">\n\n```\npump\n```", "# Pump\n\n`pump` ![pump](a.png) [the pump](/x/) <b title=\"pump\">\n\n```\npump\n```", 0},
		{"in a list and a table", "- a pump\n\n| A |\n| --- |\n| pump setup |", "- a [pump](/pump/)\n\n| A |\n| --- |\n| [pump setup](/pump/setup/) |", 2},
		{"inside bold", "The **pump** runs.", "The **[pump](/pump/)** runs.", 1},
	} {
		got, n := LinkMentions([]byte(c.src), names)
		if string(got) != c.want || n != c.n {
			t.Errorf("%s: %d in\n%s\nwant %d in\n%s", c.name, n, got, c.n, c.want)
		}
	}
}
