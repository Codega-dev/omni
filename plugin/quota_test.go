package plugin

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"example.com/omni/internal/pluginproto"
)

// TestQuotaAliases pins the SDK re-exports: what a handler author sets
// with plugin.WithQuota / plugin.WithGroupQuota is what
// plugin.QuotaFromContext / plugin.GroupQuotaFromContext reads back.
func TestQuotaAliases(t *testing.T) {
	ctx := context.Background()
	if _, ok := QuotaFromContext(ctx); ok {
		t.Error("bare context must report no user quota")
	}
	if _, ok := GroupQuotaFromContext(ctx); ok {
		t.Error("bare context must report no group quota")
	}
	uq := pluginproto.Quota{MaxStorageBytes: 10, StorageBytesUsed: 3, MaxAISpendCents: -1}
	gq := pluginproto.Quota{MaxStorageBytes: -1, MaxAISpendCents: 0, AISpendCentsMonth: 0}
	ctx = WithQuota(ctx, uq)
	ctx = WithGroupQuota(ctx, gq)
	if back, ok := QuotaFromContext(ctx); !ok || back != uq {
		t.Errorf("user quota = %+v, %v; want %+v, true", back, ok, uq)
	}
	if back, ok := GroupQuotaFromContext(ctx); !ok || back != gq {
		t.Errorf("group quota = %+v, %v; want %+v, true", back, ok, gq)
	}
}

// TestHandleRequest_DualQuotaEnvelope drives handleRequest with a
// server-built rpc.request and pins what the handler sees: both quotas
// attached when carried, neither attached when omitted (an older
// server) — and a carried zero quota attached verbatim, so 0 denies
// while a missing envelope allows.
func TestHandleRequest_DualQuotaEnvelope(t *testing.T) {
	cases := []struct {
		name        string
		payload     map[string]any
		wantUser    pluginproto.Quota
		wantUserOK  bool
		wantGroup   pluginproto.Quota
		wantGroupOK bool
	}{
		{
			name: "both quotas carried",
			payload: map[string]any{
				"quota":       map[string]any{"max_storage_bytes": 100, "storage_bytes_used": 100, "max_ai_spend_cents": -1, "ai_spend_cents_month": 0},
				"group_quota": map[string]any{"max_storage_bytes": -1, "storage_bytes_used": 0, "max_ai_spend_cents": 50, "ai_spend_cents_month": 12},
			},
			wantUser:    pluginproto.Quota{MaxStorageBytes: 100, StorageBytesUsed: 100, MaxAISpendCents: -1},
			wantUserOK:  true,
			wantGroup:   pluginproto.Quota{MaxStorageBytes: -1, MaxAISpendCents: 50, AISpendCentsMonth: 12},
			wantGroupOK: true,
		},
		{
			name:        "no quotas carried (old server)",
			payload:     map[string]any{},
			wantUserOK:  false,
			wantGroupOK: false,
		},
		{
			name: "zero quota carried denies, missing group allows",
			payload: map[string]any{
				"quota": map[string]any{"max_storage_bytes": 0, "storage_bytes_used": 0, "max_ai_spend_cents": 0, "ai_spend_cents_month": 0},
			},
			wantUser:    pluginproto.Quota{},
			wantUserOK:  true,
			wantGroupOK: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var gotUser pluginproto.Quota
			var gotUserOK bool
			var gotGroup pluginproto.Quota
			var gotGroupOK bool
			hc := &HandlerConn{}
			hc.SetHandlers(map[string]HandleFunc{
				"q.probe": func(ctx context.Context, body []byte) ([]byte, error) {
					gotUser, gotUserOK = QuotaFromContext(ctx)
					gotGroup, gotGroupOK = GroupQuotaFromContext(ctx)
					return json.Marshal(map[string]bool{"ok": true})
				},
			})
			frame := map[string]any{
				"handler": "q.probe",
				"body":    json.RawMessage(`{}`),
			}
			for k, v := range c.payload {
				raw, _ := json.Marshal(v)
				frame[k] = json.RawMessage(raw)
			}
			payload, _ := json.Marshal(frame)
			clientEnd, serverEnd := net.Pipe()
			defer clientEnd.Close()
			defer serverEnd.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				hc.handleRequest(context.Background(), &wsConn{conn: serverEnd}, wsMessage{Type: "rpc.request", ID: "rpc-1", Payload: payload})
			}()
			_ = clientEnd.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, _, resp, err := readFrame(bufio.NewReader(clientEnd))
			if err != nil {
				t.Fatalf("read response frame: %v", err)
			}
			<-done
			var msg wsMessage
			if err := json.Unmarshal(resp, &msg); err != nil {
				t.Fatalf("decode response frame: %v", err)
			}
			if msg.Type != "rpc.response" {
				t.Fatalf("frame type = %q, want rpc.response", msg.Type)
			}
			if gotUserOK != c.wantUserOK || (gotUserOK && gotUser != c.wantUser) {
				t.Errorf("user quota = %+v, %v; want %+v, %v", gotUser, gotUserOK, c.wantUser, c.wantUserOK)
			}
			if gotGroupOK != c.wantGroupOK || (gotGroupOK && gotGroup != c.wantGroup) {
				t.Errorf("group quota = %+v, %v; want %+v, %v", gotGroup, gotGroupOK, c.wantGroup, c.wantGroupOK)
			}
			// A carried zero user quota must read as over (deny-all),
			// while a missing one allows.
			if c.wantUserOK && !gotUser.Over() && gotUser == (pluginproto.Quota{}) {
				t.Error("carried zero quota must deny")
			}
		})
	}
}
