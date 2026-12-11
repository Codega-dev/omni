//go:build linux

package plugin

import (
	"os"
	"time"

	"example.com/omni/internal/pluginproto"
)

// healthSampler produces the state-of-health payload for heartbeat
// frames by reading this process's /proc entries. CPU is a delta
// between consecutive samples, so the first Sample after construction
// (or reconnect) reports a nil CPUPercent while it primes.
type healthSampler struct {
	lastTicks uint64    // utime+stime at the previous sample
	lastAt    time.Time // wall clock of the previous sample
}

func newHealthSampler() *healthSampler { return &healthSampler{} }

// Sample returns the current health reading. ok is false when nothing
// could be measured — the heartbeat then goes out with no payload.
func (s *healthSampler) Sample() (pluginproto.Heartbeat, bool) {
	var hb pluginproto.Heartbeat

	if b, err := os.ReadFile("/proc/self/statm"); err == nil {
		if pages, err := parseStatm(b); err == nil {
			rss := int64(pages) * int64(os.Getpagesize())
			hb.RSSBytes = &rss
		}
	}

	if b, err := os.ReadFile("/proc/self/stat"); err == nil {
		if utime, stime, err := parseProcStat(b); err == nil {
			now := time.Now()
			ticks := utime + stime
			if !s.lastAt.IsZero() && ticks >= s.lastTicks {
				cpu := cpuPercent(ticks-s.lastTicks, now.Sub(s.lastAt))
				hb.CPUPercent = &cpu
			}
			s.lastTicks = ticks
			s.lastAt = now
		}
	}

	return hb, hb.CPUPercent != nil || hb.RSSBytes != nil
}
