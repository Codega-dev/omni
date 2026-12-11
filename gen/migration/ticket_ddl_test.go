package migration

import (
	"strings"
	"testing"

	"example.com/omni/gen/parser"
)

// A ticket read view selects its kind's columns, so it blocks any column
// drop the plan asks for. The pre-drop must name every ticket kind's view;
// the post-migration pass recreates them.
func TestDropTicketViewsSQLNamesEveryTicketView(t *testing.T) {
	s, err := parser.Parse("tickets.dsl", []byte(`
table Tickets {
  id   uuid pk
  kind text filter sort default('ticket')
}

ticket Bugs {
  severity enum(low,high) ? filter
}

ticket Objectives {
  target decimal ? filter sort
}

table Groups {
  id uuid pk
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	sql := DropTicketViewsSQL(s)
	for name := range s.Tables {
		tbl := s.Tables[name]
		if tbl.Ticket == nil {
			continue
		}
		want := "DROP VIEW IF EXISTS \"" + strings.ToLower(tbl.Name) + "\";"
		if !strings.Contains(sql, want) {
			t.Errorf("pre-drop missing %s:\n%s", want, sql)
		}
	}
}
