package plugin

import (
	"encoding/json"
	"math"
	"slices"
	"testing"
	"time"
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
	if err := json.Unmarshal([]byte(`{"draft":"d","offset":2,"limit":3,"parent":"p","zone":-240}`), &req); err != nil || req.Window != (Window{2, 3, "p", -240}) {
		t.Errorf("%+v, %v", req, err)
	}
}

func TestWindow_Time(t *testing.T) {
	at := time.Date(2026, 12, 20, 2, 30, 0, 0, time.UTC)
	if got := (Window{Zone: -240}).Time(at).Format("2006-01-02 15:04"); got != "2026-12-19 22:30" {
		t.Error(got)
	}
}
