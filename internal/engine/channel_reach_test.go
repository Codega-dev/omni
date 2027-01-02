package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
	"example.com/omni/internal/permissions"
)

// treeScope knows where groups are, and one that has no place yet.
type treeScope map[string]string

func (s treeScope) TargetPaths(_ context.Context, table string, id any, _ map[string]any) ([]string, error) {
	if table != "groups" {
		return nil, errors.New("unexpected table " + table)
	}
	if p := s[id.(string)]; p != "" {
		return []string{p}, nil
	}
	return nil, nil
}

// heldAt answers for people who hold a grant in one place each: user, action and
// resource name the path it is held at, and it reaches what is beneath.
func heldAt(grants map[[3]string]string) *permissions.Engine {
	return permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		at, ok := grants[[3]string{q.UserID, q.Action, q.ResourceType}]
		if ok && (q.TargetPath == "" || q.TargetPath == at || strings.HasPrefix(q.TargetPath, at+".")) {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
		}
		return nil, nil
	})
}

// A grant on a scoped channel counts in the group it is held in. Somebody who is a
// member of two groups and may write in one of them could otherwise write in both,
// and hear both.
func TestChannel_ScopedGrantReachesItsGroupOnly(t *testing.T) {
	eng := heldAt(map[[3]string]string{
		{"guest", "write", "channel:ops.*"}:     "org.two",
		{"guest", "subscribe", "channel:ops.*"}: "org.two",
		{"lead", "write", "channel:ops.*"}:      "org",
		{"lead", "subscribe", "channel:ops.*"}:  "org",
	})
	scope := treeScope{"g1": "org.one", "g2": "org.two"}
	hooks := NewHooks()
	RegisterPermissionHooks(hooks, eng, newTestRecorder(&recordingAuditDB{}), scope, nil, ir.Schema{})
	hub := eventbus.NewHub()
	src := &hubPublishingSource{hub: hub}
	src.rows = map[string][]map[string]any{}
	both := []string{"g1", "g2", "nowhere"}
	schema, err := BuildGraphQLSchemaWithGroups(parseSchema(t, channelTestDSL), src, hubAdapter{hub: hub}, hooks,
		groupsByUser(map[string][]string{"guest": both, "lead": both}), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := channelFixture{schema: schema, hub: hub}
	to := func(group string) string {
		return `mutation { publish(type: "ops.alerts", groupID: "` + group + `") }`
	}

	if msg := f.publish(t, userCtx("guest"), to("g1")); !strings.Contains(msg, "not authorized to write channel:ops.*") {
		t.Errorf("a publish into a group where they only have membership: %q", msg)
	}
	if msg := f.publish(t, userCtx("lead"), to("nowhere")); !strings.Contains(msg, "not in the group tree") {
		t.Errorf("a publish into a group with no place: %q", msg)
	}

	guest := f.subscribe(userCtx("guest"), `subscription { events(types: ["ops.alerts"]) { groupID } }`)
	lead := f.subscribe(userCtx("lead"), `subscription { events(types: ["ops.alerts"]) { groupID } }`)
	waitSubscribers(t, hub, 2)
	for _, g := range []string{"g1", "g2"} {
		if msg := f.publish(t, userCtx("lead"), to(g)); msg != "" {
			t.Fatal(msg)
		}
	}
	for _, want := range []string{"g1", "g2"} {
		if ev := expectEvent(t, lead, "events"); ev["groupID"] != want {
			t.Errorf("a grant held above both hears %v, want %s", ev, want)
		}
	}
	if ev := expectEvent(t, guest, "events"); ev["groupID"] != "g2" {
		t.Errorf("they heard %v first, of a group where they may not listen", ev)
	}
}

func TestAllowedInGroup(t *testing.T) {
	eng := heldAt(map[[3]string]string{{"u", "invoke", "handler:docs.read"}: "org.one"})
	scope := treeScope{"g1": "org.one", "g1a": "org.one.a", "g2": "org.two", "g0": "org"}
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u", Kind: "human"})
	for group, want := range map[string]bool{"g1": true, "g1a": true, "g2": false, "g0": false} {
		if ok, err := AllowedInGroup(ctx, eng, scope, "invoke", "handler:docs.read", group); err != nil || ok != want {
			t.Errorf("%s: %v, %v", group, ok, err)
		}
	}
	for _, group := range []string{"nowhere", ""} {
		if ok, err := AllowedInGroup(ctx, eng, scope, "invoke", "handler:docs.read", group); ok || err == nil {
			t.Errorf("group %q: %v, %v, want a refusal", group, ok, err)
		}
	}
}
