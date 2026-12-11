package parser

import (
	"strings"
	"testing"
)

func TestParse_InverseAccepted(t *testing.T) {
	src := `table Plans {
  id uuid pk
}
table Users {
  id uuid pk
  plan_id uuid ? ->Plans.id inverse(users)
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	f := s.Tables["Users"].FieldsByName["plan_id"]
	if f.Inverse != "users" {
		t.Fatalf("Inverse = %q, want users", f.Inverse)
	}
}

func TestParse_InverseRefusals(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			"no foreign key",
			"table T {\n  id uuid pk\n  x text inverse(things)\n}\n",
			"not a foreign key",
		},
		{
			"hidden column",
			"table Plans {\n  id uuid pk\n}\ntable Users {\n  id uuid pk\n  plan_id uuid ? hidden ->Plans.id inverse(users)\n}\n",
			"hidden",
		},
		{
			"not lower camel upper",
			"table Plans {\n  id uuid pk\n}\ntable Users {\n  id uuid pk\n  plan_id uuid ? ->Plans.id inverse(Users)\n}\n",
			"lower-camel",
		},
		{
			"not lower camel underscore",
			"table Plans {\n  id uuid pk\n}\ntable Users {\n  id uuid pk\n  plan_id uuid ? ->Plans.id inverse(my_users)\n}\n",
			"lower-camel",
		},
		{
			"not lower camel empty",
			"table Plans {\n  id uuid pk\n}\ntable Users {\n  id uuid pk\n  plan_id uuid ? ->Plans.id inverse()\n}\n",
			"requires a name",
		},
		{
			"collides with column",
			"table Plans {\n  id uuid pk\n  users text\n}\ntable Members {\n  id uuid pk\n  plan_id uuid ? ->Plans.id inverse(users)\n}\n",
			"collides",
		},
		{
			"collides with forward relation",
			"table Groups {\n  id uuid pk\n}\ntable Plans {\n  id uuid pk\n  group_id uuid ? ->Groups.id\n}\ntable Members {\n  id uuid pk\n  plan_id uuid ? ->Plans.id inverse(group)\n}\n",
			"collides",
		},
		{
			"duplicate inverse same target",
			"table Plans {\n  id uuid pk\n}\ntable A {\n  id uuid pk\n  plan_id uuid ? ->Plans.id inverse(members)\n}\ntable B {\n  id uuid pk\n  plan_id uuid ? ->Plans.id inverse(members)\n}\n",
			"collides",
		},
		{
			"duplicate inverse same table",
			"table Plans {\n  id uuid pk\n}\ntable Users {\n  id uuid pk\n  a_id uuid ? ->Plans.id inverse(members)\n  b_id uuid ? ->Plans.id inverse(members)\n}\n",
			"collides",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse("t.dsl", []byte(tc.src))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
			if !strings.Contains(err.Error(), "t.dsl:") {
				t.Fatalf("err = %v, want file:line prefix", err)
			}
		})
	}
}
