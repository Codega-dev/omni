package plugin

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// This file holds the pure /proc parsers behind the state-of-health
// sampler. No build tag: the parsing is OS-independent (fed fixture
// bytes in tests, real /proc reads only from health_linux.go), so the
// logic stays testable on the Windows dev box.

// parseProcStat extracts utime and stime (in clock ticks) from a
// /proc/self/stat line. The comm field (field 2) is wrapped in parens
// and may itself contain spaces and parens, so fields are counted from
// the LAST ')' — after it, space-separated fields start at kernel field
// 3 (state); utime and stime are kernel fields 14 and 15, i.e. indexes
// 11 and 12 post-paren.
func parseProcStat(b []byte) (utime, stime uint64, err error) {
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return 0, 0, fmt.Errorf("plugin: /proc stat: no comm terminator")
	}
	fields := strings.Fields(string(b[i+1:]))
	if len(fields) < 13 {
		return 0, 0, fmt.Errorf("plugin: /proc stat: %d fields after comm, want >= 13", len(fields))
	}
	if utime, err = strconv.ParseUint(fields[11], 10, 64); err != nil {
		return 0, 0, fmt.Errorf("plugin: /proc stat utime: %w", err)
	}
	if stime, err = strconv.ParseUint(fields[12], 10, 64); err != nil {
		return 0, 0, fmt.Errorf("plugin: /proc stat stime: %w", err)
	}
	return utime, stime, nil
}

// parseStatm extracts the resident-set size in pages (second field) from
// /proc/self/statm.
func parseStatm(b []byte) (residentPages uint64, err error) {
	fields := strings.Fields(string(b))
	if len(fields) < 2 {
		return 0, fmt.Errorf("plugin: /proc statm: %d fields, want >= 2", len(fields))
	}
	if residentPages, err = strconv.ParseUint(fields[1], 10, 64); err != nil {
		return 0, fmt.Errorf("plugin: /proc statm resident: %w", err)
	}
	return residentPages, nil
}

// userHZ is the clock-tick unit of /proc utime/stime. The /proc
// userspace ABI fixes USER_HZ at 100 regardless of the kernel's
// CONFIG_HZ; reading the true value needs cgo (sysconf) for a constant
// that is 100 on every platform we run.
const userHZ = 100

// cpuPercent converts a tick delta over an elapsed wall-clock window to
// percent-of-one-core (100 = one core fully busy; multi-threaded
// processes can exceed 100).
func cpuPercent(deltaTicks uint64, elapsed time.Duration) float64 {
	if elapsed <= 0 {
		return 0
	}
	return float64(deltaTicks) / userHZ / elapsed.Seconds() * 100
}
