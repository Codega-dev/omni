package platform

import (
	"os"
	"path/filepath"
	"testing"
)

func fakeProc(t *testing.T, interop bool, osrelease string) string {
	t.Helper()
	root := t.TempDir()
	if interop {
		dir := filepath.Join(root, "sys", "fs", "binfmt_misc")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "WSLInterop"), []byte("enabled\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if osrelease != "" {
		dir := filepath.Join(root, "sys", "kernel")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "osrelease"), []byte(osrelease+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// TestIsWSLAt: either filesystem marker means WSL, and the WSL_* variables
// are never consulted — the regression a systemd user unit exposed.
func TestIsWSLAt(t *testing.T) {
	cases := []struct {
		name      string
		interop   bool
		osrelease string
		want      bool
	}{
		{"interop handler", true, "", true},
		{"microsoft kernel", false, "6.6.87.2-microsoft-standard-WSL2", true},
		{"mixed case kernel", false, "5.15.0-Microsoft", true},
		{"plain linux", false, "6.8.0-45-generic", false},
		{"empty proc", false, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WSL_DISTRO_NAME", "")
			t.Setenv("WSL_INTEROP", "")
			if got := IsWSLAt(fakeProc(t, tc.interop, tc.osrelease)); got != tc.want {
				t.Errorf("IsWSLAt = %v, want %v", got, tc.want)
			}
		})
	}
	t.Run("env does not make plain linux WSL", func(t *testing.T) {
		t.Setenv("WSL_DISTRO_NAME", "Ubuntu")
		t.Setenv("WSL_INTEROP", "/run/WSL/1_interop")
		if IsWSLAt(fakeProc(t, false, "6.8.0-45-generic")) {
			t.Error("IsWSLAt trusted the environment over the filesystem")
		}
	})
}

func TestNotifySocketAndStateDirectory(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "/run/systemd/notify")
	if got := NotifySocket(); got != "/run/systemd/notify" {
		t.Errorf("NotifySocket = %q", got)
	}
	t.Setenv("NOTIFY_SOCKET", "")
	if got := NotifySocket(); got != "" {
		t.Errorf("NotifySocket unset = %q, want empty", got)
	}
	t.Setenv("STATE_DIRECTORY", "/var/lib/omni:/var/lib/omni-extra")
	if got := StateDirectory(); got != "/var/lib/omni" {
		t.Errorf("StateDirectory = %q, want first entry", got)
	}
	t.Setenv("STATE_DIRECTORY", "")
	if got := StateDirectory(); got != "" {
		t.Errorf("StateDirectory unset = %q, want empty", got)
	}
}

func TestMessagesLocale(t *testing.T) {
	t.Setenv("LC_ALL", "de_AT.UTF-8")
	t.Setenv("LC_MESSAGES", "fr_FR.UTF-8")
	t.Setenv("LANG", "en_US.UTF-8")
	if got := MessagesLocale(); got != "de_AT.UTF-8" {
		t.Errorf("MessagesLocale = %q, want LC_ALL value unmodified", got)
	}
	t.Setenv("LC_ALL", "")
	if got := MessagesLocale(); got != "fr_FR.UTF-8" {
		t.Errorf("MessagesLocale with empty LC_ALL = %q, want LC_MESSAGES value", got)
	}
	t.Setenv("LC_MESSAGES", "")
	if got := MessagesLocale(); got != "en_US.UTF-8" {
		t.Errorf("MessagesLocale with only LANG set = %q, want LANG value", got)
	}
	t.Setenv("LANG", "")
	if got := MessagesLocale(); got != "" {
		t.Errorf("MessagesLocale with all empty = %q, want empty", got)
	}
}

func TestGitBashExePath(t *testing.T) {
	t.Setenv("EXEPATH", `C:\Program Files\Git\bin`)
	if got := GitBashExePath(); got != `C:\Program Files\Git\bin` {
		t.Errorf("GitBashExePath = %q, want verbatim value", got)
	}
	t.Setenv("EXEPATH", "")
	if got := GitBashExePath(); got != "" {
		t.Errorf("GitBashExePath unset = %q, want empty", got)
	}
}

// TestEnvironIsACopy: a caller building a child's environment edits its own
// slice, never the process environment.
func TestEnvironIsACopy(t *testing.T) {
	t.Setenv("PLATFORM_TEST_ENVIRON", "x")
	env := Environ()
	found := false
	for i, kv := range env {
		if kv == "PLATFORM_TEST_ENVIRON=x" {
			found = true
			env[i] = "PLATFORM_TEST_ENVIRON=changed"
		}
	}
	if !found {
		t.Fatal("Environ is missing a variable set in the process")
	}
	if got := os.Getenv("PLATFORM_TEST_ENVIRON"); got != "x" {
		t.Errorf("editing Environ's result changed the process environment: %q", got)
	}
}

func TestLocale(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"only LANG", map[string]string{"LANG": "fr_FR.UTF-8"}, "fr_FR.UTF-8"},
		{"LC_MESSAGES beats LANG", map[string]string{"LC_MESSAGES": "es_ES", "LANG": "fr_FR"}, "es_ES"},
		{"LC_ALL beats both", map[string]string{"LC_ALL": "de_AT.UTF-8", "LC_MESSAGES": "es_ES", "LANG": "fr_FR"}, "de_AT.UTF-8"},
		{"empty LC_ALL falls through", map[string]string{"LC_ALL": "", "LC_MESSAGES": "es_ES", "LANG": "fr_FR"}, "es_ES"},
		{"empty LC_MESSAGES falls through to LANG", map[string]string{"LC_ALL": "", "LC_MESSAGES": "", "LANG": "fr_FR"}, "fr_FR"},
		{"all empty", map[string]string{"LC_ALL": "", "LC_MESSAGES": "", "LANG": ""}, ""},
		{"all unset", map[string]string{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
				t.Setenv(k, tc.env[k])
			}
			if got := Locale(); got != tc.want {
				t.Errorf("Locale() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAppInstallDirsSkipsUnset(t *testing.T) {
	t.Setenv("ProgramFiles", `C:\Program Files`)
	t.Setenv("ProgramFiles(x86)", "")
	t.Setenv("LocalAppData", `C:\Users\u\AppData\Local`)
	got := AppInstallDirs()
	if len(got) != 2 || got[0] != `C:\Program Files` || got[1] != `C:\Users\u\AppData\Local` {
		t.Errorf("AppInstallDirs = %q, want ProgramFiles then LocalAppData", got)
	}
}
