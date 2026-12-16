package pluginproto

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"example.com/omni/gen/ir"
)

// shippedSchemaDir resolves the repo's schema/ directory relative to
// this package. Tests skip when the directory is absent rather than
// failing — they pin the shipped core, not the merge helper.
func shippedSchemaDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join("..", "..", "schema")
	if _, err := os.Stat(dir); err != nil {
		t.Skipf("shipped schema not reachable at %s: %v", dir, err)
	}
	return dir
}

func announcedMCIFragment(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "mci.dsl"))
	if err != nil {
		t.Fatalf("read announced mci fragment: %v", err)
	}
	return string(raw)
}

// mergedMCISchema is the round trip step 3 must prove: the core files
// on disk plus the mci fragment as ANNOUNCED (not as a file) converge
// to one schema carrying the whole vocabulary.
func mergedMCISchema(t *testing.T) ir.Schema {
	t.Helper()
	core, err := ReadCoreSchemaDir(shippedSchemaDir(t))
	if err != nil {
		t.Fatalf("ReadCoreSchemaDir: %v", err)
	}
	s, err := ConvergeAnnouncedFragment(core, "mci", announcedMCIFragment(t))
	if err != nil {
		t.Fatalf("ConvergeAnnouncedFragment: %v", err)
	}
	return s
}

func mergedTable(t *testing.T, s ir.Schema, name string) ir.TableDef {
	t.Helper()
	tbl, ok := s.Tables[name]
	if !ok {
		t.Fatalf("no %s in the converged schema", name)
	}
	return tbl
}

func fieldsByName(tbl ir.TableDef) map[string]*ir.FieldDef {
	byName := map[string]*ir.FieldDef{}
	for i := range tbl.Fields {
		byName[tbl.Fields[i].Name] = &tbl.Fields[i]
	}
	return byName
}

// TestAnnouncedFragment_RoundTrip: the announced mci vocabulary converges
// with the core files like a file in schema/ — every kind, series, and
// table the mci suite depends on is present, owned by the fragment, and
// the core tables it builds on are untouched.
func TestAnnouncedFragment_RoundTrip(t *testing.T) {
	s := mergedMCISchema(t)

	// Ticket kinds by slug: renaming one breaks mci at runtime.
	for _, kind := range []string{"Requirements", "Bugs", "Tests", "Objectives", "Labels", "SftTrainings"} {
		tbl := mergedTable(t, s, kind)
		if tbl.Ticket == nil {
			t.Errorf("%s converged as a plain table, want a ticket kind", kind)
		}
	}
	// The series is part of the data model, declared with the kind.
	samples := mergedTable(t, s, "ObjectiveSamples")
	if samples.Series == nil {
		t.Error("ObjectiveSamples converged as a plain table, want a series")
	}
	// Plain tables the vocabulary owns.
	for _, name := range []string{"AgentSessions", "HoldoutScores"} {
		tbl := mergedTable(t, s, name)
		if tbl.Ticket != nil || tbl.Series != nil || tbl.File != nil {
			t.Errorf("%s converged as a kind, want a plain table", name)
		}
	}
	// Core tables the vocabulary builds on.
	for _, name := range []string{"Tickets", "TicketTemplates", "WorkflowStates", "WorkflowTransitions"} {
		mergedTable(t, s, name)
	}

	// The row-convergence directive travels with the fragment that owns
	// the rows: the WorkflowStates rename for the labels vocabulary is
	// in the merge even though the table is core.
	found := false
	for _, r := range s.Renames {
		if r.Table == "WorkflowStates" && len(r.Match) > 0 && len(r.Set) > 0 {
			found = true
		}
	}
	if !found {
		t.Error("no WorkflowStates rename in the converged schema — the announced fragment lost its directive")
	}

	// The retirement traveled too: WorkflowStates carries state_type and
	// turn, and no kind column.
	states := fieldsByName(mergedTable(t, s, "WorkflowStates"))
	if _, ok := states["kind"]; ok {
		t.Error("converged WorkflowStates still carries kind — the retirement did not survive the merge")
	}
	for _, name := range []string{"state_type", "turn"} {
		if _, ok := states[name]; !ok {
			t.Errorf("converged WorkflowStates has no %s column", name)
		}
	}
}

// TestAnnouncedFragment_BugsContract: the cross-repo contract (mci files
// a bug against a component, garnish badges the widget) arrives as
// nullable columns, never as jsonb — ported from the schema suite, now
// proven against the announced fragment instead of a shipped file.
func TestAnnouncedFragment_BugsContract(t *testing.T) {
	bugs := fieldsByName(mergedTable(t, mergedMCISchema(t), "Bugs"))
	for _, name := range []string{"component", "repo", "file_path"} {
		f, ok := bugs[name]
		if !ok {
			t.Errorf("Bugs has no %s column — the contract is back in jsonb", name)
			continue
		}
		if !f.Nullable {
			t.Errorf("Bugs.%s is NOT NULL, forcing a producer to invent a value "+
				"when it cannot tie the finding to one; a wrong value fails as silently as none", name)
		}
		if !f.Nullable && f.Default == "" {
			t.Errorf("adding Bugs.%s would be a destructive migration", name)
		}
	}
	if f, ok := bugs["data"]; ok {
		for _, claimed := range []string{"carries rule, component", "component, dedup_key"} {
			if strings.Contains(f.Description, claimed) {
				t.Errorf("the data column's doc still advertises component as a payload key (%q)", claimed)
			}
		}
	}
}

// TestAnnouncedFragment_ObjectivesContract: the met/missed rule reads the
// direction column, and the evaluator (mci objective_source) plus the
// garnish page both speak above/below — ported from the schema suite,
// decided for above/below (step 3b). The kb page names only "which side
// of the goal line counts as met"; the two consumers settle the words:
// evaluateObjective branches on "below" (else above, empty defaults to
// above) and the page defaults Direction to "above". at_least/at_most
// appear nowhere else in omni, mci, or garnish — no seed, converge, or
// page ever wrote them, so no stored row carries the old words and no
// migration is warranted. The DSL was right; the old test was wrong.
func TestAnnouncedFragment_ObjectivesContract(t *testing.T) {
	s := mergedMCISchema(t)
	obj := fieldsByName(mergedTable(t, s, "Objectives"))
	for _, name := range []string{"current", "target"} {
		f, ok := obj[name]
		if !ok {
			t.Errorf("Objectives has no %s column", name)
			continue
		}
		if !f.Nullable {
			t.Errorf("Objectives.%s is NOT NULL, forcing a producer to invent a value", name)
		}
	}
	f, ok := obj["direction"]
	if !ok {
		t.Fatal("Objectives has no direction column")
	}
	if got := f.Type.EnumValues; len(got) != 2 || got[0] != "above" || got[1] != "below" {
		t.Errorf("Objectives.direction enums = %v, want [above below]", got)
	}

	samples := fieldsByName(mergedTable(t, s, "ObjectiveSamples"))
	id, ok := samples["objective_id"]
	if !ok {
		t.Fatal("ObjectiveSamples has no objective_id column")
	}
	if id.References == nil || id.References.Table != "Objectives" {
		t.Error("ObjectiveSamples.objective_id has no typed FK to Objectives")
	}
	if _, ok := samples["value"]; !ok {
		t.Error("ObjectiveSamples has no value column")
	}
}

// TestAnnouncedFragment_SftTrainingsContract: run identity is required,
// stage outputs are null until their stage runs, and holdout scores are
// a typed table keyed by run — ported from the schema suite. The run's
// description lives on the Tickets anchor, which every kind shares: the
// fragment's restated description folds into the anchor, so it is not
// among SftTrainings' own fields.
func TestAnnouncedFragment_SftTrainingsContract(t *testing.T) {
	s := mergedMCISchema(t)
	byName := fieldsByName(mergedTable(t, s, "SftTrainings"))
	for _, name := range []string{
		"dataset", "base", "out_dir", "min_class_accuracy",
		"holdout", "baseline_compile", "baseline_score",
		"tuned_compile", "tuned_score", "worst_class", "worst_class_accuracy",
		"misfits_open",
	} {
		if _, ok := byName[name]; !ok {
			t.Errorf("SftTrainings has no %s column — the field is unbindable in jsonb", name)
		}
	}
	if _, ok := byName["description"]; ok {
		t.Error("SftTrainings carries its own description column — it must fold into the Tickets anchor")
	}
	anchor := fieldsByName(mergedTable(t, s, "Tickets"))
	if f, ok := anchor["description"]; !ok {
		t.Error("Tickets anchor has no description column — every kind shares it there")
	} else {
		if f.Type.Base != "text" {
			t.Errorf("Tickets.description is %s, want text", f.Type.Base)
		}
		if !f.Nullable {
			t.Error("Tickets.description is NOT NULL, want nullable")
		}
	}
	for _, name := range []string{"dataset", "base", "out_dir"} {
		if f, ok := byName[name]; ok && f.Nullable {
			t.Errorf("SftTrainings.%s is nullable — filing identity must be required", name)
		}
	}
	for _, name := range []string{
		"holdout", "baseline_compile", "baseline_score",
		"tuned_compile", "tuned_score", "worst_class", "worst_class_accuracy",
		"misfits_open",
	} {
		if f, ok := byName[name]; ok && !f.Nullable && f.Default == "" {
			t.Errorf("SftTrainings.%s is NOT NULL with no default — a stage output must be null until its stage runs", name)
		}
	}
	for _, name := range []string{"train_set", "job_key", "baseline_eval", "tuned_eval"} {
		f, ok := byName[name]
		if !ok {
			t.Errorf("SftTrainings has no %s column", name)
			continue
		}
		if f.Type.Base != "text" {
			t.Errorf("SftTrainings.%s is %s, want text", name, f.Type.Base)
		}
		if !f.Nullable {
			t.Errorf("SftTrainings.%s is NOT NULL — it is null until its stage runs", name)
		}
	}
	for _, name := range []string{"train_set", "job_key"} {
		if f, ok := byName[name]; ok && !f.Filterable {
			t.Errorf("SftTrainings.%s is not filterable — runs are looked up by it", name)
		}
	}

	scores := mergedTable(t, s, "HoldoutScores")
	if scores.Ticket != nil || scores.Series != nil || scores.File != nil {
		t.Errorf("HoldoutScores must be a plain table, got ticket=%v series=%v file=%v",
			scores.Ticket != nil, scores.Series != nil, scores.File != nil)
	}
	if !scores.Directives.Scoped {
		t.Error("HoldoutScores is not @scoped — a score would be visible across groups")
	}
	if !scores.Directives.Timestamps {
		t.Error("HoldoutScores is not @timestamps")
	}
	sbyName := fieldsByName(scores)
	for _, name := range []string{
		"id", "group_id", "run_id", "side", "family", "stratum",
		"n", "hits", "accuracy", "compile", "mean_score", "data",
	} {
		if _, ok := sbyName[name]; !ok {
			t.Errorf("HoldoutScores has no %s column", name)
		}
	}
	if f := sbyName["run_id"]; f != nil {
		if f.References == nil || f.References.Table != "SftTrainings" || f.References.Field != "id" {
			t.Errorf("HoldoutScores.run_id references %+v, want SftTrainings.id", f.References)
		}
		if f.Nullable || !f.Filterable {
			t.Errorf("HoldoutScores.run_id nullable=%v filterable=%v, want required and filterable", f.Nullable, f.Filterable)
		}
	}
	if f := sbyName["side"]; f != nil {
		if f.Type.Base != "enum" || len(f.Type.EnumValues) != 2 ||
			f.Type.EnumValues[0] != "base" || f.Type.EnumValues[1] != "tuned" {
			t.Errorf("HoldoutScores.side is %s%v, want enum(base,tuned)", f.Type.Base, f.Type.EnumValues)
		}
	}
	for _, name := range []string{"compile", "mean_score"} {
		if f := sbyName[name]; f != nil && !f.Nullable {
			t.Errorf("HoldoutScores.%s is NOT NULL — it is widget-family only", name)
		}
	}
}

// TestConvergeAnnouncedFragment_CoreMustNotDependOnPlugin: a core table
// with a foreign key into announced vocabulary welds the plugin into
// omni — the converge refuses it.
func TestConvergeAnnouncedFragment_CoreMustNotDependOnPlugin(t *testing.T) {
	core := "table Groups {\n  id uuid pk\n  owner_id uuid ? ->Widgets.id\n}\n"
	announced := "table Widgets {\n  id uuid pk\n}\n"
	if _, err := ConvergeAnnouncedFragment(core, "mci", announced); err == nil {
		t.Error("core referencing plugin vocabulary converged — expected a refusal")
	}
}

// TestConvergeAnnouncedFragment_OneDeclaration: a table declared in both
// core and the announced fragment fails loudly instead of shadowing.
func TestConvergeAnnouncedFragment_OneDeclaration(t *testing.T) {
	core := "table Groups {\n  id uuid pk\n}\n"
	announced := "table Groups {\n  id uuid pk\n  extra text ?\n}\n"
	if _, err := ConvergeAnnouncedFragment(core, "mci", announced); err == nil {
		t.Error("duplicate table declaration converged — expected a refusal")
	}
}

// TestConvergeAnnouncedFragment_EmptyAnnouncement: an empty announcement
// converges to nothing — refuse it rather than record a blank fragment.
func TestConvergeAnnouncedFragment_EmptyAnnouncement(t *testing.T) {
	if _, err := ConvergeAnnouncedFragment("table Groups {\n  id uuid pk\n}\n", "mci", "  \n"); err == nil {
		t.Error("empty announced fragment converged — expected a refusal")
	}
}
