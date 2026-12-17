package main

import (
	"context"
	"encoding/json"
	"strings"

	"example.com/omni/plugin"
)

// syncHandler serves warehouse.sync: it starts a dataset sync and
// replies at once, because a relayed call has 30 seconds and a full
// load can take longer. The sync runs on base, the plugin's run
// context, never the handler's ctx, so it outlives the call; the
// outcome is read from WarehouseRuns, not from the reply. Only
// warehouse_admin may invoke it: the engine checks the invoke grant
// before the call reaches the plugin.
type syncHandler struct {
	sched    *scheduler
	datasets map[string]Dataset
	base     context.Context
}

type syncRequest struct {
	Dataset string `json:"dataset"`
}

type syncReply struct {
	Dataset string `json:"dataset"`
	Started bool   `json:"started"`
}

// serve handles one warehouse.sync call: it validates the body, marks
// the dataset as syncing, starts the sync in the background and
// replies at once. A second call while the sync runs gets BUSY.
func (h *syncHandler) serve(ctx context.Context, body []byte) ([]byte, error) {
	var req syncRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, plugin.Refusef("BAD_REQUEST", `the body must be {"dataset": "<name>"}`)
	}
	name := strings.TrimSpace(req.Dataset)
	if name == "" {
		return nil, plugin.Refusef("BAD_REQUEST", `the body must be {"dataset": "<name>"}`)
	}
	d, ok := h.datasets[name]
	if !ok {
		return nil, plugin.Refusef("NOT_FOUND", "no dataset %q", name)
	}
	if !h.sched.tryStart(name) {
		return nil, plugin.Refusef("BUSY", "dataset %q is already syncing", name)
	}
	go func() {
		h.sched.runner.syncDataset(h.base, d)
		h.sched.finish(name)
	}()
	out, err := json.Marshal(syncReply{Dataset: name, Started: true})
	if err != nil {
		return nil, err
	}
	return out, nil
}
