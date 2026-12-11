package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

// fakePG is an in-memory filesystem plus a recording subprocess runner for
// the PostgreSQL half of provision. The run hook simulates initdb's side
// effect (a fresh cluster's files appear) the way the real setup binary
// leaves them: a PG_VERSION marker, a postgresql.conf without the TimescaleDB
// preload, and minimal HBA/ident files.
type fakePG struct {
	files map[string][]byte
	runs  [][]string
	psql  [][2]string // db, script
	wrote []string
}

func newFakePG() *fakePG {
	return &fakePG{files: map[string][]byte{}}
}

func (f *fakePG) deps() pgDeps {
	return pgDeps{
		exists: func(p string) bool {
			_, ok := f.files[p]
			return ok
		},
		readFile: func(p string) ([]byte, error) {
			b, ok := f.files[p]
			if !ok {
				return nil, fmt.Errorf("open %s: %w", p, os.ErrNotExist)
			}
			return append([]byte(nil), b...), nil
		},
		writeFile: func(p string, b []byte, _ os.FileMode) error {
			f.files[p] = append([]byte(nil), b...)
			f.wrote = append(f.wrote, p)
			return nil
		},
		run: func(_ context.Context, name string, args ...string) error {
			f.runs = append(f.runs, append([]string{name}, args...))
			if name == pgSetupBin {
				f.files[pgVersionFile(pgDataDir)] = []byte("18\n")
				f.files[pgConfPath()] = []byte("# fresh cluster\n")
				f.files[pgHBAPath()] = []byte("# fresh cluster\n")
				f.files[pgIdentPath()] = []byte("# fresh cluster\n")
			}
			return nil
		},
		psql: func(_ context.Context, db, script string) error {
			f.psql = append(f.psql, [2]string{db, script})
			return nil
		},
	}
}

// runArgs returns every recorded argv containing want as one entry.
func (f *fakePG) runArgs(want string) [][]string {
	var out [][]string
	for _, r := range f.runs {
		for _, a := range r {
			if a == want {
				out = append(out, r)
				break
			}
		}
	}
	return out
}

func TestEnsurePostgresWith_FreshBox(t *testing.T) {
	f := newFakePG()
	if err := ensurePostgresWith(context.Background(), f.deps()); err != nil {
		t.Fatalf("fresh box: %v", err)
	}
	if len(f.runs) == 0 {
		t.Fatal("fresh box ran nothing; want initdb first")
	}
	if got := f.runs[0]; len(got) != 2 || got[0] != pgSetupBin || got[1] != "--initdb" {
		t.Errorf("first run = %v, want [%s --initdb]", got, pgSetupBin)
	}
	// Drives the PGDG unit, never the bare distro one.
	if got := f.runArgs(pgUnit); len(got) == 0 {
		t.Errorf("no run touched unit %q; runs = %v", pgUnit, f.runs)
	}
	for _, r := range f.runs {
		for _, a := range r {
			if a == "postgresql" {
				t.Errorf("run %v names the distro unit; want %s", r, pgUnit)
			}
		}
	}
	// Edits the 18 data dir's files: preload line and peer-auth lines.
	if conf := string(f.files[pgConfPath()]); !strings.Contains(conf, "shared_preload_libraries = 'timescaledb'") {
		t.Errorf("postgresql.conf lacks the timescaledb preload:\n%s", conf)
	}
	for _, want := range []string{"omni-app", "omni-search", "omni-relay", "peer map=omni_root"} {
		if hba := string(f.files[pgHBAPath()]); !strings.Contains(hba, want) {
			t.Errorf("pg_hba.conf lacks %q:\n%s", want, hba)
		}
	}
	if len(f.runArgs("reload")) == 0 {
		t.Error("HBA was edited but the unit was never reloaded")
	}
	// Roles and extensions are ensured through the peer-superuser path.
	if len(f.psql) == 0 {
		t.Error("no role/extension SQL ran; want the idempotent ensure")
	}
}

func TestEnsurePostgresWith_InitialisedBoxLeftAlone(t *testing.T) {
	f := newFakePG()
	f.files[pgVersionFile(pgDataDir)] = []byte("18\n")
	f.files[pgConfPath()] = []byte("shared_preload_libraries = 'timescaledb'\n")
	f.files[pgHBAPath()] = []byte(strings.Join([]string{
		"local   all             postgres                                peer map=omni_root",
		"local   all             omni-app                                peer",
		"local   all             omni-search                             peer",
		"local   all             omni-relay                              peer",
		"", // trailing content
	}, "\n"))
	f.files[pgIdentPath()] = []byte("omni_root root postgres\nomni_root postgres postgres\n")

	if err := ensurePostgresWith(context.Background(), f.deps()); err != nil {
		t.Fatalf("initialised box: %v", err)
	}
	for _, r := range f.runs {
		if len(r) > 0 && r[0] == pgSetupBin {
			t.Errorf("initialised box ran initdb: %v", r)
		}
		if len(r) >= 2 && r[0] == "systemctl" && r[1] == "restart" {
			t.Errorf("initialised box restarted the unit: %v", r)
		}
		if len(r) >= 2 && r[0] == "systemctl" && r[1] == "reload" {
			t.Errorf("initialised box reloaded the unit: %v", r)
		}
	}
	if len(f.wrote) != 0 {
		t.Errorf("initialised box rewrote files %v; want no writes", f.wrote)
	}
}

func TestEnsurePostgresWith_Old16OnlyRefuses(t *testing.T) {
	f := newFakePG()
	f.files[pgVersionFile(legacyPGDataDir)] = []byte("16\n")

	err := ensurePostgresWith(context.Background(), f.deps())
	if err == nil {
		t.Fatal("old-16-only box provisioned; want the upgrade error")
	}
	var fe *fatalError
	if !errors.As(err, &fe) {
		t.Fatalf("error = %T %v; want a fatal (non-retried) error", err, err)
	}
	if !strings.Contains(err.Error(), "docs/kb/deployment.md") {
		t.Errorf("error does not point at the upgrade docs: %v", err)
	}
	if len(f.runs) != 0 {
		t.Errorf("refused box still ran %v; want nothing executed", f.runs)
	}
	if len(f.wrote) != 0 {
		t.Errorf("refused box still wrote %v; want nothing modified", f.wrote)
	}
	if len(f.psql) != 0 {
		t.Errorf("refused box still ran SQL; want nothing executed")
	}
}
