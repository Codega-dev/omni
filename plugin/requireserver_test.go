package plugin

import (
	"context"
	"testing"
)

func TestRequireServerRefusesClients(t *testing.T) {
	called := 0
	h := RequireServer(func(context.Context, []byte) ([]byte, error) {
		called++
		return []byte(`{}`), nil
	})
	for _, id := range []Identity{{}, {UserID: "u1", Kind: "human"}, {UserID: "p1", Kind: "plugin"}} {
		if _, err := h(WithIdentity(context.Background(), id), nil); err == nil {
			t.Errorf("identity %+v reached a server-only handler", id)
		}
	}
	if _, err := h(context.Background(), nil); err == nil {
		t.Error("a request with no identity reached a server-only handler")
	}
	if _, err := h(WithIdentity(context.Background(), Identity{Kind: KindServer}), nil); err != nil {
		t.Errorf("server dispatch refused: %v", err)
	}
	if called != 1 {
		t.Errorf("handler ran %d times, want only for the server", called)
	}
}
