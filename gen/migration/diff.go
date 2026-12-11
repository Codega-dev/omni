package migration

import (
	"sort"
	"strings"
)

// Diff returns the ordered ops needed to mutate `current` into
// `desired`. Both schemas must satisfy the sortSchema invariant
// (BuildDesired and Introspect both arrange that).
//
// Ordering is fixed and deliberate: drops first (FKs → checks →
// indexes → columns → PKs → tables), then alters (column type /
// nullable / default), then creates (tables → columns → PKs →
// indexes → FKs → checks). The grouping isn't aesthetic: FKs must be
// dropped before the columns they reference, and added after both
// tables exist. The single-transaction Apply relies on this order to
// avoid mid-flight constraint violations.
//
// Diff is purely structural. It treats anything that introspection
// reports but the desired schema doesn't define as drift to remove
// (per the strict-destructive policy, Plan's job is to refuse those
// drops unless the operator opts in). It cannot detect renames — a
// rename surfaces as drop+add, which is the safe interpretation.
//
// **invariant:** Diff(s, s) is the empty slice for any schema s that
// satisfies sortSchema (this is the idempotency property the test
// suite pins on every fixture).
func Diff(desired, current Schema) []Op {
	var ops []Op

	desiredByName := tableMap(desired)
	currentByName := tableMap(current)

	// --------------- 1. DROP PHASE ---------------
	// FKs first: they hold references that would block later drops.
	// Order: by table name, by FK name (deterministic).
	for _, ct := range current.Tables {
		dt, tableSurvives := desiredByName[ct.Name]
		for _, fk := range ct.ForeignKeys {
			drop := !tableSurvives
			if tableSurvives {
				dfk := dt.FindForeignKey(fk.Name)
				if dfk == nil || !fkEqual(*dfk, fk) {
					drop = true
				}
			}
			if drop {
				ops = append(ops, DropForeignKey{Table: ct.Name, Name: fk.Name})
			}
		}
	}

	// Checks.
	for _, ct := range current.Tables {
		dt, tableSurvives := desiredByName[ct.Name]
		for _, ck := range ct.Checks {
			drop := !tableSurvives
			if tableSurvives {
				dck := dt.FindCheck(ck.Name)
				if dck == nil || !checkEqual(*dck, ck) {
					drop = true
				}
			}
			if drop {
				ops = append(ops, DropCheck{Table: ct.Name, Name: ck.Name})
			}
		}
	}

	// Indexes. Skip indexes that PG auto-creates for the PK — they
	// vanish with DropPrimaryKey and would double-drop here.
	for _, ct := range current.Tables {
		dt, tableSurvives := desiredByName[ct.Name]
		for _, idx := range ct.Indexes {
			if ct.PrimaryKey != nil && idx.Name == ct.PrimaryKey.Name {
				continue
			}
			drop := !tableSurvives
			if tableSurvives {
				didx := dt.FindIndex(idx.Name)
				if didx == nil || !indexEqual(*didx, idx) {
					drop = true
				}
			}
			if drop {
				ops = append(ops, DropIndex{Name: idx.Name})
			}
		}
	}

	// Columns (only on tables that survive — others vanish with the
	// table).
	for _, ct := range current.Tables {
		dt, tableSurvives := desiredByName[ct.Name]
		if !tableSurvives {
			continue
		}
		for _, col := range ct.Columns {
			if dt.FindColumn(col.Name) == nil {
				ops = append(ops, DropColumn{Table: ct.Name, Column: col.Name})
			}
		}
	}

	// PKs that have changed.
	for _, ct := range current.Tables {
		dt, tableSurvives := desiredByName[ct.Name]
		if !tableSurvives || ct.PrimaryKey == nil {
			continue
		}
		if dt.PrimaryKey == nil || !pkEqual(*dt.PrimaryKey, *ct.PrimaryKey) {
			ops = append(ops, DropPrimaryKey{Table: ct.Name, Name: ct.PrimaryKey.Name})
		}
	}

	// Tables. CASCADE clears any FKs we didn't see (drift inserted by
	// hand outside the DSL). Order by name — CASCADE makes the
	// ordering safe regardless.
	for _, ct := range current.Tables {
		if _, ok := desiredByName[ct.Name]; !ok {
			ops = append(ops, DropTable{Name: ct.Name})
		}
	}

	// --------------- 2. ALTER PHASE ---------------
	// Only for columns whose Table+Column exists on both sides.
	for _, dt := range desired.Tables {
		ct, exists := currentByName[dt.Name]
		if !exists {
			continue
		}
		for _, dc := range dt.Columns {
			cc := ct.FindColumn(dc.Name)
			if cc == nil {
				continue
			}
			if dc.Type != cc.Type {
				ops = append(ops, AlterColumnType{
					Table: dt.Name, Column: dc.Name, NewType: dc.Type,
				})
			}
			if dc.Nullable != cc.Nullable {
				ops = append(ops, AlterColumnNullable{
					Table: dt.Name, Column: dc.Name, Nullable: dc.Nullable,
				})
			}
			if dc.Default != cc.Default {
				ops = append(ops, AlterColumnDefault{
					Table: dt.Name, Column: dc.Name, Default: dc.Default,
				})
			}
		}
	}

	// --------------- 3. CREATE PHASE ---------------
	// New tables. FKs are added separately below so table order
	// doesn't matter for referential integrity.
	for _, dt := range desired.Tables {
		if _, exists := currentByName[dt.Name]; !exists {
			ops = append(ops, CreateTable{Table: dt})
		}
	}

	// New columns on surviving tables.
	for _, dt := range desired.Tables {
		ct, exists := currentByName[dt.Name]
		if !exists {
			continue
		}
		for _, dc := range dt.Columns {
			if ct.FindColumn(dc.Name) == nil {
				ops = append(ops, AddColumn{Table: dt.Name, Column: dc})
			}
		}
	}

	// PKs: add on new tables, or readd after a drop above.
	for _, dt := range desired.Tables {
		if dt.PrimaryKey == nil {
			continue
		}
		ct, exists := currentByName[dt.Name]
		needAdd := !exists
		if exists {
			if ct.PrimaryKey == nil {
				needAdd = true
			} else if !pkEqual(*dt.PrimaryKey, *ct.PrimaryKey) {
				needAdd = true
			}
		}
		if needAdd {
			ops = append(ops, AddPrimaryKey{
				Table:   dt.Name,
				Name:    dt.PrimaryKey.Name,
				Columns: dt.PrimaryKey.Columns,
			})
		}
	}

	// Indexes: add new and readd-after-drop.
	for _, dt := range desired.Tables {
		ct, exists := currentByName[dt.Name]
		for _, idx := range dt.Indexes {
			needAdd := !exists
			if exists {
				cidx := ct.FindIndex(idx.Name)
				if cidx == nil || !indexEqual(*cidx, idx) {
					needAdd = true
				}
			}
			if needAdd {
				ops = append(ops, CreateIndex{Table: dt.Name, Index: idx})
			}
		}
	}

	// FKs last among additions — both endpoint tables must exist
	// (CREATE TABLE phase) and their referenced columns must be
	// final (column adds + alters phases).
	for _, dt := range desired.Tables {
		ct, exists := currentByName[dt.Name]
		for _, fk := range dt.ForeignKeys {
			needAdd := !exists
			if exists {
				cfk := ct.FindForeignKey(fk.Name)
				if cfk == nil || !fkEqual(*cfk, fk) {
					needAdd = true
				}
			}
			if needAdd {
				ops = append(ops, AddForeignKey{Table: dt.Name, FK: fk})
			}
		}
	}

	// Checks.
	for _, dt := range desired.Tables {
		ct, exists := currentByName[dt.Name]
		for _, ck := range dt.Checks {
			needAdd := !exists
			if exists {
				cck := ct.FindCheck(ck.Name)
				if cck == nil || !checkEqual(*cck, ck) {
					needAdd = true
				}
			}
			if needAdd {
				ops = append(ops, AddCheck{Table: dt.Name, Check: ck})
			}
		}
	}

	return ops
}

// tableMap indexes a schema's tables by name. Used by Diff to look up
// the counterpart of a current/desired table.
func tableMap(s Schema) map[string]Table {
	m := make(map[string]Table, len(s.Tables))
	for _, t := range s.Tables {
		m[t.Name] = t
	}
	return m
}

// ---------------- Equality helpers ----------------
//
// Two structures are equal for Diff purposes when they would round-
// trip through introspection byte-equal. Names alone are not enough:
// an index renamed by hand has the same name but possibly a
// different definition; an FK with the same name but new actions is
// a different constraint. These helpers compare *shape*, not
// identity.

func pkEqual(a, b PrimaryKey) bool {
	if len(a.Columns) != len(b.Columns) {
		return false
	}
	for i := range a.Columns {
		if a.Columns[i] != b.Columns[i] {
			return false
		}
	}
	return true
}

func indexEqual(a, b Index) bool {
	if a.Method != b.Method || a.Unique != b.Unique || a.Where != b.Where {
		return false
	}
	if len(a.Columns) != len(b.Columns) {
		return false
	}
	for i := range a.Columns {
		if a.Columns[i] != b.Columns[i] {
			return false
		}
	}
	// Opclasses: equal-or-empty semantics. If both are empty, equal.
	// If one is empty and the other lists defaults, equal. Otherwise,
	// per-position comparison.
	if !opclassesEqual(a.Opclasses, b.Opclasses, len(a.Columns)) {
		return false
	}
	return true
}

// opclassesEqual compares two opclass slices. Each slice is treated
// as padded to length n with the empty string (which means "default
// opclass for the column type"). So nil ≡ ["", "", ...] and
// ["vector_cosine_ops"] ≡ ["vector_cosine_ops"].
func opclassesEqual(a, b []string, n int) bool {
	get := func(s []string, i int) string {
		if i < len(s) {
			return s[i]
		}
		return ""
	}
	for i := 0; i < n; i++ {
		if get(a, i) != get(b, i) {
			return false
		}
	}
	return true
}

func fkEqual(a, b ForeignKey) bool {
	if a.RefTable != b.RefTable {
		return false
	}
	if !stringsEqual(a.Columns, b.Columns) || !stringsEqual(a.RefColumns, b.RefColumns) {
		return false
	}
	// "" defaults to "NO ACTION" — accept either spelling.
	if normAction(a.OnDelete) != normAction(b.OnDelete) {
		return false
	}
	if normAction(a.OnUpdate) != normAction(b.OnUpdate) {
		return false
	}
	return true
}

func normAction(s string) string {
	if s == "" {
		return "NO ACTION"
	}
	return s
}

func checkEqual(a, b Check) bool {
	// Compare canonical forms, not raw text. PG rewrites a check on
	// store (`x IN (a,b)` → `x = ANY (ARRAY[...])`, adds casts, reflows
	// whitespace); introspect.go's normaliseExpr undoes the structural
	// part, but the result still differs cosmetically from the raw
	// `check(...)` text the DSL author wrote — `IN` vs `in`, `', '` vs
	// `','`. Without canonicalising both sides, an explicit check like
	// `effect in ('allow','deny')` reads as changed on every apply, and
	// the strict-destructive policy refuses the phantom DropCheck —
	// which is exactly what blocks unattended `codegen-migrate apply`.
	return canonCheck(a.Expr) == canonCheck(b.Expr)
}

// canonCheck reduces a check expression to a comparison-only canonical
// form: lower-cased, whitespace collapsed, and spaces stripped from
// around the structural punctuation `(`, `)`, `,`. It is applied to
// both operands of checkEqual, so it can only ever mask a *cosmetic*
// difference — keyword case, list spacing — never a changed predicate
// (`price > 0` vs `price >= 0` still differ). The one accepted blind
// spot is string-literal case (`'Allow'` == `'allow'`); recreating a
// constraint that differs only in literal case isn't worth a
// destructive op, and the schema has no such constraint.
//
// The parentheses PG adds around the operands of AND, OR and NOT are
// dropped too (see stripBooleanOperandParensPrec): `(a IS NOT NULL) OR
// (b IS NOT NULL)` reads back for a DSL `a is not null or b is not
// null`. Precedence is honoured — AND binds tighter than OR — so the
// parens of `(a or b) and c` stay different from `a or b and c`, while
// the redundant `(b and c)` in `a or (b and c)` goes and compares equal
// to `a or b and c`.
func canonCheck(expr string) string {
	s := strings.ToLower(expr)
	s = strings.Join(strings.Fields(s), " ")
	for {
		next := stripWholeExprParen(s)
		next = stripBooleanOperandParensPrec(next)
		next = strings.Join(strings.Fields(next), " ")
		if next == s {
			break
		}
		s = next
	}
	for _, p := range []string{", ", " ,", "( ", " (", ") ", " )"} {
		s = strings.ReplaceAll(s, p, strings.TrimSpace(p))
	}
	return s
}

// stripBooleanOperandParens removes, until nothing changes, every
// parenthesis pair that wraps one operand of a boolean operator holding
// no boolean operator of its own. A pair goes only when all hold:
//
//   - it groups, not calls or lists: before its `(` stands the start of
//     the expression, another `(`, or a whole word `and`, `or`, `not`;
//   - after its `)` stands the end, another `)`, or a whole word `and`,
//     `or`;
//   - its content has no `and` or `or` at its own top level.
//
// A quoted literal ('...', with a doubled quote as an escaped one) is text: its
// parentheses and words are never structure. The input is lower-cased;
// a removed parenthesis becomes a space.
func stripBooleanOperandParens(s string) string {
	for {
		next := stripOneBooleanOperandParen(s)
		if next == s {
			return s
		}
		s = next
	}
}

// stripOneBooleanOperandParen removes the first pair
// stripBooleanOperandParens would, or returns s unchanged.
func stripOneBooleanOperandParen(s string) string {
	for open := 0; open < len(s); open++ {
		if s[open] == '\'' {
			open = skipCheckLiteral(s, open) - 1
			continue
		}
		if s[open] != '(' {
			continue
		}
		closeAt, ok := matchCheckParen(s, open)
		if !ok {
			return s
		}
		if groupOpensAfter(s[:open]) && groupClosesBefore(s[closeAt+1:]) &&
			!hasTopLevelAndOr(s[open+1:closeAt]) {
			return s[:open] + " " + s[open+1:closeAt] + " " + s[closeAt+1:]
		}
	}
	return s
}

// stripOneBooleanOperandParenPrec is stripOneBooleanOperandParen made
// precedence-aware: AND binds tighter than OR, so a pair whose content
// mixes AND and OR goes only when it is an OR group inside an AND
// (both neighbours are the start or end of a group, or `or`), while an
// AND-only group goes everywhere except right after `not` (where its
// parens bind the NOT to the whole group, not to the first operand). A
// pair whose content has no boolean operator goes, as before.
func stripOneBooleanOperandParenPrec(s string) string {
	for open := 0; open < len(s); open++ {
		if s[open] == '\'' {
			open = skipCheckLiteral(s, open) - 1
			continue
		}
		if s[open] != '(' {
			continue
		}
		closeAt, ok := matchCheckParen(s, open)
		if !ok {
			return s
		}
		if !groupOpensAfter(s[:open]) || !groupClosesBefore(s[closeAt+1:]) {
			continue
		}
		inner := s[open+1 : closeAt]
		before := s[:open]
		after := s[closeAt+1:]
		if !hasTopLevelAndOr(inner) {
			return s[:open] + " " + inner + " " + s[closeAt+1:]
		}
		if hasTopLevelOr(inner) {
			if beforeIsOrOrStart(before) && afterIsOrOrEnd(after) {
				return s[:open] + " " + inner + " " + s[closeAt+1:]
			}
			continue
		}
		if beforeEndsWithNot(before) {
			continue
		}
		return s[:open] + " " + inner + " " + s[closeAt+1:]
	}
	return s
}

// stripBooleanOperandParensPrec is stripBooleanOperandParens with
// stripOneBooleanOperandParenPrec in its place.
func stripBooleanOperandParensPrec(s string) string {
	for {
		next := stripOneBooleanOperandParenPrec(s)
		if next == s {
			return s
		}
		s = next
	}
}

// skipCheckLiteral returns the index just past the quoted literal that
// opens at s[i], treating a doubled quote inside it as an escaped one.
func skipCheckLiteral(s string, i int) int {
	for j := i + 1; j < len(s); j++ {
		if s[j] == '\'' {
			if j+1 < len(s) && s[j+1] == '\'' {
				j++
				continue
			}
			return j + 1
		}
	}
	return len(s)
}

// matchCheckParen returns the index of the `)` closing the `(` at
// s[open], skipping quoted literals.
func matchCheckParen(s string, open int) (int, bool) {
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '\'':
			i = skipCheckLiteral(s, i) - 1
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i, true
			}
		}
	}
	return 0, false
}

// hasTopLevelOr reports whether s holds a whole word `or` outside any
// nested parenthesis or quoted literal.
func hasTopLevelOr(s string) bool {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\'':
			i = skipCheckLiteral(s, i) - 1
		case c == '(':
			depth++
		case c == ')':
			depth--
		case depth == 0 && (i == 0 || !isCheckIdentByte(s[i-1])):
			if wordAt(s, i, "or") {
				return true
			}
		}
	}
	return false
}

// hasTopLevelAnd reports whether s holds a whole word `and` outside any
// nested parenthesis or quoted literal.
func hasTopLevelAnd(s string) bool {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\'':
			i = skipCheckLiteral(s, i) - 1
		case c == '(':
			depth++
		case c == ')':
			depth--
		case depth == 0 && (i == 0 || !isCheckIdentByte(s[i-1])):
			if wordAt(s, i, "and") {
				return true
			}
		}
	}
	return false
}

// beforeIsOrOrStart reports whether the text before a `(` makes it the
// start of an OR group: nothing, another `(`, or a whole word `or`.
func beforeIsOrOrStart(before string) bool {
	before = strings.TrimRight(before, " ")
	if before == "" || strings.HasSuffix(before, "(") {
		return true
	}
	at := len(before) - len("or")
	return strings.HasSuffix(before, "or") &&
		(at == 0 || !isCheckIdentByte(before[at-1]))
}

// afterIsOrOrEnd reports whether the text after a `)` ends an OR group:
// nothing, another `)`, or a whole word `or`.
func afterIsOrOrEnd(after string) bool {
	after = strings.TrimLeft(after, " ")
	if after == "" || after[0] == ')' {
		return true
	}
	return wordAt(after, 0, "or")
}

// beforeEndsWithNot reports whether the text before a `(` ends with the
// whole word `not`.
func beforeEndsWithNot(before string) bool {
	before = strings.TrimRight(before, " ")
	at := len(before) - len("not")
	return strings.HasSuffix(before, "not") &&
		(at == 0 || !isCheckIdentByte(before[at-1]))
}

// stripWholeExprParen drops a parenthesis pair that wraps the whole
// expression (always redundant), or returns the input unchanged.
func stripWholeExprParen(t string) string {
	t = strings.TrimSpace(t)
	if len(t) < 2 || t[0] != '(' {
		return t
	}
	end, ok := matchCheckParen(t, 0)
	if !ok || end != len(t)-1 {
		return t
	}
	return " " + t[1:len(t)-1] + " "
}

// hasTopLevelAndOr reports whether s holds a whole word `and` or `or`
// outside any nested parenthesis or quoted literal.
func hasTopLevelAndOr(s string) bool {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\'':
			i = skipCheckLiteral(s, i) - 1
		case c == '(':
			depth++
		case c == ')':
			depth--
		case depth == 0 && (i == 0 || !isCheckIdentByte(s[i-1])):
			if wordAt(s, i, "and") || wordAt(s, i, "or") {
				return true
			}
		}
	}
	return false
}

// groupOpensAfter reports whether the text before a `(` makes it a
// grouping pair: nothing, another `(`, or a whole word and/or/not.
func groupOpensAfter(before string) bool {
	before = strings.TrimRight(before, " ")
	if before == "" || strings.HasSuffix(before, "(") {
		return true
	}
	for _, w := range []string{"and", "or", "not"} {
		if strings.HasSuffix(before, w) {
			at := len(before) - len(w)
			if at == 0 || !isCheckIdentByte(before[at-1]) {
				return true
			}
		}
	}
	return false
}

// groupClosesBefore reports whether the text after a `)` ends an
// operand of a boolean operator: nothing, another `)`, or a whole word
// and/or.
func groupClosesBefore(after string) bool {
	after = strings.TrimLeft(after, " ")
	if after == "" || after[0] == ')' {
		return true
	}
	return wordAt(after, 0, "and") || wordAt(after, 0, "or")
}

// wordAt reports whether w stands at s[i] and is not the start of a
// longer identifier. The caller checks the byte before i.
func wordAt(s string, i int, w string) bool {
	if !strings.HasPrefix(s[i:], w) {
		return false
	}
	end := i + len(w)
	return end == len(s) || !isCheckIdentByte(s[end])
}

func isCheckIdentByte(c byte) bool {
	return c == '_' || c == '"' || c == '.' || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

func stringsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// sortStringSlice returns a sorted copy. Used by tests that compare
// op output sets without caring about emission order.
func sortStringSlice(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	sort.Strings(out)
	return out
}
