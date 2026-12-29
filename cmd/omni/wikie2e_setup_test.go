//go:build e2e

package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// What an operator does to go from an empty database to a wiki people use.
// Everything goes through omni's commands and its HTTP API, in the order
// written, and is logged: `go test -v` prints the deployment note.

// operated is an install with its operator and its people.
type operated struct {
	*install
	op    *person
	group string            // the id of the group the wiki is enabled for
	roles map[string]string // its wiki roles, by name
	steps int
}

func (o *operated) step(format string, args ...any) {
	o.t.Helper()
	o.steps++
	o.t.Logf("operator step %d: %s", o.steps, fmt.Sprintf(format, args...))
}

const opEmail = "op@example.test"

// operate starts in's processes and brings them to the point where the wiki
// answers and people can be let in.
func operate(t *testing.T, in *install) *operated {
	t.Helper()
	o := &operated{install: in}
	o.step("install the packages (their plugins.d drop-ins approve auth, git and wiki), write their ini files, start omni, then the plugins")
	in.startServer()
	for _, p := range []string{"auth", "git", "wiki"} {
		in.start(p)
	}
	o.step("omni admin grant --email %s", opEmail)
	in.omni("admin", "grant", "--email", opEmail)
	o.op = in.newPerson(opEmail)
	in.eventually("the sign-in connection", 20*time.Second, func() error {
		_, err := o.op.browse(in.base + "/auth/" + idpName + "/login?redirect=" + clientAddress)
		if err != nil && strings.Contains(err.Error(), "answered 404") {
			return err
		}
		return nil
	})
	if err := o.op.signIn("apikey"); err != nil {
		t.Logf("the operator cannot sign in yet: %v", err)
		o.firstApprover()
		if err := o.op.signIn("apikey"); err != nil {
			t.Fatalf("the operator's sign-in: %v", err)
		}
		o.step("%s signs in with the browser, and disables the two accounts made for the setup", opEmail)
		var out struct{ Users []struct{ ID string } }
		o.graph(`{ users(filter: {email: {_in: ["first@example.test", "setup@localhost"]}}) { id } }`, nil, &out)
		for _, u := range out.Users {
			o.graph(`mutation($id: ID!) { updateUsers(id: $id, input: {disabled: true}) { id } }`, map[string]any{"id": u.ID}, nil)
		}
		if len(out.Users) != 2 {
			t.Fatalf("setup accounts: %+v", out)
		}
	}
	o.approve(o.op, "git")
	o.approve(o.op, "wiki")
	in.eventually("the wiki loads its pages", 90*time.Second, func() error { return o.op.call("wiki.tree", nil, nil) })
	return o
}

// firstApprover makes the auth plugin able to sign anybody in. It needs its
// access request approved for that, which takes a signed-in person, and there is
// none: so the host makes one.
func (o *operated) firstApprover() {
	o.t.Helper()
	o.step("KEY=$(omni service-account --email setup@localhost --group system --role system_admin)")
	setup := &person{in: o.install, email: "setup@localhost",
		key: lastLine(o.omni("service-account", "--email", "setup@localhost", "--group", "system", "--role", "system_admin"))}
	o.step(`with KEY: mutation { createUsers(input: {email: "first@example.test"}) { id } }; it may not approve requests itself`)
	if err := setup.query(`mutation { createUsers(input: {email: "first@example.test"}) { id } }`, nil, nil); err != nil {
		o.t.Fatal(err)
	}
	o.step("omni admin grant --email first@example.test; KEY=$(omni apikey --email first@example.test)")
	o.omni("admin", "grant", "--email", "first@example.test")
	first := &person{in: o.install, email: "first@example.test", key: lastLine(o.omni("apikey", "--email", "first@example.test"))}

	id, role := o.request(setup, "auth")
	if err := setup.post("/accessrequests/approve", map[string]any{"id": id, "mode": "extend_role", "role_id": role}, nil, nil); codeOf(err) != "403" {
		o.t.Errorf("a service account approving a request: %v, want 403", err)
	}
	o.approve(first, "auth")
}

func (o *operated) graph(doc string, vars map[string]any, out any) {
	o.t.Helper()
	if err := o.op.query(doc, vars, out); err != nil {
		o.t.Fatalf("%s: %v", doc, err)
	}
}

// pluginRow is what the plugins page shows of a plugin.
type e2ePlugin struct {
	ID, Name, Status, Approved, ProposedSchema string
	Connected                                  bool
	Handlers                                   []string
}

func (o *operated) plugin(as *person, name string) e2ePlugin {
	o.t.Helper()
	var out struct{ Plugins []e2ePlugin }
	if err := as.query(`query($n: String!) { plugins(filter: {name: {_eq: $n}}) { id name status approved proposedSchema connected handlers } }`, map[string]any{"n": name}, &out); err != nil {
		o.t.Fatal(err)
	}
	if len(out.Plugins) != 1 {
		o.t.Fatalf("plugin %s: %+v", name, out.Plugins)
	}
	return out.Plugins[0]
}

// request finds the open access request the server filed for a plugin, and the
// role it is approved onto; "" when there is none.
func (o *operated) request(as *person, plugin string) (id, role string) {
	o.t.Helper()
	var out struct {
		AccessRequests []struct {
			ID, Title string
			State     struct{ Name string }
		}
		GroupRoles []struct{ ID, Name string }
	}
	if err := as.query(`{ accessRequests { id title state { name } } groupRoles { id name } }`, nil, &out); err != nil {
		o.t.Fatal(err)
	}
	for _, r := range out.AccessRequests {
		if r.State.Name == "requested" && strings.Contains(r.Title, " "+plugin+" ") {
			id = r.ID
		}
	}
	for _, r := range out.GroupRoles {
		if r.Name == "plugin:"+plugin {
			role = r.ID
		}
	}
	return id, role
}

// approve applies a plugin's fragment and approves its request, as an operator
// does from the plugins page, and waits for it to be ready.
func (o *operated) approve(as *person, plugin string) {
	o.t.Helper()
	o.applyFragment(as, plugin)
	o.approveRequest(as, plugin)
}

// approveRequest is approve for a plugin without tables, or whose fragment is applied.
func (o *operated) approveRequest(as *person, plugin string) {
	o.t.Helper()
	id, role := o.request(as, plugin)
	if id == "" {
		o.t.Fatalf("no access request for %s", plugin)
	}
	o.step(`POST /accessrequests/approve {"id": <the request "Plugin %s needs permissions">, "mode": "extend_role", "role_id": <role plugin:%s>}`, plugin, plugin)
	if err := as.post("/accessrequests/approve", map[string]any{"id": id, "mode": "extend_role", "role_id": role}, nil, nil); err != nil {
		o.t.Fatalf("approve %s: %v", plugin, err)
	}
	if id, _ := o.request(as, plugin); id != "" {
		o.t.Errorf("%s still has an open request", plugin)
	}
}

func (o *operated) applyFragment(as *person, plugin string) {
	o.t.Helper()
	var row e2ePlugin
	o.eventually(plugin+" announces itself", 20*time.Second, func() error {
		if row = o.plugin(as, plugin); !row.Connected || row.ProposedSchema == "" {
			return errors.New("not yet")
		}
		return nil
	})
	if row.Status != "needs-schema" {
		o.t.Errorf("%s is %q before its fragment is applied", plugin, row.Status)
	}
	o.step(`POST /schema/apply {"fragment": "%s", "dsl": <proposed_schema of its plugins row>}`, plugin)
	var out struct {
		Reloaded       bool
		ReloadRequired bool
		ReloadError    string
	}
	if err := as.post("/schema/apply", map[string]any{"fragment": plugin, "dsl": row.ProposedSchema}, nil, &out); err != nil {
		o.t.Fatalf("apply %s: %v", plugin, err)
	}
	if !out.Reloaded || out.ReloadRequired || out.ReloadError != "" {
		o.t.Errorf("apply %s: %+v", plugin, out)
	}
	if s := o.plugin(as, plugin).Status; s == "needs-schema" {
		o.t.Errorf("%s still needs its schema", plugin)
	}
}

// enable turns the wiki on for o.group, or syncs its roles to what the plugin
// announces now.
func (o *operated) enable() {
	o.t.Helper()
	o.enableWith("wiki_drafter", "wiki_editor", "wiki_publisher", "wiki_reader", "wiki_viewer")
}

// enableWith enables a wiki plugin that brings these roles, in the order of their names.
func (o *operated) enableWith(roles ...string) {
	o.t.Helper()
	o.step(`POST /plugins/enable {"id": <plugin wiki>, "group_id": <the group>}`)
	if err := o.op.post("/plugins/enable", map[string]any{"id": o.plugin(o.op, "wiki").ID, "group_id": o.group}, nil, nil); err != nil {
		o.t.Fatal(err)
	}
	var out struct{ GroupRoles []struct{ ID, Name string } }
	o.graph(`query($g: UUID!) { groupRoles(filter: {groupId: {_eq: $g}}) { id name } }`, map[string]any{"g": o.group}, &out)
	o.roles = map[string]string{}
	var names []string
	for _, r := range out.GroupRoles {
		o.roles[r.Name], names = r.ID, append(names, r.Name)
	}
	if slices.Sort(names); !slices.Equal(names, roles) {
		o.t.Fatalf("the group's roles are %v", names)
	}
}

func (o *operated) newGroup(name string) {
	o.t.Helper()
	o.step(`mutation { createGroups(input: {name: "%s", path: "%s"}) { id } }`, name, strings.ToLower(name))
	var out struct{ CreateGroups struct{ ID string } }
	o.graph(`mutation($n: String!, $p: Ltree!) { createGroups(input: {name: $n, path: $p}) { id } }`, map[string]any{"n": name, "p": strings.ToLower(name)}, &out)
	o.group = out.CreateGroups.ID
}

// invite lets email into o.group with one wiki role, and has them sign in for
// the first time, which makes their account.
func (o *operated) invite(email, role string) *person {
	o.t.Helper()
	o.step(`POST /access/add-people {"group_id": <the group>, "role_id": <%s>, "entries": ["%s"]}`, role, email)
	var out struct {
		Written bool
		Steps   []struct{ Entry, Kind string }
	}
	if err := o.op.post("/access/add-people", map[string]any{"group_id": o.group, "role_id": o.roles[role], "entries": []string{email}}, nil, &out); err != nil {
		o.t.Fatal(err)
	}
	if !out.Written || len(out.Steps) != 1 || out.Steps[0].Kind != "invite" {
		o.t.Fatalf("add-people %s: %+v", email, out)
	}
	p := o.newPerson(email)
	if err := p.signIn("apikey"); err != nil {
		o.t.Fatalf("%s signs in: %v", email, err)
	}
	return p
}
