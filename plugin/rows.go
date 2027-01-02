package plugin

import (
	"sync"
	"time"
)

// The rows of a list in a served page. A page's Bindings name the handler that fills a
// list (docs/kb/plugins/views.md); it is asked for a window at a time and answers rows
// that are ready to show, so that what they say is the plugin's and not the page's.

// Window is the part of a list that a page asks for, in the request's body beside the
// page's own arguments: embed it in the request.
type Window struct {
	Offset int `json:"offset"`
	// Limit is how many rows at most, 0 for all.
	Limit int `json:"limit"`
	// Parent is the key of the row whose rows below it are asked for, "" for the top.
	Parent string `json:"parent"`
	// Zone names the person's time zone as the IANA database does, such as "Europe/Paris":
	// see Time.
	Zone string `json:"zone"`
}

// Time is t as the person's clock has it at that time of the year, for a row that says when.
// It is UTC where Zone is empty or no zone that this program knows: a list is worth more than
// its times, so it does not fail for them, and the clock of the server's host, which "Local"
// would be, is nobody's who asks. A program that uses it imports time/tzdata, since its host
// may have no zones.
func (w Window) Time(t time.Time) time.Time {
	return t.In(zones.get(w.Zone))
}

// zoneCache keeps the time zones that were asked for: the time package reads one from its
// file at each request, and a list asks for every row. The zero value is ready.
type zoneCache struct {
	mu sync.RWMutex
	of map[string]*time.Location
}

// maxZones is more than there are. The names come from whoever asks, and a host whose files
// have no upper and lower case knows a zone by many.
const maxZones = 1000

var zones zoneCache

// get is the zone called name, or UTC as Window.Time says. A name that is no zone, or one
// too many, is not kept.
func (c *zoneCache) get(name string) *time.Location {
	c.mu.RLock()
	at := c.of[name]
	c.mu.RUnlock()
	if at != nil {
		return at
	}
	at, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC
	}
	if at == time.Local {
		at = time.UTC
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.of == nil {
		c.of = map[string]*time.Location{}
	}
	if len(c.of) < maxZones {
		c.of[name] = at
	}
	return at
}

// Rows is the answer for a window. A handler embeds it beside other fields, which the
// page can show in its labels.
type Rows struct {
	Rows []Row `json:"rows"`
	// Total is how many rows there are below the parent, in all windows.
	Total int `json:"total"`
	// Columns are the columns of a table that the page does not know, such as one for each
	// language. Without them the page's own stay.
	Columns []Column `json:"columns,omitempty"`
	// Again has the page ask again after so many seconds: say it while something runs that
	// the rows tell of, and leave it out once that is over.
	Again int `json:"again,omitempty"`
	// Version says which state of the list the rows are of, for a list that is made anew at
	// times: a page that reads it to its end in windows, such as for a chart, starts again
	// when it changes on the way.
	Version string `json:"version,omitempty"`
}

// Column is a column of a table: Field of the rows' records under a Title.
type Column struct {
	Title string `json:"title"`
	Field string `json:"field"`
	// Chip shows the field, a Chip, as one. A click on it is the page's signal RowAction,
	// whose arguments are the fields of the value and then those of the row.
	Chip bool `json:"chip,omitempty"`
	// Stretch gives the column what room is left.
	Stretch bool `json:"stretch,omitempty"`
}

// Row is a row of a list, ready to show.
type Row struct {
	// Key names the row among all of the list, also those below another one, and stays
	// the same when the list is asked for again.
	Key    string `json:"key"`
	Label  string `json:"label"`
	Detail string `json:"detail,omitempty"` // a second, quieter line
	Icon   string `json:"icon,omitempty"`   // a name of glimmer's icons
	// Kids are the rows below this one. HasKids says instead that there are some, which
	// the page asks for with Window.Parent.
	Kids    []Row `json:"kids,omitempty"`
	HasKids bool  `json:"has_kids,omitempty"`
	// Open shows the rows below from the start.
	Open bool `json:"open,omitempty"`
	// Checked ticks the row's box or clears it, in a list with boxes to tick; without it the
	// row has no box. The page sends back which are ticked, and which are not.
	Checked *bool `json:"checked,omitempty"`
	// Selected has the row be the selected one until the person selects another. At most one
	// row of a list says so. It ticks nothing.
	Selected bool `json:"selected,omitempty"`
	// Record are the row's columns, for a table's and for the arguments of a command.
	Record map[string]any `json:"record,omitempty"`
}

// Cut is the window of items, and how many there are in all. Make rows of what it
// answers, rather than of everything: a row may cost a read.
func Cut[T any](items []T, w Window) (part []T, total int) {
	total = len(items)
	from := min(max(w.Offset, 0), total)
	to := total
	if w.Limit > 0 && w.Limit < total-from {
		to = from + w.Limit
	}
	return items[from:to], total
}
