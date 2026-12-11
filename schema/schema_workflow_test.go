// Package schema_test pins properties of the shipped schema that other repos
// and the deployment sequence depend on. The whole directory is the schema —
// see parser.MergeDir.
package schema_test

import (
	"strings"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
)

func workflowStatesTable(t *testing.T) ir.TableDef {
	t.Helper()
	s, err := parser.ParseDir(".")
	if err != nil {
		t.Fatalf("schema does not parse: %v", err)
	}
	for _, tbl := range s.Tables {
		if tbl.Name == "WorkflowStates" {
			return tbl
		}
	}
	t.Fatal("no WorkflowStates table in the schema")
	return ir.TableDef{}
}

// A computer-owned workflow state names the function that does its work
// (handler), where its outcomes land (outcome_routes) and its budgets —
// but the model that runs it and the executor it runs through were
// environment variables on the mci process, so every state of every
// workflow ran on the same model. The row now names both, as two real
// columns, not a jsonb blob: the editor binds columns, mci converges
// columns, and a contract in jsonb breaks silently (see the comment on
// Bugs.data). The server stays dumb — both are opaque text to omni,
// validated by the owner plugin.
//
// Nullable on purpose, for the same reason the Bugs contract fields are:
// the columns were added to a table that already has rows, and an added
// NOT NULL column with no default is what makes /schema/apply demand
// allowDestructive. Empty means the plugin's default.
func TestWorkflowStates_ExecutorAndModelAreNullableText(t *testing.T) {
	states := workflowStatesTable(t)
	byName := map[string]*ir.FieldDef{}
	for i := range states.Fields {
		byName[states.Fields[i].Name] = &states.Fields[i]
	}

	for _, name := range []string{"executor", "model"} {
		f, ok := byName[name]
		if !ok {
			t.Errorf("WorkflowStates has no %s column — the executor/model choice is back in the environment", name)
			continue
		}
		if f.Type.Base != "text" {
			t.Errorf("WorkflowStates.%s is %q, want text so the server stays opaque to the owner's vocabulary", name, f.Type.Base)
		}
		if !f.Nullable {
			t.Errorf("WorkflowStates.%s is NOT NULL with no default, so adding it "+
				"needs allowDestructive — the upgrade is meant to be additive", name)
		}
		if !f.Filterable {
			t.Errorf("WorkflowStates.%s is not filterable — the workflow page cannot offer what the workflow already uses", name)
		}
	}
}

// A typed kind's default state is stored, not derived: the row marked
// is_initial is where a ticket of that kind starts when its create names
// no state (converged by the plugin that owns the kind; the structural
// rule — the state nothing leads into — is the fallback for a kind with
// no mark).
//
// Nullable on purpose, for the same reason as executor and model: the
// column was added to a table that already has rows, and an added NOT
// NULL column with no default is what makes /schema/apply demand
// allowDestructive.
func TestWorkflowStates_IsInitialNullableFilterableBool(t *testing.T) {
	states := workflowStatesTable(t)
	byName := map[string]*ir.FieldDef{}
	for i := range states.Fields {
		byName[states.Fields[i].Name] = &states.Fields[i]
	}

	f, ok := byName["is_initial"]
	if !ok {
		t.Fatal("WorkflowStates has no is_initial column — a typed kind's default state is not stored")
	}
	if f.Type.Base != "bool" {
		t.Errorf("WorkflowStates.is_initial is %q, want bool", f.Type.Base)
	}
	if !f.Nullable {
		t.Errorf("WorkflowStates.is_initial is NOT NULL with no default, so adding it " +
			"needs allowDestructive — the upgrade is meant to be additive")
	}
	if !f.Filterable {
		t.Errorf("WorkflowStates.is_initial is not filterable — the stamp cannot find a kind's default state")
	}
}

// A computer state names the work level its work asks the owner plugin's
// scheduler for (1 one file … 4 planning), so a person can change it on the
// workflow page instead of in the owner's code. Nullable on purpose, like
// is_initial: the column was added to a table that already has rows, and an
// added NOT NULL column with no default makes /schema/apply demand
// allowDestructive. Empty means the ticket's own level.
func TestWorkflowStates_LevelNullableFilterableInt(t *testing.T) {
	states := workflowStatesTable(t)
	var f *ir.FieldDef
	for i := range states.Fields {
		if states.Fields[i].Name == "level" {
			f = &states.Fields[i]
		}
	}
	if f == nil {
		t.Fatal("WorkflowStates has no level column — a state cannot name the work level it needs")
	}
	if f.Type.Base != "int" {
		t.Errorf("WorkflowStates.level is %q, want int", f.Type.Base)
	}
	if !f.Nullable {
		t.Errorf("WorkflowStates.level is NOT NULL with no default, so adding it " +
			"needs allowDestructive — the upgrade is meant to be additive")
	}
	if !f.Filterable {
		t.Errorf("WorkflowStates.level is not filterable — the workflow page cannot offer what the workflow already uses")
	}
	var got []string
	for _, v := range f.Validators {
		if v.Kind == "gte" || v.Kind == "lte" {
			got = append(got, v.Kind+"="+strings.Join(v.Args, ","))
		}
	}
	if want := "gte=1,lte=4"; strings.Join(got, ",") != want {
		t.Errorf("WorkflowStates.level validators = %v, want gte=1 and lte=4", f.Validators)
	}
}
