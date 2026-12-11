// Package iniconfig reads key=value .ini-style files. Pairs is the reader
// configuration code uses; it never touches the process environment.
//
// **invariant:** nothing in this package reads or writes the process
// environment.
package iniconfig

import (
	"bufio"
	"os"
	"strings"
)

// Pairs reads key=value pairs from path. Lines starting with # or ; and
// blank lines are skipped; matching surrounding quotes are stripped. First
// occurrence of a key wins. Returns nil, false when the file cannot be read.
func Pairs(path string) (map[string]string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()

	out := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		idx := strings.IndexByte(line, '=')
		if idx < 1 {
			continue
		}
		key := strings.TrimSpace(line[:idx])
		val := strings.TrimSpace(line[idx+1:])
		if len(val) >= 2 {
			if (val[0] == '"' && val[len(val)-1] == '"') ||
				(val[0] == '\'' && val[len(val)-1] == '\'') {
				val = val[1 : len(val)-1]
			}
		}
		if key != "" {
			if _, dup := out[key]; !dup {
				out[key] = val
			}
		}
	}
	return out, true
}
