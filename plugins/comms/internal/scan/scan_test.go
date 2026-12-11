package scan

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestParseOutputVerdicts(t *testing.T) {
	out := "/tmp/x/shot.png: OK\n/tmp/x/invoice.exe: Win.Trojan.Agent-123 FOUND\n"
	got, err := parseOutput(out, []string{"shot.png", "invoice.exe"})
	if err != nil {
		t.Fatal(err)
	}
	if !got[0].Clean || got[0].Infected {
		t.Fatalf("png = %+v, want clean", got[0])
	}
	if !got[1].Infected || got[1].Signature != "Win.Trojan.Agent-123" {
		t.Fatalf("exe = %+v, want infected with signature", got[1])
	}
}

func TestParseOutputMissingLineFailsClosed(t *testing.T) {
	if _, err := parseOutput("/tmp/x/a.png: OK\n", []string{"a.png", "b.png"}); err == nil {
		t.Fatal("missing verdict must fail, never read clean")
	}
}

func TestParseOutputGarbageFailsClosed(t *testing.T) {
	if _, err := parseOutput("LibClamAV Error: broken\n", []string{"a.png"}); err == nil {
		t.Fatal("unreadable output must fail")
	}
}

func TestStageNameDedups(t *testing.T) {
	seen := map[string]bool{"shot.png": true}
	if got := stageName("shot.png", seen); got != "shot-2.png" {
		t.Fatalf("got %q", got)
	}
	if got := stageName("new.png", seen); got != "new.png" {
		t.Fatalf("got %q", got)
	}
}

func TestScanBatchViaRunner(t *testing.T) {
	s := NewForkScanner(Config{
		Runner: func(ctx context.Context, cfg Config, dir string, names []string) (string, error) {
			if len(names) != 2 {
				t.Fatalf("names = %v, want the batch in one call", names)
			}
			return dir + "/" + names[0] + ": OK\n" + dir + "/" + names[1] + ": Eicar-Test-Signature FOUND\n", nil
		},
	})
	got, err := s.Scan(context.Background(), []File{{Name: "a.png", Data: []byte("1")}, {Name: "b.exe", Data: []byte("2")}})
	if err != nil {
		t.Fatal(err)
	}
	if !got[0].Clean || !got[1].Infected || got[1].Name != "b.exe" {
		t.Fatalf("got = %+v, want caller names mapped back", got)
	}
}

func TestScanRunnerErrorPropagates(t *testing.T) {
	s := NewForkScanner(Config{
		Runner: func(ctx context.Context, cfg Config, dir string, names []string) (string, error) {
			return "", errors.New("timeout")
		},
	})
	if _, err := s.Scan(context.Background(), []File{{Name: "a", Data: []byte("x")}}); err == nil {
		t.Fatal("runner failure must surface for retry")
	}
}

func TestScanEmptyIsNoop(t *testing.T) {
	s := NewForkScanner(Config{})
	got, err := s.Scan(context.Background(), nil)
	if err != nil || got != nil {
		t.Fatalf("got=%v err=%v, want nil nil", got, err)
	}
}

func TestFakeScannerDefaultsClean(t *testing.T) {
	s := NewFakeScanner(map[string]Verdict{"b": {Infected: true, Signature: "X"}}, nil)
	got, err := s.Scan(context.Background(), []File{{Name: "a"}, {Name: "b"}})
	if err != nil || !got[0].Clean || !got[1].Infected {
		t.Fatalf("got=%+v err=%v", got, err)
	}
	if _, err := NewFakeScanner(nil, errors.New("down")).Scan(context.Background(), []File{{Name: "a"}}); err == nil {
		t.Fatal("fake error must surface")
	}
}

func TestWithDefaults(t *testing.T) {
	c := Config{}.withDefaults()
	if c.Bin != "clamscan" || c.AddressSpace != "1073741824" || c.MaxDBAgeDays != 7 {
		t.Fatalf("defaults = %+v", c)
	}
	if !strings.Contains(c.AddressSpace, "1073741824") {
		t.Fatal("address-space cap must default on")
	}
}
