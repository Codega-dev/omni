package plugin

import (
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
	_ "time/tzdata"
)

func TestCut(t *testing.T) {
	items := []int{0, 1, 2, 3, 4}
	for _, c := range []struct {
		w    Window
		want []int
	}{
		{Window{}, items},
		{Window{Limit: 2}, []int{0, 1}},
		{Window{Offset: 3, Limit: 2}, []int{3, 4}},
		{Window{Offset: 4, Limit: math.MaxInt}, []int{4}},
		{Window{Offset: 9, Limit: 2}, []int{}},
		{Window{Offset: -1, Limit: 1}, []int{0}},
	} {
		if got, total := Cut(items, c.w); !slices.Equal(got, c.want) || total != 5 {
			t.Errorf("%+v: %v of %d, want %v of 5", c.w, got, total, c.want)
		}
	}
}

// The names on the wire are what the reader of a page knows (garnish's
// app/servedpage).
func TestRowsOnTheWire(t *testing.T) {
	raw, err := json.Marshal(struct {
		Note string `json:"note"`
		Rows
	}{"two", Rows{Total: 1, Rows: []Row{{Key: "a", Label: "A", Detail: "d", Icon: "i", Open: true, HasKids: true,
		Kids: []Row{{Key: "b", Label: "B"}}, Record: map[string]any{"href": "/a"}}}}})
	const want = `{"note":"two","rows":[{"key":"a","label":"A","detail":"d","icon":"i","kids":[{"key":"b","label":"B"}],"has_kids":true,"open":true,"record":{"href":"/a"}}],"total":1}`
	if err != nil || string(raw) != want {
		t.Errorf("%s, %v\nwant %s", raw, err, want)
	}
	var req struct {
		Draft string `json:"draft"`
		Window
	}
	if err := json.Unmarshal([]byte(`{"draft":"d","offset":2,"limit":3,"parent":"p","zone":"Europe/Paris"}`), &req); err != nil || req.Window != (Window{2, 3, "p", "Europe/Paris"}) {
		t.Errorf("%+v, %v", req, err)
	}
}

// A ticked box and the selected row are two things, and a list can have both.
func TestRow_CheckedAndSelected(t *testing.T) {
	yes, no := true, false
	for want, r := range map[string]Row{
		`{"key":"a","label":"A"}`:                                 {},
		`{"key":"a","label":"A","checked":true}`:                  {Checked: &yes},
		`{"key":"a","label":"A","selected":true}`:                 {Selected: true},
		`{"key":"a","label":"A","checked":false,"selected":true}`: {Checked: &no, Selected: true},
	} {
		r.Key, r.Label = "a", "A"
		if raw, err := json.Marshal(r); err != nil || string(raw) != want {
			t.Errorf("%s, %v; want %s", raw, err, want)
		}
	}
}

func TestWindow_Time(t *testing.T) {
	here := time.Local
	time.Local = time.FixedZone("the server's", 5*60*60)
	defer func() { time.Local = here }()
	for _, c := range []struct{ zone, at, want string }{
		// The clocks go forward at 01:00 UTC on 29 March 2026, and back on 25 October.
		{"Europe/Paris", "2026-03-29T00:59:00Z", "2026-03-29 01:59"},
		{"Europe/Paris", "2026-03-29T01:00:00Z", "2026-03-29 03:00"},
		{"Europe/Paris", "2026-10-25T00:30:00Z", "2026-10-25 02:30"},
		{"Europe/Paris", "2026-10-25T01:30:00Z", "2026-10-25 02:30"},
		{"America/New_York", "2026-12-20T02:30:00Z", "2026-12-19 21:30"},
		{"Asia/Kathmandu", "2026-12-20T02:30:00Z", "2026-12-20 08:15"},
		{"", "2026-07-01T12:00:00Z", "2026-07-01 12:00"},
		{"UTC", "2026-07-01T12:00:00Z", "2026-07-01 12:00"},
		{"Nowhere/At_All", "2026-07-01T12:00:00Z", "2026-07-01 12:00"},
		{"../etc/passwd", "2026-07-01T12:00:00Z", "2026-07-01 12:00"},
		{"Local", "2026-07-01T12:00:00Z", "2026-07-01 12:00"},
	} {
		at, err := time.Parse(time.RFC3339, c.at)
		if err != nil {
			t.Fatal(err)
		}
		if got := (Window{Zone: c.zone}).Time(at).Format("2006-01-02 15:04"); got != c.want {
			t.Errorf("%s in %q: %s, want %s", c.at, c.zone, got, c.want)
		}
	}
}

func TestZoneCache(t *testing.T) {
	var c zoneCache
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for _, name := range []string{"Europe/Paris", "Asia/Kathmandu", "Nowhere/Town", "../zone", ""} {
				c.get(name)
			}
		})
	}
	wg.Wait()
	first := c.get("Europe/Paris")
	if again := c.get("Europe/Paris"); first.String() != "Europe/Paris" || again != first {
		t.Errorf("Paris is %v and then %v", first, again)
	}
	if len(c.of) != 3 {
		t.Errorf("keeps %v", c.of)
	}
	for i := range maxZones {
		c.of[strconv.Itoa(i)] = time.UTC
	}
	kept := len(c.of)
	if at := c.get("Asia/Tokyo"); at.String() != "Asia/Tokyo" || len(c.of) != kept {
		t.Errorf("one too many is %v; keeps %d, had %d", at, len(c.of), kept)
	}
}

func BenchmarkWindow_Time(b *testing.B) {
	at, w := time.Now(), Window{Zone: "Europe/Paris"}
	for b.Loop() {
		w.Time(at)
	}
}
