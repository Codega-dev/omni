package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
)

const (
	exPlugin      = "44444444-4444-4444-4444-444444444441"
	exOtherPlugin = "44444444-4444-4444-4444-444444444442"
	exOwnHandler  = "own.extract"
)

type pluginExplainDB struct {
	*explainFakeDB
	sawMembershipQuery bool
}

func (d *pluginExplainDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "COALESCE(m.origin") {
		d.sawMembershipQuery = true
	}
	return d.explainFakeDB.Query(ctx, sql, args...)
}

func pluginExplainHandler(t *testing.T, db *pluginExplainDB, owner map[string]string) http.Handler {
	t.Helper()
	return accessExplainHandler(&accessExplain{
		db:  db,
		eng: explainEngine(t, db.explainFakeDB),
		schema: ir.Schema{Tables: map[string]ir.TableDef{
			"Invoices": {Name: "Invoices", Directives: ir.TableDirectives{Scoped: true}},
			"Notes":    {Name: "Notes"},
		}},
		owner: func(handler string) string { return owner[handler] },
		groupSetFor: func(context.Context, auth.User) (engine.GroupSet, error) {
			t.Error("plugin explain looked up the explained user's groups")
			return engine.GroupSet{}, nil
		},
	})
}

func pluginExplainPost(t *testing.T, h http.Handler, caller auth.User, body string) (*httptest.ResponseRecorder, explainResponse) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/access/explain", strings.NewReader(body))
	req = req.WithContext(auth.WithUser(req.Context(), caller))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var resp explainResponse
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v body=%s", err, w.Body.String())
		}
	}
	return w, resp
}

func TestAccessExplain_PluginAsksAboutOwnHandler(t *testing.T) {
	for _, tc := range []struct {
		name            string
		user            string
		verdict, reason string
	}{
		{"granted", exAlice, "yes", "allowed"},
		{"not granted", exBob, "no", "no_rule"},
		{"disabled", exEve, "no", "account_disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &pluginExplainDB{explainFakeDB: explainFixture()}
			db.rules = append(db.rules, explainRuleRow{
				exSalesRole, "sales-editor", exSales, "system.acme.sales",
				"handler:" + exOwnHandler, "invoke", "allow", "",
			})
			h := pluginExplainHandler(t, db, map[string]string{
				exOwnHandler: exPlugin,
				"other.work": exOtherPlugin,
			})
			body := fmt.Sprintf(`{"user_id":%q,"resource":"handler:%s","action":"invoke","group_id":%q}`,
				tc.user, exOwnHandler, exSales)
			w, resp := pluginExplainPost(t, h, auth.User{ID: exPlugin, Kind: "plugin"}, body)
			if w.Code != http.StatusOK {
				t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
			}
			if resp.Verdict != tc.verdict || resp.Reason != tc.reason {
				t.Errorf("verdict/reason = %s/%s, want %s/%s", resp.Verdict, resp.Reason, tc.verdict, tc.reason)
			}
			if resp.Roles == nil || len(resp.Roles) != 0 {
				t.Errorf("roles = %#v, want empty array", resp.Roles)
			}
			if resp.Rules == nil || len(resp.Rules) != 0 {
				t.Errorf("rules = %#v, want empty array", resp.Rules)
			}
			if resp.Rows != (explainRows{}) {
				t.Errorf("rows = %+v, want zero value", resp.Rows)
			}
			raw := w.Body.String()
			if !strings.Contains(raw, `"roles":[]`) || !strings.Contains(raw, `"rules":[]`) {
				t.Errorf("body does not carry empty roles and rules arrays: %s", raw)
			}
			if db.sawMembershipQuery {
				t.Error("plugin answer read the explained user's memberships")
			}
		})
	}
}

func TestAccessExplain_PluginRefusedOutsideOwnHandler(t *testing.T) {
	db := &pluginExplainDB{explainFakeDB: explainFixture()}
	h := pluginExplainHandler(t, db, map[string]string{
		exOwnHandler: exPlugin,
		"other.work": exOtherPlugin,
	})
	plugin := auth.User{ID: exPlugin, Kind: "plugin"}
	for _, tc := range []struct {
		name, resource, action string
	}{
		{"another plugin's handler", "handler:other.work", "invoke"},
		{"unregistered handler", "handler:missing.one", "invoke"},
		{"server's own handler", "handler:omni.views.describe", "invoke"},
		{"read on a table", "invoices", "read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"user_id":%q,"resource":%q,"action":%q,"group_id":%q}`,
				exAlice, tc.resource, tc.action, exSales)
			w, _ := pluginExplainPost(t, h, plugin, body)
			if w.Code != http.StatusForbidden {
				t.Errorf("code = %d body = %s, want 403", w.Code, w.Body.String())
			}
			if db.sawMembershipQuery {
				t.Error("refused plugin request read memberships")
			}
		})
	}
}

func TestAccessExplain_HumanStillRefusedForHandlerQuestion(t *testing.T) {
	db := &pluginExplainDB{explainFakeDB: explainFixture()}
	// Even naming the human as the handler's owner does not let a human
	// account use the plugin case.
	h := pluginExplainHandler(t, db, map[string]string{exOwnHandler: exDan})
	body := fmt.Sprintf(`{"user_id":%q,"resource":"handler:%s","action":"invoke","group_id":%q}`,
		exAlice, exOwnHandler, exSales)
	w, _ := pluginExplainPost(t, h, auth.User{ID: exDan, Kind: "human"}, body)
	if w.Code != http.StatusForbidden {
		t.Fatalf("code = %d body = %s, want 403", w.Code, w.Body.String())
	}
}
