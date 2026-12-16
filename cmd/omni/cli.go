package main

import (
	"fmt"
	"io"
	"strings"
)

// command is one `omni <name>` subcommand, as `omni help` lists it.
type command struct {
	name string
	text string
}

// commands lists every subcommand main dispatches on. A test reads main.go
// and fails when this table and the dispatch drift apart.
var commands = []command{
	{"deploy", "turn this box into a running server for a domain (as root)"},
	{"provision", "bring the appliance up: secrets, Postgres, TLS, restore, server, plugins (as root)"},
	{"converge-plugins", "start enabled plugins and stop disabled ones (as root)"},
	{"bootstrap", "seed the database"},
	{"apikey", "issue an API key"},
	{"enroll-token", "issue a plugin enrolment token"},
	{"signup-rule", "manage who may create an account on first sign-in (add | list | rm)"},
	{"admin", "name an operator (admin grant --email <address>)"},
	{"scim-token", "issue a SCIM token"},
	{"service-account", "manage service accounts"},
	{"group-mapping", "manage identity-provider group mappings"},
	{"migrate-tickets", "one-off ticket migration"},
	{"migrate-bug-columns", "one-off bug column migration"},
	{"migrate-ticket-owner", "one-off ticket owner migration"},
	{"dev", "run a development server with its plugins"},
	{"project-server", "run or register a project server"},
	{"app", "publish a built web app to the server (app publish)"},
	{"help", "show this list"},
}

type cliKind int

const (
	cliServe   cliKind = iota // no subcommand: run the server
	cliCommand                // a known subcommand: main dispatches it
	cliHelp                   // help, --help or -h
	cliUnknown                // a word that is no subcommand
)

// classifyCLI decides what the arguments ask for. Only the first argument
// names a subcommand. Anything that starts with "-" (--allow-destructive,
// the --dev-* flags a launcher passes) and no argument at all mean "serve",
// as they always have; any other first word that is no subcommand is a typo
// and must not start a server against whatever database is configured.
func classifyCLI(args []string) cliKind {
	if len(args) == 0 {
		return cliServe
	}
	switch first := args[0]; {
	case first == "help" || first == "--help" || first == "-h":
		return cliHelp
	case strings.HasPrefix(first, "-"):
		return cliServe
	default:
		for _, c := range commands {
			if c.name == first {
				return cliCommand
			}
		}
		return cliUnknown
	}
}

// printUsage writes the command list.
func printUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: omni [command]")
	fmt.Fprintln(w, "       omni            run the server (what omni.service does)")
	fmt.Fprintln(w, "\ncommands:")
	for _, c := range commands {
		fmt.Fprintf(w, "  %-22s %s\n", c.name, c.text)
	}
}
