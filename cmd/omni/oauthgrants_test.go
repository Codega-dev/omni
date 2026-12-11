package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"example.com/omni/internal/auth"
)

func grantsReq(method, path, userID string) *http.Request {
	req := httptest.NewRequest(method, path, nil)
	return req.WithContext(auth.WithUser(req.Context(), auth.User{ID: userID, Kind: "human"}))
}

func TestOAuthGrantsAreSelfService(t *testing.T) {
	g := newOAuthRig(t)
	g.issueTokens(t, "user-1")
	g.issueTokens(t, "user-2")
	h := grantsHandler{g.o}

	rec := httptest.NewRecorder()
	h.list(rec, grantsReq("GET", "/oauth/grants", "user-1"))
	var out struct {
		Grants []ownGrant `json:"grants"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 || len(out.Grants) != 1 {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	mine := out.Grants[0]
	if mine.Client != "Claude Code" || mine.CreatedAt.IsZero() || mine.LastRefresh.IsZero() || mine.ID == "" {
		t.Errorf("grant = %+v", mine)
	}

	var theirs string
	for id, gr := range g.store.grants {
		if gr.UserID == "user-2" {
			theirs = id
		}
	}
	// Another person's grant answers 404 and stays live.
	del := grantsReq("DELETE", "/oauth/grants/"+theirs, "user-1")
	del.SetPathValue("id", theirs)
	rec = httptest.NewRecorder()
	h.revoke(rec, del)
	if rec.Code != http.StatusNotFound || g.store.grants[theirs].RevokedAt != nil {
		t.Errorf("revoking another's grant: %d revoked=%v", rec.Code, g.store.grants[theirs].RevokedAt)
	}
	// An unknown id looks the same.
	del = grantsReq("DELETE", "/oauth/grants/nope", "user-1")
	del.SetPathValue("id", "nope")
	rec = httptest.NewRecorder()
	h.revoke(rec, del)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown grant: %d", rec.Code)
	}
	// Their own: 204, and it leaves the list and refuses refresh.
	del = grantsReq("DELETE", "/oauth/grants/"+mine.ID, "user-1")
	del.SetPathValue("id", mine.ID)
	rec = httptest.NewRecorder()
	h.revoke(rec, del)
	if rec.Code != http.StatusNoContent || g.store.grants[mine.ID].RevokedAt == nil {
		t.Errorf("revoke own: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.list(rec, grantsReq("GET", "/oauth/grants", "user-1"))
	if json.Unmarshal(rec.Body.Bytes(), &out); len(out.Grants) != 0 {
		t.Errorf("revoked grant still listed: %s", rec.Body)
	}
}

func TestOAuthGrantsRefuseNonPeople(t *testing.T) {
	g := newOAuthRig(t)
	h := grantsHandler{g.o}
	for _, u := range []auth.User{{ID: "s1", Kind: "service"}, {ID: "p1", Kind: "plugin"}} {
		req := httptest.NewRequest("GET", "/oauth/grants", nil)
		req = req.WithContext(auth.WithUser(req.Context(), u))
		rec := httptest.NewRecorder()
		h.list(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%+v: %d", u, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.list(rec, httptest.NewRequest("GET", "/oauth/grants", nil))
	if rec.Code != http.StatusForbidden {
		t.Errorf("anonymous: %d", rec.Code)
	}
}
