package main

import (
	"context"
	"encoding/json"
	"fmt"
)

// repoInvalidate serves search.repo.invalidate: search.index answers "unchanged" to a
// document whose text it has, and after this it does not, for the repo's documents.
// Whoever fills the repo sends them again, and deletes those in the answer that it no
// longer has; until then each is found as it is. A source fills its repo again at its
// next sweep.
func (s *server) repoInvalidate(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		RepoID string `json:"repo_id"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.RepoID == "" {
		return nil, fmt.Errorf("repo_id is required")
	}
	if _, err := s.db.GetRepo(ctx, req.RepoID); err != nil {
		return nil, err
	}
	docs, err := s.db.InvalidateRepoDocs(ctx, req.RepoID)
	if err != nil {
		return nil, fmt.Errorf("invalidate the repo's documents: %w", err)
	}
	return jsonOK(map[string]any{"documents": docs})
}
