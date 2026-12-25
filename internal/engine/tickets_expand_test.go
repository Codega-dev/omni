package engine

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/permissions"
)

// shippedSchemaWith is the repository's own schema with extra blocks, as an
// applied plugin fragment adds them.
func shippedSchemaWith(t *testing.T, extra string) ir.Schema {
	t.Helper()
	files, err := filepath.Glob("../../schema/*.dsl")
	if err != nil || len(files) == 0 {
		t.Fatalf("no shipped schema: %v", err)
	}
	var dsl strings.Builder
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		dsl.Write(raw)
		dsl.WriteString("\n")
	}
	return parseSchema(t, dsl.String()+extra)
}

// fill sets v to a value that is not zero, whatever its type.
func fill(t *testing.T, v reflect.Value) {
	t.Helper()
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(7)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(t, v.Index(0))
	case reflect.Map:
		k, e := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fill(t, k)
		fill(t, e)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(k, e)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(t, v.Elem())
	case reflect.Struct:
		for i := range v.NumField() {
			fill(t, v.Field(i))
		}
	default:
		t.Fatalf("ir.Schema has a %s: teach this test to fill it", v.Type())
	}
}

// TestExpandTicketKinds_ChangesOnlyTables: every field of ir.Schema but Tables
// comes through, those added after this test was written included.
func TestExpandTicketKinds_ChangesOnlyTables(t *testing.T) {
	s := shippedSchemaWith(t, "")
	v := reflect.ValueOf(&s).Elem()
	for i := range v.NumField() {
		if v.Type().Field(i).Name != "Tables" {
			fill(t, v.Field(i))
		}
	}
	tables := make(map[string]ir.TableDef, len(s.Tables))
	for name, def := range s.Tables {
		tables[name] = def
	}

	out, kinds, err := ExpandTicketKinds(s)
	if err != nil || len(kinds) == 0 {
		t.Fatalf("%d kinds, %v", len(kinds), err)
	}
	got := reflect.ValueOf(out)
	for i := range v.NumField() {
		name := v.Type().Field(i).Name
		if same := reflect.DeepEqual(got.Field(i).Interface(), v.Field(i).Interface()); same == (name == "Tables") {
			t.Errorf("%s: same as before is %v", name, same)
		}
	}
	if !reflect.DeepEqual(s.Tables, tables) {
		t.Error("the caller's tables changed")
	}
}

// TestChannel_BesideTicketKinds: the shipped schema has ticket kinds, and a
// channel declared with it works for whoever is granted it and nobody else.
func TestChannel_BesideTicketKinds(t *testing.T) {
	const (
		send   = `mutation { publish(type: "news.today", payload: {x: 1}) }`
		listen = `subscription { events(types: ["news.today"]) { eventType } }`
	)
	eng := allowRules(func(q permissions.Query) bool { return q.UserID == "u-a" && q.ResourceType == "channel:news.*" })
	f := newChannelFixtureOf(t, shippedSchemaWith(t, "\nchannel news.* {\n  access granted\n}\n"), eng, nil)

	if msg := f.publish(t, userCtx("u-b"), send); !strings.Contains(msg, "not authorized to write channel:news.*") {
		t.Errorf("publish without a grant: %q", msg)
	}
	if msg := firstError(t, f.subscribe(userCtx("u-b"), listen)); !strings.Contains(msg, "not authorized to subscribe channel:news.*") {
		t.Errorf("subscribe without a grant: %q", msg)
	}
	out := f.subscribe(userCtx("u-a"), listen)
	waitSubscribers(t, f.hub, 1)
	if msg := f.publish(t, userCtx("u-a"), send); msg != "" {
		t.Fatalf("publish with a grant: %s", msg)
	}
	if ev := expectEvent(t, out, "events"); ev["eventType"] != "news.today" {
		t.Errorf("delivered %v", ev)
	}
}
