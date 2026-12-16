package main

import (
	"bytes"
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestClassifyCLI(t *testing.T) {
	cases := []struct {
		args []string
		want cliKind
	}{
		// omni.service runs the bare binary: it must keep serving.
		{nil, cliServe},
		{[]string{}, cliServe},
		// Every flag form a launcher or operator passes keeps serving.
		{[]string{"--allow-destructive"}, cliServe},
		{[]string{"--dev-supervise", "--dev-port=8081", "--dev-schema-dir=/x"}, cliServe},
		{[]string{"--dev-plugins=a,b", "--allow-destructive"}, cliServe},
		{[]string{"--some-future-flag"}, cliServe},
		// Subcommands.
		{[]string{"deploy", "omni-test.codega.io"}, cliCommand},
		{[]string{"provision"}, cliCommand},
		{[]string{"admin", "grant", "--email", "a@b.c"}, cliCommand},
		{[]string{"dev", "--all"}, cliCommand},
		// Help.
		{[]string{"help"}, cliHelp},
		{[]string{"--help"}, cliHelp},
		{[]string{"-h"}, cliHelp},
		// A typo must not start a server.
		{[]string{"deploi"}, cliUnknown},
		{[]string{"serve"}, cliUnknown},
		{[]string{"Deploy"}, cliUnknown},
		{[]string{"x", "--allow-destructive"}, cliUnknown},
	}
	for _, c := range cases {
		if got := classifyCLI(c.args); got != c.want {
			t.Errorf("classifyCLI(%v) = %d, want %d", c.args, got, c.want)
		}
	}
}

// The existing flag parsers still read what a launcher passes.
func TestLauncherFlagsStillParse(t *testing.T) {
	args := []string{"--dev-supervise", "--dev-port=8123", "--dev-plugins=git,wiki", "--allow-destructive"}
	if classifyCLI(args) != cliServe {
		t.Fatal("launcher arguments no longer mean serve")
	}
	l := parseDevLaunch(args)
	if !l.Supervise || l.Port != "8123" || len(l.Plugins) != 2 {
		t.Errorf("parseDevLaunch = %+v", l)
	}
	if !extractAllowDestructive(args) {
		t.Error("--allow-destructive lost")
	}
	child := devLaunch{Supervise: true, Port: "9", Plugins: []string{"git"}}
	if classifyCLI(child.args()) != cliServe {
		t.Errorf("a dev child's own flags %v no longer mean serve", child.args())
	}
}

func TestPrintUsageListsEveryCommand(t *testing.T) {
	var b bytes.Buffer
	printUsage(&b)
	for _, c := range commands {
		if !strings.Contains(b.String(), c.name) {
			t.Errorf("usage lacks %s", c.name)
		}
	}
	if !strings.Contains(b.String(), "omni deploy") && !strings.Contains(b.String(), "deploy ") {
		t.Error("usage lacks deploy")
	}
}

// The command table and main's dispatch are the same set: a subcommand added
// to one and not the other fails here instead of starting a server (or being
// refused as unknown) in production.
func TestCommandTableMatchesDispatch(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`os\.Args\[1\] == "([a-z][a-z-]*)"`)
	dispatched := map[string]bool{"help": true} // help is answered before the dispatch
	for _, m := range re.FindAllStringSubmatch(string(src), -1) {
		dispatched[m[1]] = true
	}
	listed := map[string]bool{}
	for _, c := range commands {
		listed[c.name] = true
		if !dispatched[c.name] {
			t.Errorf("%q is listed but main.go does not dispatch it", c.name)
		}
	}
	for name := range dispatched {
		if !listed[name] {
			t.Errorf("main.go dispatches %q but it is not in the command table", name)
		}
	}
}
