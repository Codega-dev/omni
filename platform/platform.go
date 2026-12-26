package platform

import (
	"os"
	"path/filepath"
	"strings"
)

// IsWSL reports whether this process runs inside the Windows Subsystem for
// Linux. It probes the filesystem the WSL kernel provides and reads no
// environment: WSL_DISTRO_NAME and WSL_INTEROP are set by the WSL launcher
// for interactive sessions, so a systemd user unit never carries them.
func IsWSL() bool { return IsWSLAt("/proc") }

// IsWSLAt is IsWSL against another proc root, so tests can supply a fake.
// WSL registers the WSLInterop binfmt handler (WSLInterop-late on newer
// builds) and its kernel release string contains "microsoft".
func IsWSLAt(procRoot string) bool {
	for _, name := range []string{"WSLInterop", "WSLInterop-late"} {
		if _, err := os.Stat(filepath.Join(procRoot, "sys", "fs", "binfmt_misc", name)); err == nil {
			return true
		}
	}
	raw, err := os.ReadFile(filepath.Join(procRoot, "sys", "kernel", "osrelease"))
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(raw)), "microsoft")
}

// NotifySocket returns the unix datagram socket path systemd sets as
// NOTIFY_SOCKET for a Type=notify service, or "" when not under such a unit.
// The sd_notify protocol defines the name and the value, unmodified (a
// leading "@" marks an abstract socket).
func NotifySocket() string { return os.Getenv("NOTIFY_SOCKET") }

// StateDirectory returns the directory systemd creates for a unit's
// StateDirectory= setting and exports as STATE_DIRECTORY, or "" outside a
// unit. When the unit lists several directories systemd joins them with
// ":"; the first is returned.
func StateDirectory() string {
	first, _, _ := strings.Cut(os.Getenv("STATE_DIRECTORY"), ":")
	return first
}

// GitBashExePath returns the value Git Bash (the MSYS launcher) exports as
// EXEPATH to every process it starts, pointing at the Git program directory
// (for example C:\Program Files\Git\bin). It is returned exactly as read,
// with no trimming or slash conversion, and is "" outside Git Bash.
func GitBashExePath() string { return os.Getenv("EXEPATH") }

// Locale returns the user's preferred locale as the login session sets it,
// from LC_ALL, then LC_MESSAGES, then LANG — POSIX precedence for message
// language — taking the first non-empty value. It is returned exactly as
// read, codeset included (for example "de_AT.UTF-8"), and is "" when all
// three are unset or empty.
func Locale() string {
	for _, k := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}

// MessagesLocale returns the POSIX locale for messages that the OS or
// login session sets: the first non-empty value among LC_ALL,
// LC_MESSAGES and LANG, checked in that order. It is returned exactly
// as read, with no trimming and no removal of the encoding or
// modifier, and is "" when all three are empty or unset.
func MessagesLocale() string {
	for _, k := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}

// Environ returns a copy of the environment the process inherited, in
// "KEY=value" form, for handing to a child process (exec.Cmd.Env), with
// entries added, replaced or dropped as the child needs. It is never for
// reading configuration: a value the program acts on comes from its ini,
// its secrets file, or one of the named facts in this package.
func Environ() []string { return os.Environ() }

// AppInstallDirs returns the Windows folders applications install into, in
// search order: %ProgramFiles%, %ProgramFiles(x86)% and the per-user
// %LocalAppData% (where per-user installs such as Chrome and Edge land).
// Windows sets all three for every process; unset ones are skipped, so the
// result is empty on other platforms.
func AppInstallDirs() []string {
	var out []string
	for _, k := range []string{"ProgramFiles", "ProgramFiles(x86)", "LocalAppData"} {
		if v := os.Getenv(k); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// UserHomeDir returns the current user's home directory as the operating
// system defines it (HOME on Unix, USERPROFILE on Windows).
func UserHomeDir() (string, error) { return os.UserHomeDir() }

// UserCacheDir returns the platform's per-user cache directory (XDG_CACHE_HOME
// or ~/.cache on Linux, %LocalAppData% on Windows, ~/Library/Caches on macOS).
func UserCacheDir() (string, error) { return os.UserCacheDir() }

// UserConfigDir returns the platform's per-user configuration directory
// (XDG_CONFIG_HOME or ~/.config on Linux, %AppData% on Windows,
// ~/Library/Application Support on macOS).
func UserConfigDir() (string, error) { return os.UserConfigDir() }
