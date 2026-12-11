package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/engine/validate"
)

// TestValidation_BlocksCreateOnRuleFailure: a DSL with validate(min=3)
// on `name` rejects an inbound payload that violates the rule.
func TestValidation_BlocksCreateOnRuleFailure(t *testing.T) {
	const dsl = `
table Persons {
  id   uuid pk
  name text validate(required, min=3)
}
`
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: map[string][]map[string]any{"Persons": {}}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}

	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `mutation { createPersons(input: { name: "ab" }) { id name } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) == 0 {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(res.Errors[0].Message, "name") {
		t.Errorf("expected error to mention 'name', got: %v", res.Errors[0].Message)
	}
	// And no row should have been inserted.
	if len(src.rows["Persons"]) != 0 {
		t.Errorf("expected zero inserts, got %d", len(src.rows["Persons"]))
	}
}

// TestValidation_PassesValidPayload: same schema, a payload that
// satisfies the rule reaches the DataSource.
func TestValidation_PassesValidPayload(t *testing.T) {
	const dsl = `
table Persons {
  id   uuid pk
  name text validate(required, min=3)
}
`
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: map[string][]map[string]any{"Persons": {}}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, _ := BuildGraphQLSchema(s, src, nil, hooks)

	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `mutation { createPersons(input: { name: "Ada" }) { name } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("unexpected errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if string(data) != `{"createPersons":{"name":"Ada"}}` {
		t.Errorf("data = %s", data)
	}
}

// TestValidation_CollectsAllFailures: when multiple rules across
// multiple fields fail, all failures surface so the UI can pin each
// to its field.
func TestValidation_CollectsAllFailures(t *testing.T) {
	const dsl = `
table Persons {
  id    uuid pk
  name  text validate(required)
  email text validate(email)
}
`
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, &stubSource{rows: map[string][]map[string]any{"Persons": {}}}, hooks)

	// Find the validation hook by reaching into the registry — exercising
	// the hook directly is more deterministic than parsing GraphQL errors.
	fns := fanFns(&hooks.mu, hooks.beforeCreate, "Persons")
	if len(fns) == 0 {
		t.Fatal("no BeforeCreate hook registered")
	}
	err = fns[0](context.Background(), s.Tables["Persons"], map[string]any{
		"name":  "",          // fails required
		"email": "not-email", // fails email
	})
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("err type = %T, want *ValidationError; err = %v", err, err)
	}
	if len(ve.Failures) != 2 {
		t.Errorf("Failures = %d, want 2: %+v", len(ve.Failures), ve.Failures)
	}
	fields := map[string]bool{}
	for _, f := range ve.Failures {
		fields[f.Field] = true
	}
	if !fields["name"] || !fields["email"] {
		t.Errorf("expected both 'name' and 'email' in failures, got %v", fields)
	}
}

// TestValidationError_Error: human-readable concatenation.
func TestValidationError_Error(t *testing.T) {
	ve := &ValidationError{Failures: []validate.Error{
		{Field: "name", Rule: "required", Message: "is required"},
		{Field: "email", Rule: "email", Message: "is not a valid email address"},
	}}
	if !strings.Contains(ve.Error(), "name") || !strings.Contains(ve.Error(), "email") {
		t.Errorf("Error() = %q", ve.Error())
	}
}
