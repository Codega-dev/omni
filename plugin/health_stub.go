//go:build !linux

package plugin

import "example.com/omni/internal/pluginproto"

// healthSampler on non-Linux platforms never produces a reading: the
// heartbeat goes out with no payload, so a Windows/macOS dev plugin
// shows liveness without charting fabricated zeros. Deployment targets
// are Linux (systemd appliance), where health_linux.go applies.
type healthSampler struct{}

func newHealthSampler() *healthSampler { return &healthSampler{} }

func (s *healthSampler) Sample() (pluginproto.Heartbeat, bool) {
	return pluginproto.Heartbeat{}, false
}
