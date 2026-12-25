package omnichat

import (
	"context"

	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/llmchat"
)

// Models returns omni's /v1/models through llmchat.Client.
func Models(ctx context.Context, cfg Config) ([]inputs.ChatModel, error) {
	c := llmchat.NewClient(cfg.base() + "/v1")
	c.SetBearer(cfg.Bearer)
	return c.Models(ctx)
}
