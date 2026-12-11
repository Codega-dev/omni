package inischema

import "example.com/omni/internal/iniconfig"

// The config helpers below re-export internal/iniconfig so plugin modules —
// which live in their own Go modules and cannot import
// example.com/omni/internal/* — read .ini configuration and .env secrets
// files into a Config struct. None of them touches the process environment.

// ReadConfigFile reads key=value pairs from path WITHOUT touching the
// process environment, using the same line syntax as every ini and secrets file.
// It returns the first occurrence of each key. The second return value
// reports whether the file was found and read.
//
// Prefer this for non-secret configuration: the caller reads config from
// the returned map (falling back to hardcoded dev defaults), so plain
// configuration never flows through environment variables. Secrets come
// from the secrets file, read the same way.
func ReadConfigFile(path string) (map[string]string, bool) {
	return iniconfig.Pairs(path)
}

// ReadConfigFirst returns the merged pairs from the first file in paths
// that exists, or nil, false when none exists. Later files are not read.
func ReadConfigFirst(paths ...string) (map[string]string, bool) {
	for _, p := range paths {
		if m, ok := iniconfig.Pairs(p); ok {
			return m, true
		}
	}
	return nil, false
}
