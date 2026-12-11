package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// fakeStore records calls so tests assert idempotency behavior (second
// post with the same key must not reach PostEntry twice) without a server.
type journalRow struct {
	period string
	lines  []Line
}

type fakeStore struct {
	entries  map[string]int // key -> post count
	invoices map[string]int // number|issuer -> create count
	bills    map[string]int // number|vendor -> create count
	billStat map[string]string
	expenses map[string]int // employee|period -> create count
	expStat  map[string]string
	posted   []LedgerLine
	journal  []journalRow
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		entries:  map[string]int{},
		invoices: map[string]int{},
		bills:    map[string]int{},
		billStat: map[string]string{},
		expenses: map[string]int{},
		expStat:  map[string]string{},
		posted: []LedgerLine{
			{EntryID: "e1", Account: "checking", Date: "2026-09-01", Amount: 120.00, Memo: "client payment"},
		},
		journal: []journalRow{
			{period: "2026-09", lines: []Line{
				{Account: "cash", Debit: 100},
				{Account: "revenue", Credit: 100},
			}},
			{period: "2026-08", lines: []Line{
				{Account: "cash", Debit: 50},
				{Account: "revenue", Credit: 50},
			}},
		},
	}
}

func (f *fakeStore) FindEntryByKey(_ context.Context, key string) (string, bool, error) {
	n, ok := f.entries[key]
	if !ok || n == 0 {
		return "", false, nil
	}
	return "entry-" + key, true, nil
}

func (f *fakeStore) PostEntry(_ context.Context, req PostRequest, _ string) (string, error) {
	f.entries[req.Key]++
	return "entry-new", nil
}

func (f *fakeStore) FindInvoice(_ context.Context, number, issuer string) (string, bool, error) {
	n, ok := f.invoices[number+"|"+issuer]
	if !ok || n == 0 {
		return "", false, nil
	}
	return "inv-" + number, true, nil
}

func (f *fakeStore) CreateInvoice(_ context.Context, req InvoiceRequest) (string, error) {
	f.invoices[req.Number+"|"+req.Issuer]++
	return "inv-new", nil
}

func (f *fakeStore) GetInvoice(_ context.Context, id string) (map[string]any, error) {
	if id == "missing" {
		return nil, nil
	}
	return map[string]any{"id": id, "number": "INV-1"}, nil
}

func (f *fakeStore) RecentEntries(_ context.Context, _ string, _ int) ([]LedgerLine, error) {
	return f.posted, nil
}

func (f *fakeStore) TrialBalance(_ context.Context, period string) ([]AccountBalance, error) {
	byAccount := map[string]*AccountBalance{}
	order := []string{}
	for _, e := range f.journal {
		if e.period != period {
			continue
		}
		for _, l := range e.lines {
			ab, ok := byAccount[l.Account]
			if !ok {
				ab = &AccountBalance{Account: l.Account}
				byAccount[l.Account] = ab
				order = append(order, l.Account)
			}
			ab.Debit += l.Debit
			ab.Credit += l.Credit
		}
	}
	rows := make([]AccountBalance, 0, len(order))
	for _, name := range order {
		rows = append(rows, *byAccount[name])
	}
	return rows, nil
}

func (f *fakeStore) FindBill(_ context.Context, number, vendor string) (string, bool, error) {
	n, ok := f.bills[number+"|"+vendor]
	if !ok || n == 0 {
		return "", false, nil
	}
	return "bill-" + number, true, nil
}

func (f *fakeStore) CreateBill(_ context.Context, req BillRequest) (string, error) {
	f.bills[req.Number+"|"+req.Vendor]++
	f.billStat["bill-new"] = "draft"
	return "bill-new", nil
}

func (f *fakeStore) GetBill(_ context.Context, id string) (map[string]any, error) {
	if id == "missing" {
		return nil, nil
	}
	status, ok := f.billStat[id]
	if !ok {
		status = "draft"
	}
	return map[string]any{"id": id, "status": status}, nil
}

func (f *fakeStore) SetBillStatus(_ context.Context, id, status string) error {
	f.billStat[id] = status
	return nil
}

func (f *fakeStore) FindExpenseReport(_ context.Context, employee, period string) (string, bool, error) {
	n, ok := f.expenses[employee+"|"+period]
	if !ok || n == 0 {
		return "", false, nil
	}
	return "exp-" + employee, true, nil
}

func (f *fakeStore) CreateExpenseReport(_ context.Context, req ExpenseRequest) (string, error) {
	f.expenses[req.Employee+"|"+req.Period]++
	f.expStat["exp-new"] = "submitted"
	return "exp-new", nil
}

func (f *fakeStore) GetExpenseReport(_ context.Context, id string) (map[string]any, error) {
	if id == "missing" {
		return nil, nil
	}
	status, ok := f.expStat[id]
	if !ok {
		status = "submitted"
	}
	return map[string]any{"id": id, "status": status}, nil
}

func (f *fakeStore) SetExpenseStatus(_ context.Context, id, status string) error {
	f.expStat[id] = status
	return nil
}

func call(t *testing.T, fn func(context.Context, []byte) ([]byte, error), body string) map[string]any {
	t.Helper()
	raw, err := fn(context.Background(), []byte(body))
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

func callErr(t *testing.T, fn func(context.Context, []byte) ([]byte, error), body, want string) {
	t.Helper()
	_, err := fn(context.Background(), []byte(body))
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want it to mention %q", err, want)
	}
}

// TestPost_RejectsUnbalanced names the gap in cents: "unbalanced" alone
// is a support ticket, not an error.
func TestPost_RejectsUnbalanced(t *testing.T) {
	s := &server{store: newFakeStore()}
	callErr(t, s.post, `{"period":"2026-09","lines":[
		{"account":"cash","debit":100},
		{"account":"revenue","credit":99.99}]}`, "out of balance")
	callErr(t, s.post, `{"period":"2026-09","lines":[]}`, "no lines")
	callErr(t, s.post, `{"period":"2026-09","lines":[
		{"account":"cash","debit":10,"credit":10}]}`, "both debit and credit")
	callErr(t, s.post, `{"period":"","lines":[{"account":"cash","debit":10},{"account":"rev","credit":10}]}`, "period")
}

// TestPost_Idempotent is the relay contract: the second post with the
// same key returns the original id and never reaches the store twice.
func TestPost_Idempotent(t *testing.T) {
	f := newFakeStore()
	s := &server{store: f}
	body := `{"period":"2026-09","key":"k1","lines":[
		{"account":"cash","debit":10},{"account":"rev","credit":10}]}`
	out := call(t, s.post, body)
	if out["entry_id"] != "entry-new" {
		t.Fatalf("first post = %v", out)
	}
	out = call(t, s.post, body)
	if out["entry_id"] != "entry-k1" || out["duplicate"] != true {
		t.Fatalf("second post = %v, want the original with duplicate:true", out)
	}
	if f.entries["k1"] != 1 {
		t.Fatalf("PostEntry called %d times, want 1", f.entries["k1"])
	}
}

// TestInvoice_TotalsMustBalance checks totals against quantity-weighted
// lines in cents, plus the natural key and currency shape.
func TestInvoice_TotalsMustBalance(t *testing.T) {
	s := &server{store: newFakeStore()}
	callErr(t, s.createInvoice, `{"number":"INV-1","issuer":"acme","currency":"USD",
		"lines":[{"description":"x","quantity":2,"unit_price":19.99}],"total":40.00}`,
		"does not equal lines sum")
	callErr(t, s.createInvoice, `{"number":"","issuer":"acme","currency":"USD",
		"lines":[{"description":"x","quantity":1,"unit_price":1}],"total":1}`,
		"natural key")
	callErr(t, s.createInvoice, `{"number":"INV-1","issuer":"acme","currency":"US",
		"lines":[{"description":"x","quantity":1,"unit_price":1}],"total":1}`,
		"ISO 4217")
	out := call(t, s.createInvoice, `{"number":"INV-1","issuer":"acme","currency":"USD",
		"lines":[{"description":"x","quantity":2,"unit_price":19.99}],"total":39.98}`)
	if out["invoice_id"] != "inv-new" {
		t.Fatalf("create = %v", out)
	}
	out = call(t, s.createInvoice, `{"number":"INV-1","issuer":"acme","currency":"USD",
		"lines":[{"description":"x","quantity":2,"unit_price":19.99}],"total":39.98}`)
	if out["duplicate"] != true {
		t.Fatalf("recreate = %v, want duplicate:true", out)
	}
}

// TestReconcile_MatchesCertainAppliesRestExceptions pins the matching
// rule: exact amount plus same date applies; amount-only is a lead for a
// human; nothing matching is an explicit exception, never silence.
func TestReconcile_MatchesCertainAppliesRestExceptions(t *testing.T) {
	s := &server{store: newFakeStore()}
	out := call(t, s.reconcile, `{"account":"checking","statement_lines":[
		{"date":"2026-09-01","amount":120.00,"memo":"client payment"},
		{"date":"2026-09-02","amount":120.00,"memo":"same amount, other day"},
		{"date":"2026-09-03","amount":5.00,"memo":"unknown"}]}`)
	matched, _ := out["matched"].([]any)
	exceptions, _ := out["exceptions"].([]any)
	if len(matched) != 1 || len(exceptions) != 2 {
		t.Fatalf("matched=%d exceptions=%d, want 1 and 2: %v", len(matched), len(exceptions), out)
	}
}

// TestGetInvoice_NotFound distinguishes "no such invoice" from transport
// failure: callers reconcile against this, not against error strings.
func TestGetInvoice_NotFound(t *testing.T) {
	s := &server{store: newFakeStore()}
	callErr(t, s.getInvoice, `{"invoice_id":"missing"}`, "not found")
	callErr(t, s.getInvoice, `{"invoice_id":""}`, "invoice_id is required")
}

// TestBill_TotalsAndNaturalKey pins the vendor-bill contract: totals
// balance in cents, negatives are rejected outright (credits are
// separate adjustment bills), and number+vendor dedupes like invoices.
func TestBill_TotalsAndNaturalKey(t *testing.T) {
	f := newFakeStore()
	s := &server{store: f}
	callErr(t, s.createBill, `{"number":"V-1","vendor":"acme","currency":"USD",
		"lines":[{"description":"x","amount":-5}],"total":-5}`, "negative")
	callErr(t, s.createBill, `{"number":"V-1","vendor":"acme","currency":"USD",
		"lines":[{"description":"x","amount":10}],"total":9}`, "does not equal lines sum")
	callErr(t, s.createBill, `{"number":"","vendor":"acme","currency":"USD",
		"lines":[{"description":"x","amount":10}],"total":10}`, "natural key")
	out := call(t, s.createBill, `{"number":"V-1","vendor":"acme","currency":"USD",
		"lines":[{"description":"x","amount":10}],"total":10}`)
	if out["bill_id"] != "bill-new" {
		t.Fatalf("create = %v", out)
	}
	out = call(t, s.createBill, `{"number":"V-1","vendor":"acme","currency":"USD",
		"lines":[{"description":"x","amount":10}],"total":10}`)
	if out["duplicate"] != true {
		t.Fatalf("recreate = %v, want duplicate:true (double-pay prevention)", out)
	}
	if f.bills["V-1|acme"] != 1 {
		t.Fatalf("CreateBill called %d times, want 1", f.bills["V-1|acme"])
	}
}

// TestBill_ApproveTransitions pins the status machine: drafts approve,
// approving twice is idempotent success (the check-then-set race resolves
// to no-op, never error), and anything else refuses with its state named.
func TestBill_ApproveTransitions(t *testing.T) {
	f := newFakeStore()
	s := &server{store: f}
	call(t, s.createBill, `{"number":"V-1","vendor":"acme","currency":"USD",
		"lines":[{"description":"x","amount":10}],"total":10}`)
	out := call(t, s.approveBill, `{"bill_id":"bill-new"}`)
	if out["status"] != "approved" {
		t.Fatalf("approve = %v", out)
	}
	out = call(t, s.approveBill, `{"bill_id":"bill-new"}`)
	if out["status"] != "approved" || out["duplicate"] != true {
		t.Fatalf("re-approve = %v, want idempotent approved", out)
	}
	callErr(t, s.approveBill, `{"bill_id":"missing"}`, "not found")
	callErr(t, s.approveBill, `{"bill_id":""}`, "bill_id is required")
}

// TestRevalue_PostsBalancedGain pins FX math: a position worth more base
// than booked posts a balanced gain entry keyed fx-<period>-<cur>, and a
// replay returns the original id instead of double-booking the gain.
func TestRevalue_PostsBalancedGain(t *testing.T) {
	f := newFakeStore()
	s := &server{store: f}
	body := `{"period":"2026-09","base":"USD","rates":{"EUR":0.5},
		"balances":[{"account":"eu-cash","currency":"EUR","amount":100,"booked_base":150}]}`
	out := call(t, s.revalue, body)
	adjs, _ := out["adjustments"].([]any)
	if len(adjs) != 1 {
		t.Fatalf("adjustments = %v", out)
	}
	adj, _ := adjs[0].(map[string]any)
	if adj["gain_loss"] != 50.0 {
		t.Fatalf("gain = %v, want 50 (100/0.5 - 150)", adj["gain_loss"])
	}
	if adj["entry_id"] != "entry-new" {
		t.Fatalf("entry = %v", adj)
	}
	out = call(t, s.revalue, body)
	adjs, _ = out["adjustments"].([]any)
	if len(adjs) != 1 {
		t.Fatalf("replay adjustments = %v", out)
	}
	if f.entries["fx-2026-09-EUR"] != 1 {
		t.Fatalf("PostEntry called %d times, want 1", f.entries["fx-2026-09-EUR"])
	}
	callErr(t, s.revalue, `{"period":"2026-09","base":"US","rates":{},"balances":[]}`,
		"ISO 4217")
	callErr(t, s.revalue, `{"period":"2026-09","base":"USD","rates":{},
		"balances":[{"account":"a","currency":"EUR","amount":1,"booked_base":1}]}`,
		"no positive rate")
}

// TestExpense_Flow pins the submit/approve/reject machine: totals
// balance, employee+period dedupes, only submitted moves, and rejection
// requires the reason the employee will read.
func TestExpense_Flow(t *testing.T) {
	f := newFakeStore()
	s := &server{store: f}
	callErr(t, s.submitExpense, `{"employee":"amy","period":"2026-09",
		"lines":[{"description":"x","amount":10}],"total":9}`, "does not equal lines sum")
	callErr(t, s.submitExpense, `{"employee":"amy","period":"2026-09",
		"lines":[{"description":"x","amount":0}],"total":0}`, "not positive")
	out := call(t, s.submitExpense, `{"employee":"amy","period":"2026-09",
		"lines":[{"description":"x","amount":10}],"total":10}`)
	if out["report_id"] != "exp-new" {
		t.Fatalf("submit = %v", out)
	}
	out = call(t, s.submitExpense, `{"employee":"amy","period":"2026-09",
		"lines":[{"description":"x","amount":10}],"total":10}`)
	if out["duplicate"] != true {
		t.Fatalf("resubmit = %v, want duplicate:true", out)
	}
	out = call(t, s.approveExpense, `{"report_id":"exp-new"}`)
	if out["status"] != "approved" {
		t.Fatalf("approve = %v", out)
	}
	callErr(t, s.rejectExpense, `{"report_id":"exp-new"}`, "only a submitted report moves")
}

// TestExpense_RejectNeedsReason pins the human rule: a rejection without
// a reason is a validation failure, not a status change.
func TestExpense_RejectNeedsReason(t *testing.T) {
	f := newFakeStore()
	s := &server{store: f}
	call(t, s.submitExpense, `{"employee":"amy","period":"2026-09",
		"lines":[{"description":"x","amount":10}],"total":10}`)
	callErr(t, s.rejectExpense, `{"report_id":"exp-new"}`, "reason is required")
	out := call(t, s.rejectExpense, `{"report_id":"exp-new","reason":"personal meal"}`)
	if out["status"] != "rejected" {
		t.Fatalf("reject = %v", out)
	}
}

// TestTrialBalance_AggregatesByPeriod pins the forecasting read path:
// one row per account for exactly the requested period, with grand
// totals the caller verifies without re-summing.
func TestTrialBalance_AggregatesByPeriod(t *testing.T) {
	s := &server{store: newFakeStore()}
	out := call(t, s.trialBalance, `{"period":"2026-09"}`)
	rows, _ := out["rows"].([]any)
	if len(rows) != 2 {
		t.Fatalf("rows = %v", out)
	}
	if out["balanced"] != true {
		t.Fatalf("balanced = %v, want true", out["balanced"])
	}
	out = call(t, s.trialBalance, `{"period":"2026-07"}`)
	rows, _ = out["rows"].([]any)
	if len(rows) != 0 {
		t.Fatalf("empty period rows = %v", out)
	}
	callErr(t, s.trialBalance, `{"period":""}`, "period is required")
}

// TestConverge_RejectsMalformed pins the coherence gate: malformed
// currency, fiscal start, and confidence values report as configuration
// faults (unconfigured with reason), never crash-loops.
func TestConverge_RejectsMalformed(t *testing.T) {
	valid := Config{
		BaseCurrency: "USD", FiscalStart: "01-01",
		ApprovalThreshold: 1000, AutoMatchConfidence: 0.95,
	}
	if err := converge(context.Background(), valid); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	bad := valid
	bad.BaseCurrency = "US"
	if err := converge(context.Background(), bad); err == nil {
		t.Error("short currency passed")
	}
	bad = valid
	bad.FiscalStart = "13-99"
	if err := converge(context.Background(), bad); err == nil {
		t.Error("impossible fiscal date passed")
	}
	bad = valid
	bad.AutoMatchConfidence = 7
	if err := converge(context.Background(), bad); err == nil {
		t.Error("out-of-range confidence passed")
	}
	bad = valid
	bad.ApprovalThreshold = -1
	if err := converge(context.Background(), bad); err == nil {
		t.Error("negative approval threshold passed")
	}
}

// TestLoadAccountingConfig pins the ini-only rule: non-secret config comes
// from the ini map, the environment is ignored, and the fiscal-start
// default applies when the key is absent.
func TestLoadAccountingConfig(t *testing.T) {
	t.Run("empty needs configuration", func(t *testing.T) {
		cfg := loadAccountingConfigFrom(map[string]string{})
		if cfg.BaseCurrency != "" {
			t.Fatalf("BaseCurrency = %q; want empty (needs-configuration)", cfg.BaseCurrency)
		}
		if cfg.FiscalStart != defaultFiscalStart {
			t.Fatalf("FiscalStart = %q; want default %q", cfg.FiscalStart, defaultFiscalStart)
		}
		if cfg.Endpoint != defaultEndpoint {
			t.Fatalf("Endpoint = %q; want dev default %q", cfg.Endpoint, defaultEndpoint)
		}
	})
	t.Run("config ignores env, reads ini", func(t *testing.T) {
		t.Setenv("ACCOUNTING_BASE_CURRENCY", "ENV")
		t.Setenv("ACCOUNTING_FISCAL_START", "12-31")
		t.Setenv("ACCOUNTING_AUTO_MATCH_CONFIDENCE", "0.1")
		cfg := loadAccountingConfigFrom(map[string]string{
			"ACCOUNTING_BASE_CURRENCY": "USD",
		})
		if cfg.BaseCurrency != "USD" {
			t.Fatalf("BaseCurrency = %q; want ini value USD, not env ENV", cfg.BaseCurrency)
		}
		if cfg.FiscalStart != defaultFiscalStart {
			t.Fatalf("FiscalStart = %q; want default, not env 12-31", cfg.FiscalStart)
		}
		if cfg.AutoMatchConfidence != defaultAutoMatchConfidence {
			t.Fatalf("AutoMatchConfidence = %v; want default, not env 0.1", cfg.AutoMatchConfidence)
		}
	})
}
