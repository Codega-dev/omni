package main

import (
	"context"
	"errors"
	"testing"

	"github.com/graphql-go/graphql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

// accountsDB answers accountStateSQL from a map of permission versions, -1 for
// a disabled account.
type accountsDB map[string]int

func (d accountsDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("nothing here writes")
}

func (d accountsDB) QueryRow(_ context.Context, _ string, args ...any) pgx.Row {
	return fakeRow{scan: func(dest ...any) error {
		v, ok := d[args[0].(string)]
		if !ok {
			return pgx.ErrNoRows
		}
		*dest[0].(*int), *dest[1].(*bool) = max(v, 0), v < 0
		return nil
	}}
}

// TestCanPerform_AboutSomebody proves that only the plugin serving a handler
// learns whether another person may invoke it, that a disabled or deleted account
// may not, and that a grant taken away counts at once.
func TestCanPerform_AboutSomebody(t *testing.T) {
	granted := map[string]bool{"ana": true, "gone": true, "off": true, "notes-plugin": true}
	eng := permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		if granted[q.UserID] && q.ResourceType == "handler:notes.publish" && q.Action == "invoke" {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
		}
		return nil, nil
	})
	accounts := accountsDB{"ana": 1, "ben": 1, "off": -1}
	field := canPerformQuery(eng, nil, func(h string) string { return map[string]string{"notes.publish": "notes-plugin"}[h] }, accounts)
	ask := func(caller, resource, action, about string) (bool, error) {
		args := map[string]any{"resource": resource, "action": action}
		if about != "" {
			args["user"] = about
		}
		ctx := context.Background()
		if caller != "" {
			ctx = auth.WithUser(ctx, auth.User{ID: caller})
		}
		got, err := field.Resolve(graphql.ResolveParams{Context: ctx, Args: args})
		return got.(bool), err
	}
	const publish = "handler:notes.publish"
	for _, c := range []struct {
		caller, resource, action, about string
		want                            bool
		refused                         bool
	}{
		{"ana", publish, "invoke", "", true, false},
		{"ana", publish, "invoke", "ana", true, false},
		{"ben", publish, "invoke", "", false, false},
		{"notes-plugin", publish, "invoke", "ana", true, false},
		{"notes-plugin", publish, "invoke", "ben", false, false},
		{"notes-plugin", publish, "invoke", "off", false, false},
		{"notes-plugin", publish, "invoke", "gone", false, false},
		{"notes-plugin", "handler:mail.send", "invoke", "ana", false, true},
		{"notes-plugin", "users", "read", "ana", false, true},
		{"notes-plugin", publish, "read", "ana", false, true},
		{"ben", publish, "invoke", "ana", false, true},
		{"", publish, "invoke", "ana", false, true},
		{"", "handler:nobodys", "invoke", "ana", false, true},
	} {
		got, err := ask(c.caller, c.resource, c.action, c.about)
		if got != c.want || errors.Is(err, errNotYourHandler) != c.refused || (err != nil) != c.refused {
			t.Errorf("%q asks whether %q may %s %s: %v, %v", c.caller, c.about, c.action, c.resource, got, err)
		}
	}
	granted["ana"], accounts["ana"] = false, 2
	if got, err := ask("notes-plugin", publish, "invoke", "ana"); got || err != nil {
		t.Errorf("after the grant was taken away: %v, %v", got, err)
	}
}

// canPerform answers for a group when it is given one: a role in one group is
// none in its neighbour, and one held above reaches both.
func TestCanPerformInAGroup(t *testing.T) {
	eng := permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		at := map[string]string{"member": "system.acme.team", "lead": "system.acme"}[q.UserID]
		switch q.TargetPath {
		case "", at, at + ".team":
			return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
		}
		return nil, nil
	})
	schema, err := graphql.NewSchema(graphql.SchemaConfig{Query: graphql.NewObject(graphql.ObjectConfig{Name: "Query",
		Fields: graphql.Fields{"canPerform": canPerformQuery(eng, testScope(), func(string) string { return "docs-plugin" }, accountsDB{"member": 1, "lead": 1})}})})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(who, args string) (allowed, failed bool) {
		res := graphql.Do(graphql.Params{Schema: schema, Context: auth.WithUser(context.Background(), auth.User{ID: who, Kind: "human"}),
			RequestString: `{ canPerform(resource: "handler:docs.read", action: "invoke"` + args + `) }`})
		out, _ := res.Data.(map[string]any)
		allowed, _ = out["canPerform"].(bool)
		return allowed, len(res.Errors) > 0
	}
	for _, c := range []struct {
		who, args string
		allowed   bool
		failed    bool
	}{
		{"member", ``, true, false},
		{"member", `, groupId: "g-team"`, true, false},
		{"member", `, groupId: "g-acme"`, false, false},
		{"member", `, groupId: "g-other"`, false, false},
		{"lead", `, groupId: "g-team"`, true, false},
		{"lead", `, groupId: "g-other"`, false, false},
		{"lead", `, groupId: "g-unplaced"`, false, true},
		{"lead", `, groupId: "g-unknown"`, false, true},
		{"lead", `, groupId: ""`, false, true},
		{"docs-plugin", `, groupId: "g-team", user: "member"`, true, false},
		{"docs-plugin", `, groupId: "g-acme", user: "member"`, false, false},
		{"docs-plugin", `, groupId: "g-team", user: "gone"`, false, false},
		{"lead", `, groupId: "g-team", user: "member"`, false, true},
	} {
		if allowed, failed := ask(c.who, c.args); allowed != c.allowed || failed != c.failed {
			t.Errorf("%s%s: allowed %v, failed %v", c.who, c.args, allowed, failed)
		}
	}
}
