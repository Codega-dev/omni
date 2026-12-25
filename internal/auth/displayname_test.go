package auth

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestProfileNamesDisplay(t *testing.T) {
	long := strings.Repeat("é", 300)
	for _, c := range []struct {
		in   ProfileNames
		want string
	}{
		{ProfileNames{Name: "Rita Quay"}, "Rita Quay"},
		{ProfileNames{Name: "Rita Quay", Given: "R", Family: "Q"}, "Rita Quay"},
		{ProfileNames{Given: "Rita", Family: "Quay"}, "Rita Quay"},
		{ProfileNames{Family: "Quay"}, "Quay"},
		{ProfileNames{Name: "  ", Given: "Rita"}, "Rita"},
		{ProfileNames{Name: "rita@example.test", Given: "Rita", Family: "Quay"}, "Rita Quay"},
		{ProfileNames{Name: " \tRita\r\n\u00a0 \u2028Quay\u0085"}, "Rita Quay"},
		{ProfileNames{Name: "Rita\x00\x1b[31m Quay\x7f"}, "Rita[31m Quay"},
		{ProfileNames{Name: "Rita \u202eyauQ\u202c \u2066x\u2069\u200f\u061c"}, "Rita yauQ x"},
		{ProfileNames{Name: "Ri\u200bta\ufeff Q\u00aduay\U000e0041"}, "Rita Quay"},
		{ProfileNames{Name: "O'Neil-Smith, Jr. 3rd"}, "O'Neil-Smith, Jr. 3rd"},
		{ProfileNames{Name: "山田 太郎"}, "山田 太郎"},
		{ProfileNames{Name: "علی\u200cرضا"}, "علی\u200cرضا"},
		{ProfileNames{Name: "Rita (rita@example.test)"}, "Rita (rita@example.test)"},
		{ProfileNames{Name: long}, long[:2*maxDisplayName]},
		{ProfileNames{Name: strings.Repeat("a", maxDisplayName-1) + " b"}, strings.Repeat("a", maxDisplayName-1)},
		// Nothing a person could be called.
		{ProfileNames{}, ""},
		{ProfileNames{Name: "rita@example.test"}, ""},
		{ProfileNames{Name: "<rita@example.test>"}, ""},
		{ProfileNames{Name: "rita\uff20example.test"}, ""},
		{ProfileNames{Name: "rita@exam\u200bple.test\u202e"}, ""},
		{ProfileNames{Name: "\u3164\u200d\u2800 \u202e"}, ""},
		{ProfileNames{Name: "--- . ---"}, ""},
		{ProfileNames{Name: "Rita\xff"}, ""},
	} {
		if got := c.in.Display(); got != c.want {
			t.Errorf("%+q: %+q, want %+q", c.in, got, c.want)
		}
	}
}

func FuzzProfileNamesDisplay(f *testing.F) {
	f.Add("Rita \u202eQuay\n", "a", "b")
	f.Fuzz(func(t *testing.T, name, given, family string) {
		got := ProfileNames{name, given, family}.Display()
		if !utf8.ValidString(got) || utf8.RuneCountInString(got) > maxDisplayName || got != strings.Join(strings.Fields(got), " ") ||
			strings.ContainsAny(got, "\n\r\t\x00\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069\u200e\u200f\u061c\u200b\ufeff") {
			t.Errorf("%+q, %+q, %+q: %+q", name, given, family, got)
		}
		if again := (ProfileNames{Name: got}).Display(); again != got {
			t.Errorf("%+q is cleaned again to %+q", got, again)
		}
	})
}
