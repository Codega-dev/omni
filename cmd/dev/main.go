// Command dev orchestrates the codegen development loop. From the
// codegen module root:
//
//	go run ./cmd/dev up        # docker compose up (postgres + server)
//	go run ./cmd/dev down      # docker compose down
//	go run ./cmd/dev apply     # regenerate code + migrate + record schema version
//	go run ./cmd/dev all       # up + apply
//
// The heavy lifting lives in devops.Apply — this CLI is a thin wrapper.
// cmd/server's /admin/apply handler calls the same Apply function, so
// dev and ui paths share their code.
package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"

	"example.com/omni/devops"
)

const composeFile = "ops/docker-compose.yml"

func main() {
	if len(os.Args) < 2 {
		usage(os.Stderr)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "up":
		err = run("docker", "compose", "-f", composeFile, "up", "-d", "--wait")
	case "down":
		err = run("docker", "compose", "-f", composeFile, "down", "-v")
	case "apply":
		err = apply()
	case "all":
		err = chain(func() error { return run("docker", "compose", "-f", composeFile, "up", "-d", "--wait") }, apply)
	case "build":
		err = run("go", "build", "./...")
	case "test":
		err = run("go", "test", "./...")
	case "integration":
		err = run("go", "test", "-tags", "integration", "./internal/engine/...")
	case "help", "-h", "--help":
		usage(os.Stdout)
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", os.Args[1])
		usage(os.Stderr)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "dev: %v\n", err)
		os.Exit(1)
	}
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: dev <command>")
	fmt.Fprintln(w, "commands:")
	fmt.Fprintln(w, "  up           start Postgres + server containers")
	fmt.Fprintln(w, "  down         stop containers and remove volumes")
	fmt.Fprintln(w, "  apply        regenerate code, migrate the DB, and record the schema version")
	fmt.Fprintln(w, "  all          up + apply")
	fmt.Fprintln(w, "  build        go build ./...")
	fmt.Fprintln(w, "  test         go test ./...")
	fmt.Fprintln(w, "  integration  DB-backed integration tests (containers must be up)")
}

func apply() error {
	res, err := devops.Apply(devops.Config{})
	for _, s := range res.Steps {
		fmt.Println("→", s)
	}
	return err
}

func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func chain(steps ...func() error) error {
	for _, s := range steps {
		if err := s(); err != nil {
			return err
		}
	}
	return nil
}
