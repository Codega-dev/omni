package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/auth"
)

// planRow is a Plans row's rate-limit columns; nil = null.
type planRow struct{ budget, refill *int64 }

// limitsDB is an in-memory stand-in for the tables resolveRateLimits reads.
type limitsDB struct {
	userPlan    map[string]string   // user id -> plan id ("" = none); absent = unknown user
	userBilling map[string]string   // user id -> explicit billing_group_id
	members     map[string][]string // user id -> direct groups
	groupPlan   map[string]string   // group id -> plan id
	plans       map[string]planRow
	queries     int
	err         error
}

func (d *limitsDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	d.queries++
	id, _ := args[0].(string)
	return fakeRow{scan: func(dest ...any) error {
		if d.err != nil {
			return d.err
		}
		setPlan := func(pid string) {
			p := d.plans[pid]
			*dest[0].(**int64), *dest[1].(**int64) = p.budget, p.refill
		}
		switch {
		case strings.Contains(sql, "LEFT JOIN plans"):
			pid, ok := d.userPlan[id]
			if !ok {
				return pgx.ErrNoRows
			}
			setPlan(pid)
		case strings.Contains(sql, "array_agg"):
			*dest[0].(*[]string) = d.members[id]
		case strings.Contains(sql, "billing_group_id::text"):
			if g := d.userBilling[id]; g != "" {
				*dest[0].(**string) = &g
			}
		case strings.Contains(sql, "FROM   groups g JOIN plans"):
			pid := d.groupPlan[id]
			if pid == "" {
				return pgx.ErrNoRows
			}
			setPlan(pid)
		default:
			return errors.New("unexpected query: " + sql)
		}
		return nil
	}}
}

// limitsHarness drives a plan-resolved limiter on an injected clock; each
// request costs `cost` of fake query time.
type limitsHarness struct {
	db      *limitsDB
	clk     time.Time
	cost    time.Duration
	limiter *planRateLimiter
	handler http.Handler
}

func newLimitsHarness(db *limitsDB) *limitsHarness {
	h := &limitsHarness{db: db, clk: time.Unix(1_000_000, 0)}
	h.limiter = newRateLimiter(db, func() time.Time { return h.clk }, nil)
	h.handler = pluginRateLimit(h.limiter, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		h.clk = h.clk.Add(h.cost)
	}))
	return h
}

func (h *limitsHarness) do(user string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/plugin/x", nil)
	req = req.WithContext(auth.WithUser(req.Context(), auth.User{ID: user}))
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func TestResolveRateLimits_NoPlanIsServerDefault(t *testing.T) {
	db := &limitsDB{userPlan: map[string]string{"u": ""}}
	res, err := resolveRateLimits(context.Background(), db, "u")
	if err != nil {
		t.Fatal(err)
	}
	if res.user.Capacity != 60000 || res.user.RefillRate != 20000 || res.groupID != "" {
		t.Fatalf("got %+v, want 60000/20000 and no group axis", res)
	}
}

func TestResolveRateLimits_PlanValuesAndNullFallback(t *testing.T) {
	db := &limitsDB{
		userPlan: map[string]string{"u": "p1", "v": "p2"},
		plans:    map[string]planRow{"p1": {i64(500), i64(50)}, "p2": {i64(700), nil}},
	}
	res, _ := resolveRateLimits(context.Background(), db, "u")
	if res.user.Capacity != 500 || res.user.RefillRate != 50 {
		t.Errorf("u = %+v, want 500/50", res.user)
	}
	res, _ = resolveRateLimits(context.Background(), db, "v")
	if res.user.Capacity != 700 || res.user.RefillRate != defaultQueryRefillMSPerSec {
		t.Errorf("v = %+v, want 700 with the default refill", res.user)
	}
}

func TestResolveRateLimits_NegativePlanIsUnlimited(t *testing.T) {
	db := &limitsDB{userPlan: map[string]string{"svc": "p"}, plans: map[string]planRow{"p": {i64(-1), nil}}}
	res, _ := resolveRateLimits(context.Background(), db, "svc")
	if !res.user.Unlimited() {
		t.Fatalf("got %+v, want unlimited", res.user)
	}
	h := newLimitsHarness(db)
	h.cost = time.Hour
	for i := 0; i < 5; i++ {
		if rec := h.do("svc"); rec.Code != 200 {
			t.Fatalf("request %d = %d, an unlimited account is never refused", i, rec.Code)
		}
	}
}

func TestResolveRateLimits_UnknownUserAndErrorFailToDefault(t *testing.T) {
	db := &limitsDB{userPlan: map[string]string{}}
	res, err := resolveRateLimits(context.Background(), db, "ghost")
	if !errors.Is(err, pgx.ErrNoRows) || res.user != serverDefaultLimits() || res.groupID != "" {
		t.Errorf("unknown user: res=%+v err=%v, want default, no group, an error", res, err)
	}
	db.err = errors.New("boom")
	res, err = resolveRateLimits(context.Background(), db, "u")
	if err == nil || res.user != serverDefaultLimits() || res.groupID != "" {
		t.Errorf("query error: res=%+v err=%v, want default, no group, an error", res, err)
	}
}

func TestResolveRateLimits_GroupAxis(t *testing.T) {
	db := &limitsDB{
		userPlan:    map[string]string{"single": "", "explicit": "", "many": "", "planless": ""},
		members:     map[string][]string{"single": {"g1"}, "many": {"g1", "g2"}, "planless": {"g3"}},
		userBilling: map[string]string{"explicit": "g2"},
		groupPlan:   map[string]string{"g1": "gp", "g2": "gp"},
		plans:       map[string]planRow{"gp": {i64(900), i64(90)}},
	}
	for user, want := range map[string]string{"single": "g1", "explicit": "g2", "many": "", "planless": ""} {
		res, _ := resolveRateLimits(context.Background(), db, user)
		if res.groupID != want {
			t.Errorf("%s: group = %q, want %q", user, res.groupID, want)
		}
		if want != "" && (res.group.Capacity != 900 || res.group.RefillRate != 90) {
			t.Errorf("%s: group limits = %+v", user, res.group)
		}
	}
}

func TestRateLimit_SharedGroupDrainRefusesOtherMember(t *testing.T) {
	db := &limitsDB{
		userPlan:  map[string]string{"a": "", "b": ""}, // both on the roomy server default
		members:   map[string][]string{"a": {"g"}, "b": {"g"}},
		groupPlan: map[string]string{"g": "gp"},
		plans:     map[string]planRow{"gp": {i64(1000), i64(10)}},
	}
	h := newLimitsHarness(db)
	h.cost = 3 * time.Second
	if rec := h.do("a"); rec.Code != 200 {
		t.Fatalf("a = %d", rec.Code)
	}
	rec := h.do("b")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("b = %d, want 429: a drained the group's shared budget", rec.Code)
	}
	// Group deficit: the full 1000ms bucket minus 3000ms = -2000ms at
	// 10ms/s → 200s.
	if ra := rec.Header().Get("Retry-After"); ra != "200" {
		t.Errorf("Retry-After = %q, want 200", ra)
	}
}

func TestRateLimit_PluginCallerWithoutBillingGroupIsUserAxisOnly(t *testing.T) {
	db := &limitsDB{userPlan: map[string]string{"plug": ""}} // no memberships, no explicit group
	h := newLimitsHarness(db)
	req := httptest.NewRequest("GET", "/", nil)
	req = req.WithContext(auth.WithUser(req.Context(), auth.User{ID: "plug", Kind: "plugin"}))
	axes := h.limiter.axes(req)
	if len(axes) != 1 || axes[0].Key != "plug" || axes[0].Limits != serverDefaultLimits() {
		t.Fatalf("axes = %+v, want the user axis alone at the server default", axes)
	}
}

func TestRateLimit_UnauthenticatedNotLimited(t *testing.T) {
	h := newLimitsHarness(&limitsDB{})
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 200 || h.db.queries != 0 {
		t.Fatalf("code=%d queries=%d, want 200 and no lookups", rec.Code, h.db.queries)
	}
}

func TestRateLimit_PlanChangeAppliesAfterTTLWithoutRebuild(t *testing.T) {
	db := &limitsDB{
		userPlan: map[string]string{"u": "p"},
		plans:    map[string]planRow{"p": {i64(1000), i64(100)}},
	}
	h := newLimitsHarness(db)
	h.cost = 2 * time.Second
	if rec := h.do("u"); rec.Code != 200 {
		t.Fatalf("first = %d", rec.Code)
	}
	// The 2s request drained the 1000ms bucket to -1000ms.
	if rec := h.do("u"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("drained user = %d, want 429", rec.Code)
	}

	// Operator raises the plan to unlimited: the cached limits hold until
	// the TTL runs out...
	db.plans["p"] = planRow{i64(-1), nil}
	queries := db.queries
	if rec := h.do("u"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("inside the TTL the old limits still apply, got %d", rec.Code)
	}
	if db.queries != queries {
		t.Errorf("a cache hit made %d database queries, want 0", db.queries-queries)
	}
	// ...then the new plan applies, with the same limiter.
	h.clk = h.clk.Add(rateLimitCacheTTL + time.Second)
	if rec := h.do("u"); rec.Code != 200 {
		t.Fatalf("after the TTL = %d, want 200 under the unlimited plan", rec.Code)
	}
}

func TestLimitsCache_EvictExpired(t *testing.T) {
	db := &limitsDB{userPlan: map[string]string{"u": ""}}
	now := time.Unix(0, 0)
	c := newLimitsCache(db, func() time.Time { return now })
	c.get(context.Background(), "u")
	if c.evictExpired() != 0 {
		t.Fatal("a fresh entry must stay")
	}
	now = now.Add(rateLimitCacheTTL)
	if c.evictExpired() != 1 {
		t.Fatal("an expired entry must go")
	}
}

func TestRateLimit_WebSocketUpgradeBypassesLimiter(t *testing.T) {
	db := &limitsDB{userPlan: map[string]string{"u": ""}}
	h := newLimitsHarness(db)
	ran := false
	handler := rateLimit(h.limiter, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { ran = true }))
	req := httptest.NewRequest("GET", "/subscriptions", nil)
	req.Header.Set("Upgrade", "websocket")
	req = req.WithContext(auth.WithUser(req.Context(), auth.User{ID: "u"}))
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if !ran || db.queries != 0 {
		t.Fatalf("ran=%v queries=%d, want the handler run with no limit lookup", ran, db.queries)
	}
}
