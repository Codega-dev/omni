package main

import (
	"context"
	"encoding/json"
)

// times serves git.times: when each file of a worktree last changed, for a client that
// wants it for all of them (see gitrepo.Times).
//
// **On error:** a malformed request, or an unknown worktree.
func (s *server) times(_ context.Context, body []byte) ([]byte, error) {
	var req struct {
		Worktree string `json:"worktree"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	res, err := s.repo.Times(req.Worktree)
	if err != nil {
		return nil, err
	}
	return jsonResp(res)
}
