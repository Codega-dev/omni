package main

import (
	"context"

	"example.com/omni/plugin"
	"example.com/omni/plugin/ask"
)

// The model a translation asks is the operator's own, through the chat plugin and as the
// person who started it (plugin/ask).

// canTranslate reports whether the caller of ctx can have pages translated.
func (s *server) canTranslate(ctx context.Context) bool {
	if m, ok := s.translations.model.(*ask.Chat); ok {
		ctx, err := plugin.AsCaller(ctx)
		return err == nil && m.Available(ctx)
	}
	return s.translations.model != nil
}
