package plugin

import (
	"example.com/omni/internal/pluginproto"
)

// GPUHealth is one graphics card's heartbeat reading. An alias, not a
// copy: the wire shape is defined once in pluginproto (which this
// module owns but plugins cannot import — internal), and this name is
// the handle plugins actually use.
//
// Name is the reporter's card slug, unique within its inventory
// ("rtx_5060_ti", or "rtx_5060_ti_0" / "_1" when two cards share a
// model). Slug stability across restarts is the reporter's contract:
// the server stores the slug inside the metric name, so a rename reads
// as a new card and orphans the old series.
type GPUHealth = pluginproto.GPUHealth

// HealthExtra supplies extra heartbeat payload beyond the platform
// sampler (CPU/RSS on Linux, nothing elsewhere). A GPU-owning plugin
// sets it to report per-card readings from its own inventory probe:
//
//	p.HealthExtra = func() []plugin.GPUHealth { ... }
//
// Set before Run; not synchronized. Nil (the default) sends the
// platform sample alone. A nil or empty return sends no card rows that
// beat — "no probe" reads as silence, never as zeros.
type HealthExtra func() []GPUHealth
