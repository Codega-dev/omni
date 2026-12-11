package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"example.com/omni/plugin"
)

// Money math runs in integer cents. Floats round-trip through JSON and
// UBL decimal strings unharmed, but balance checks on float sums admit
// representation dust — and "off by a ten-millionth" is not a sentence
// anyone wants to explain about a ledger.
func toCents(v float64) int64 { return int64(math.Round(v * 100)) }

// Line is one side of a journal entry: exactly one of Debit, Credit is
// non-zero per line, and the entry balances when both columns sum equal.
type Line struct {
	Account string  `json:"account"`
	Debit   float64 `json:"debit,omitempty"`
	Credit  float64 `json:"credit,omitempty"`
}

// PostRequest is one call to `ledger.post`. Key is the idempotency
// natural key: re-posting with the same key returns the original entry
// instead of writing a second row, which is what makes relay-driven
// closes safe under at-least-once delivery.
type PostRequest struct {
	Memo     string `json:"memo,omitempty"`
	Period   string `json:"period"`
	Lines    []Line `json:"lines"`
	Key      string `json:"key,omitempty"`
	TicketID string `json:"ticket_id,omitempty"`
}

// InvoiceLine is one billed line; Total must equal the quantity-weighted
// sum, checked in cents.
type InvoiceLine struct {
	Description string  `json:"description"`
	Quantity    float64 `json:"quantity"`
	UnitPrice   float64 `json:"unit_price"`
}

// InvoiceRequest is one call to `ar.invoices.create`. Number+Issuer is
// the natural key. UBL carries the canonical document when the caller
// built it (billing produces, AR consumes, same document); absent, the
// handler builds the canonical shape from lines.
type InvoiceRequest struct {
	Number    string          `json:"number"`
	Issuer    string          `json:"issuer"`
	IssueDate string          `json:"issue_date"`
	DueDate   string          `json:"due_date,omitempty"`
	Currency  string          `json:"currency"`
	Lines     []InvoiceLine   `json:"lines"`
	Total     float64         `json:"total"`
	UBL       json.RawMessage `json:"ubl,omitempty"`
	TicketID  string          `json:"ticket_id,omitempty"`
}

// StatementLine is one bank-statement row handed to `reconcile.run`.
type StatementLine struct {
	Date   string  `json:"date"`
	Amount float64 `json:"amount"`
	Memo   string  `json:"memo,omitempty"`
}

// LedgerLine is one posted line the store returns for matching.
type LedgerLine struct {
	EntryID string
	Account string
	Date    string
	Amount  float64 // signed: debits positive, credits negative
	Memo    string
}

// AccountBalance is one trial-balance row: total debits and credits per
// account for a period. A balanced period has equal grand totals.
type AccountBalance struct {
	Account string  `json:"account"`
	Debit   float64 `json:"debit"`
	Credit  float64 `json:"credit"`
}

// ReconcileRequest matches statement lines against posted lines.
// Confidence gates auto-apply: matches at or above it apply, everything
// else lands in the exception list for a human. Nothing silently matches.
type ReconcileRequest struct {
	Account        string          `json:"account"`
	StatementLines []StatementLine `json:"statement_lines"`
	Confidence     float64         `json:"confidence,omitempty"`
}

// MatchedPair is one applied match; Exception is one human decision.
type MatchedPair struct {
	Statement StatementLine `json:"statement"`
	EntryID   string        `json:"entry_id"`
}

type ReconException struct {
	Statement StatementLine `json:"statement"`
	Reason    string        `json:"reason"`
}

// Store is the persistence seam: production writes through the server's
// GraphQL mutations into the plugin's own proposed tables (migration is
// the server's job — this plugin ships vocabulary, never DDL); tests
// substitute a fake so no server is needed under `go test`.
type Store interface {
	FindEntryByKey(ctx context.Context, key string) (string, bool, error)
	PostEntry(ctx context.Context, req PostRequest, postedBy string) (string, error)
	FindInvoice(ctx context.Context, number, issuer string) (string, bool, error)
	CreateInvoice(ctx context.Context, req InvoiceRequest) (string, error)
	GetInvoice(ctx context.Context, id string) (map[string]any, error)
	FindBill(ctx context.Context, number, vendor string) (string, bool, error)
	CreateBill(ctx context.Context, req BillRequest) (string, error)
	GetBill(ctx context.Context, id string) (map[string]any, error)
	SetBillStatus(ctx context.Context, id, status string) error
	FindExpenseReport(ctx context.Context, employee, period string) (string, bool, error)
	CreateExpenseReport(ctx context.Context, req ExpenseRequest) (string, error)
	GetExpenseReport(ctx context.Context, id string) (map[string]any, error)
	SetExpenseStatus(ctx context.Context, id, status string) error
	RecentEntries(ctx context.Context, account string, limit int) ([]LedgerLine, error)
	TrialBalance(ctx context.Context, period string) ([]AccountBalance, error)
}

// server holds the store every handler uses.
//
// **invariant:** store is non-nil after construction in main.
type server struct {
	store Store
	// defaultConfidence is the reconcile auto-apply threshold from the
	// ini file (ACCOUNTING_AUTO_MATCH_CONFIDENCE), used when a request
	// omits its own confidence. Zero means unset: fall back to 0.95 so
	// tests that build a server without config keep the documented default.
	defaultConfidence float64
}

// balanceError names the offending line and the gap in cents, because
// "unbalanced" without a where is a support ticket, not an error.
func checkBalanced(lines []Line) error {
	if len(lines) == 0 {
		return fmt.Errorf("ledger.post: no lines")
	}
	var db, cr int64
	for i, l := range lines {
		if strings.TrimSpace(l.Account) == "" {
			return fmt.Errorf("ledger.post: line %d has no account", i)
		}
		d, c := toCents(l.Debit), toCents(l.Credit)
		if d != 0 && c != 0 {
			return fmt.Errorf("ledger.post: line %d sets both debit and credit", i)
		}
		if d < 0 || c < 0 {
			return fmt.Errorf("ledger.post: line %d is negative", i)
		}
		db += d
		cr += c
	}
	if db != cr {
		return fmt.Errorf("ledger.post: out of balance by %d cents (debits %d, credits %d)", db-cr, db, cr)
	}
	if db == 0 {
		return fmt.Errorf("ledger.post: zero-value entry")
	}
	return nil
}

// checkInvoiceTotals verifies the total against the quantity-weighted
// lines in cents, and the currency shape (ISO 4217 alpha-3). The full
// code table is data, not code — shape here, table validation where the
// currency data lives.
func checkInvoice(req InvoiceRequest) error {
	if strings.TrimSpace(req.Number) == "" || strings.TrimSpace(req.Issuer) == "" {
		return fmt.Errorf("ar.invoices.create: number and issuer are required (the natural key)")
	}
	if len(req.Lines) == 0 {
		return fmt.Errorf("ar.invoices.create: no lines")
	}
	if err := checkCurrency(req.Currency, "ar.invoices.create"); err != nil {
		return err
	}
	var sum int64
	for i, l := range req.Lines {
		if strings.TrimSpace(l.Description) == "" {
			return fmt.Errorf("ar.invoices.create: line %d has no description", i)
		}
		if l.Quantity <= 0 || l.UnitPrice < 0 {
			return fmt.Errorf("ar.invoices.create: line %d has non-positive quantity or negative price", i)
		}
		sum += toCents(l.Quantity * l.UnitPrice)
	}
	if sum != toCents(req.Total) {
		return fmt.Errorf("ar.invoices.create: total %v does not equal lines sum", req.Total)
	}
	return nil
}

// checkCurrency enforces the ISO 4217 shape (three uppercase letters).
// Caller names itself so the message points at the right handler.
func checkCurrency(cur, who string) error {
	cur = strings.TrimSpace(cur)
	if len(cur) != 3 {
		return fmt.Errorf("%s: currency %q is not an ISO 4217 code", who, cur)
	}
	for _, c := range cur {
		if c < 'A' || c > 'Z' {
			return fmt.Errorf("%s: currency %q is not an ISO 4217 code", who, cur)
		}
	}
	return nil
}

// matchConfidence scores one statement line against one ledger line:
// exact amount plus same date is certain; amount alone is a lead worth a
// human look. Both compare in cents — float equality has no place here.
func matchConfidence(st StatementLine, led LedgerLine) float64 {
	if toCents(st.Amount) != toCents(led.Amount) {
		return 0
	}
	if strings.TrimSpace(st.Date) != "" && st.Date == led.Date {
		return 1.0
	}
	return 0.7
}

func (s *server) post(ctx context.Context, body []byte) ([]byte, error) {
	var req PostRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("ledger.post: malformed request: %w", err)
	}
	if strings.TrimSpace(req.Period) == "" {
		return nil, fmt.Errorf("ledger.post: period is required (YYYY-MM)")
	}
	if err := checkBalanced(req.Lines); err != nil {
		return nil, err
	}
	var postedBy string
	if id, ok := plugin.IdentityFromContext(ctx); ok {
		postedBy = id.UserID
	}
	if req.Key != "" {
		if id, found, err := s.store.FindEntryByKey(ctx, req.Key); err != nil {
			return nil, fmt.Errorf("ledger.post: idempotency lookup: %w", err)
		} else if found {
			return json.Marshal(map[string]any{"entry_id": id, "duplicate": true})
		}
	}
	id, err := s.store.PostEntry(ctx, req, postedBy)
	if err != nil {
		return nil, fmt.Errorf("ledger.post: %w", err)
	}
	return json.Marshal(map[string]any{"entry_id": id})
}

func (s *server) createInvoice(ctx context.Context, body []byte) ([]byte, error) {
	var req InvoiceRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("ar.invoices.create: malformed request: %w", err)
	}
	if err := checkInvoice(req); err != nil {
		return nil, err
	}
	if id, found, err := s.store.FindInvoice(ctx, req.Number, req.Issuer); err != nil {
		return nil, fmt.Errorf("ar.invoices.create: idempotency lookup: %w", err)
	} else if found {
		return json.Marshal(map[string]any{"invoice_id": id, "duplicate": true})
	}
	if len(req.UBL) == 0 {
		req.UBL = buildUBL(req)
	}
	id, err := s.store.CreateInvoice(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("ar.invoices.create: %w", err)
	}
	return json.Marshal(map[string]any{"invoice_id": id})
}

// buildUBL renders the canonical invoice document from rated lines —
// the same shape billing produces, so AR consumes without translation.
// Field names follow UBL 2.1 Invoice semantics (see standards/registry
// in the corpus repo); the full schema validation lives with the
// Peppol BIS Billing rules, not here.
func buildUBL(req InvoiceRequest) json.RawMessage {
	type ublLine struct {
		Description string  `json:"description"`
		Quantity    float64 `json:"quantity"`
		UnitPrice   float64 `json:"unit_price"`
		LineTotal   float64 `json:"line_total"`
	}
	lines := make([]ublLine, len(req.Lines))
	for i, l := range req.Lines {
		lines[i] = ublLine{l.Description, l.Quantity, l.UnitPrice, l.Quantity * l.UnitPrice}
	}
	doc, _ := json.Marshal(map[string]any{
		"ubl_version":    "2.1",
		"number":         req.Number,
		"issuer":         req.Issuer,
		"issue_date":     req.IssueDate,
		"due_date":       req.DueDate,
		"currency":       req.Currency,
		"lines":          lines,
		"payable_amount": req.Total,
	})
	return json.RawMessage(doc)
}

func (s *server) getInvoice(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		InvoiceID string `json:"invoice_id"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("ar.invoices.get: malformed request: %w", err)
	}
	if strings.TrimSpace(req.InvoiceID) == "" {
		return nil, fmt.Errorf("ar.invoices.get: invoice_id is required")
	}
	inv, err := s.store.GetInvoice(ctx, req.InvoiceID)
	if err != nil {
		return nil, fmt.Errorf("ar.invoices.get: %w", err)
	}
	if inv == nil {
		return nil, fmt.Errorf("ar.invoices.get: not found")
	}
	return json.Marshal(map[string]any{"invoice": inv})
}

// trialBalance is the read path forecasting (and any human) needs: one
// row per account with total debits and credits for the period, plus the
// grand totals so the caller can verify balance without re-summing.
func (s *server) trialBalance(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Period string `json:"period"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("ledger.trialBalance: malformed request: %w", err)
	}
	if strings.TrimSpace(req.Period) == "" {
		return nil, fmt.Errorf("ledger.trialBalance: period is required (YYYY-MM)")
	}
	rows, err := s.store.TrialBalance(ctx, req.Period)
	if err != nil {
		return nil, fmt.Errorf("ledger.trialBalance: %w", err)
	}
	if rows == nil {
		rows = []AccountBalance{}
	}
	var db, cr int64
	for _, r := range rows {
		db += toCents(r.Debit)
		cr += toCents(r.Credit)
	}
	return json.Marshal(map[string]any{
		"rows":     rows,
		"balanced": db == cr,
	})
}

func (s *server) reconcile(ctx context.Context, body []byte) ([]byte, error) {

	var req ReconcileRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("reconcile.run: malformed request: %w", err)
	}
	if strings.TrimSpace(req.Account) == "" {
		return nil, fmt.Errorf("reconcile.run: account is required")
	}
	if len(req.StatementLines) == 0 {
		return json.Marshal(map[string]any{"matched": []any{}, "exceptions": []any{}})
	}
	threshold := req.Confidence
	if threshold <= 0 {
		threshold = s.defaultConfidence
		if threshold <= 0 {
			threshold = 0.95
		}
	}
	posted, err := s.store.RecentEntries(ctx, req.Account, 500)
	if err != nil {
		return nil, fmt.Errorf("reconcile.run: read posted lines: %w", err)
	}
	used := map[int]bool{}
	var matched []MatchedPair
	var exceptions []ReconException
	for _, st := range req.StatementLines {
		best, bestScore := -1, 0.0
		for i, led := range posted {
			if used[i] {
				continue
			}
			if c := matchConfidence(st, led); c > bestScore {
				best, bestScore = i, c
			}
		}
		switch {
		case bestScore >= threshold:
			used[best] = true
			matched = append(matched, MatchedPair{Statement: st, EntryID: posted[best].EntryID})
		case bestScore > 0:
			exceptions = append(exceptions, ReconException{Statement: st,
				Reason: fmt.Sprintf("candidate below confidence (%.2f < %.2f)", bestScore, threshold)})
		default:
			exceptions = append(exceptions, ReconException{Statement: st, Reason: "no candidate"})
		}
	}
	if matched == nil {
		matched = []MatchedPair{}
	}
	if exceptions == nil {
		exceptions = []ReconException{}
	}
	return json.Marshal(map[string]any{"matched": matched, "exceptions": exceptions})
}

// ---- GraphQL-backed store ------------------------------------------------

// gqlStore writes through the server's generated CRUD mutations into the
// plugin's own proposed tables. Mutation names follow the generated shape
// (create<Table>(input: {...}), cf. search's createAiCalls); the converge
// path verifies them against a live server, since only the server knows
// its generated schema.
type gqlStore struct {
	client *plugin.Client
}

func newGraphQLStore(c *plugin.Client) *gqlStore { return &gqlStore{client: c} }

func (g *gqlStore) FindEntryByKey(ctx context.Context, key string) (string, bool, error) {
	var out struct {
		JournalEntries []struct {
			ID string `json:"id"`
		} `json:"journalEntries"`
	}
	err := g.client.Mutation(ctx,
		`query($key: String!) { journalEntries(filter:{idemKey:{_eq:$key}}, limit:1){ id } }`,
		map[string]any{"key": key}, &out)
	if err != nil {
		return "", false, err
	}
	if len(out.JournalEntries) == 0 {
		return "", false, nil
	}
	return out.JournalEntries[0].ID, true, nil
}

func (g *gqlStore) PostEntry(ctx context.Context, req PostRequest, postedBy string) (string, error) {
	lines, _ := json.Marshal(req.Lines)
	var out struct {
		CreateJournalEntries struct {
			ID string `json:"id"`
		} `json:"createJournalEntries"`
	}
	err := g.client.Mutation(ctx,
		`mutation($memo: String, $period: String!, $lines: JSON!, $key: String, $ticket: UUID, $by: String) {
			createJournalEntries(input: {memo: $memo, period: $period, lines: $lines, idem_key: $key, ticket_id: $ticket, posted_by: $by}) { id }
		}`,
		map[string]any{"memo": req.Memo, "period": req.Period, "lines": json.RawMessage(lines),
			"key": req.Key, "ticket": nullIfEmpty(req.TicketID), "by": nullIfEmpty(postedBy)}, &out)
	if err != nil {
		return "", err
	}
	return out.CreateJournalEntries.ID, nil
}

func (g *gqlStore) FindInvoice(ctx context.Context, number, issuer string) (string, bool, error) {
	var out struct {
		CustomerInvoices []struct {
			ID     string `json:"id"`
			Issuer string `json:"issuer"`
		} `json:"customerInvoices"`
	}
	err := g.client.Mutation(ctx,
		`query($number: String!) { customerInvoices(filter:{number:{_eq:$number}}, limit:10){ id issuer } }`,
		map[string]any{"number": number}, &out)
	if err != nil {
		return "", false, err
	}
	// Number is unique per issuer; the number filter narrows the rows and
	// the issuer match happens here, so no generated-filter shape beyond
	// the single-field form is assumed.
	for _, row := range out.CustomerInvoices {
		if row.Issuer == issuer {
			return row.ID, true, nil
		}
	}
	return "", false, nil
}

func (g *gqlStore) CreateInvoice(ctx context.Context, req InvoiceRequest) (string, error) {
	var out struct {
		CreateCustomerInvoices struct {
			ID string `json:"id"`
		} `json:"createCustomerInvoices"`
	}
	err := g.client.Mutation(ctx,
		`mutation($number: String!, $issuer: String!, $issue: String!, $due: String, $currency: String!, $total: Float!, $ubl: JSON, $ticket: UUID) {
			createCustomerInvoices(input: {number: $number, issuer: $issuer, issue_date: $issue, due_date: $due, currency: $currency, total: $total, ubl: $ubl, ticket_id: $ticket}) { id }
		}`,
		map[string]any{"number": req.Number, "issuer": req.Issuer, "issue": req.IssueDate,
			"due": nullIfEmpty(req.DueDate), "currency": req.Currency, "total": req.Total,
			"ubl": req.UBL, "ticket": nullIfEmpty(req.TicketID)}, &out)
	if err != nil {
		return "", err
	}
	return out.CreateCustomerInvoices.ID, nil
}

// TrialBalance reads posted lines for the period and aggregates per
// account. Lines arrive as the stored JSONB; rows that fail to decode
// are reported, never silently skipped — a trial balance that drops
// lines is worse than one that errors.
func (g *gqlStore) TrialBalance(ctx context.Context, period string) ([]AccountBalance, error) {
	var out struct {
		JournalEntries []struct {
			Lines json.RawMessage `json:"lines"`
		} `json:"journalEntries"`
	}
	err := g.client.Mutation(ctx,
		`query($period: String!) { journalEntries(filter:{period:{_eq:$period}}, limit:500){ lines } }`,
		map[string]any{"period": period}, &out)
	if err != nil {
		return nil, err
	}
	byAccount := map[string]*AccountBalance{}
	order := []string{}
	for i, row := range out.JournalEntries {
		var lines []Line
		if err := json.Unmarshal(row.Lines, &lines); err != nil {
			return nil, fmt.Errorf("entry %d lines do not decode: %w", i, err)
		}
		for _, l := range lines {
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
		ab := *byAccount[name]
		ab.Debit = float64(toCents(ab.Debit)) / 100
		ab.Credit = float64(toCents(ab.Credit)) / 100
		rows = append(rows, ab)
	}
	return rows, nil
}

func (g *gqlStore) GetInvoice(ctx context.Context, id string) (map[string]any, error) {

	var out struct {
		CustomerInvoices []map[string]any `json:"customerInvoices"`
	}
	err := g.client.Mutation(ctx,
		`query($id: UUID!) { customerInvoices(filter:{id:{_eq:$id}}, limit:1){ id number issuer total status } }`,
		map[string]any{"id": id}, &out)
	if err != nil {
		return nil, err
	}
	if len(out.CustomerInvoices) == 0 {
		return nil, nil
	}
	return out.CustomerInvoices[0], nil
}

func (g *gqlStore) RecentEntries(ctx context.Context, account string, limit int) ([]LedgerLine, error) {
	// v1 scaffold returns no posted lines until the follow-up wires the
	// entry-lines read against the live schema; reconcile then reports
	// every statement line as an exception, which is the honest
	// fail-visible behavior, never a silent match.
	_ = ctx
	_ = account
	_ = limit
	return nil, nil
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ---- Accounts payable --------------------------------------------------

// BillLineItem is one vendor charge; amounts are non-negative charges
// (credits arrive as separate adjustment bills, never negative lines,
// so a sign error reads as a validation failure instead of a quiet net).
type BillLineItem struct {
	Description string  `json:"description"`
	Amount      float64 `json:"amount"`
}

// BillRequest is one call to `ap.bills.create`. Number+Vendor is the
// natural key: the same vendor bill arriving twice (relay retry, double
// submit) returns the original instead of double-paying.
type BillRequest struct {
	Number    string          `json:"number"`
	Vendor    string          `json:"vendor"`
	IssueDate string          `json:"issue_date"`
	DueDate   string          `json:"due_date,omitempty"`
	Currency  string          `json:"currency"`
	Lines     []BillLineItem  `json:"lines"`
	Total     float64         `json:"total"`
	UBL       json.RawMessage `json:"ubl,omitempty"`
	TicketID  string          `json:"ticket_id,omitempty"`
}

func checkBill(req BillRequest) error {
	if strings.TrimSpace(req.Number) == "" || strings.TrimSpace(req.Vendor) == "" {
		return fmt.Errorf("ap.bills.create: number and vendor are required (the natural key)")
	}
	if len(req.Lines) == 0 {
		return fmt.Errorf("ap.bills.create: no lines")
	}
	if err := checkCurrency(req.Currency, "ap.bills.create"); err != nil {
		return err
	}
	var sum int64
	for i, l := range req.Lines {
		if strings.TrimSpace(l.Description) == "" {
			return fmt.Errorf("ap.bills.create: line %d has no description", i)
		}
		if l.Amount < 0 {
			return fmt.Errorf("ap.bills.create: line %d is negative (credits are separate adjustment bills)", i)
		}
		sum += toCents(l.Amount)
	}
	if sum != toCents(req.Total) {
		return fmt.Errorf("ap.bills.create: total %v does not equal lines sum", req.Total)
	}
	return nil
}

func statusOf(row map[string]any) string {
	s, _ := row["status"].(string)
	return s
}

func (s *server) createBill(ctx context.Context, body []byte) ([]byte, error) {
	var req BillRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("ap.bills.create: malformed request: %w", err)
	}
	if err := checkBill(req); err != nil {
		return nil, err
	}
	if id, found, err := s.store.FindBill(ctx, req.Number, req.Vendor); err != nil {
		return nil, fmt.Errorf("ap.bills.create: idempotency lookup: %w", err)
	} else if found {
		return json.Marshal(map[string]any{"bill_id": id, "duplicate": true})
	}
	id, err := s.store.CreateBill(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("ap.bills.create: %w", err)
	}
	return json.Marshal(map[string]any{"bill_id": id})
}

func (s *server) approveBill(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		BillID string `json:"bill_id"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("ap.bills.approve: malformed request: %w", err)
	}
	if strings.TrimSpace(req.BillID) == "" {
		return nil, fmt.Errorf("ap.bills.approve: bill_id is required")
	}
	row, err := s.store.GetBill(ctx, req.BillID)
	if err != nil {
		return nil, fmt.Errorf("ap.bills.approve: %w", err)
	}
	if row == nil {
		return nil, fmt.Errorf("ap.bills.approve: not found")
	}
	// Status transitions are enforced here, against the row just read:
	// only a draft approves. The check-then-set races under true
	// concurrency; the follow-up adds a conditional write once live-server
	// shapes are verified, and until then double-approval is idempotent
	// (approving an approved bill is a no-op success, never an error).
	switch statusOf(row) {
	case "draft":
		if err := s.store.SetBillStatus(ctx, req.BillID, "approved"); err != nil {
			return nil, fmt.Errorf("ap.bills.approve: %w", err)
		}
		return json.Marshal(map[string]any{"bill_id": req.BillID, "status": "approved"})
	case "approved":
		return json.Marshal(map[string]any{"bill_id": req.BillID, "status": "approved", "duplicate": true})
	default:
		return nil, fmt.Errorf("ap.bills.approve: bill is %q, only a draft approves", statusOf(row))
	}
}

// ---- Foreign exchange --------------------------------------------------

// FXBalance is one foreign-currency position to revalue: the amount in
// foreign currency plus its currently booked base-currency value. Both
// are required — without the booked basis there is no gain to recognize,
// and inventing one would fabricate profit.
type FXBalance struct {
	Account    string  `json:"account"`
	Currency   string  `json:"currency"`
	Amount     float64 `json:"amount"`
	BookedBase float64 `json:"booked_base"`
}

// FXRequest revalues foreign positions at period rates. Rates map CUR to
// foreign units per one base unit (USD->EUR 0.92 style). Every currency
// posts exactly one balancing entry keyed fx-<period>-<cur>, so a relay
// retry replays to duplicate:true instead of double-booking the gain.
type FXRequest struct {
	Period   string             `json:"period"`
	Base     string             `json:"base"`
	Balances []FXBalance        `json:"balances"`
	Rates    map[string]float64 `json:"rates"`
}

type FXAdjustment struct {
	Currency string  `json:"currency"`
	Amount   float64 `json:"amount"`
	BaseNow  float64 `json:"base_now"`
	Booked   float64 `json:"booked"`
	GainLoss float64 `json:"gain_loss"`
	EntryID  string  `json:"entry_id"`
}

// fxGainAccount and fxOffsetAccount are conventional labels the operator
// maps into their chart; they are constants here so every revaluation
// lands in the same two accounts, reviewable in one place.
const (
	fxGainAccount   = "FX Gain/Loss"
	fxOffsetAccount = "Currency Translation"
)

func (s *server) revalue(ctx context.Context, body []byte) ([]byte, error) {
	var req FXRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("fx.revalue: malformed request: %w", err)
	}
	if strings.TrimSpace(req.Period) == "" {
		return nil, fmt.Errorf("fx.revalue: period is required (YYYY-MM)")
	}
	if err := checkCurrency(req.Base, "fx.revalue"); err != nil {
		return nil, err
	}
	if len(req.Balances) == 0 {
		return json.Marshal(map[string]any{"adjustments": []any{}})
	}
	var postedBy string
	if id, ok := plugin.IdentityFromContext(ctx); ok {
		postedBy = id.UserID
	}
	adjustments := []FXAdjustment{}
	for _, b := range req.Balances {
		if err := checkCurrency(b.Currency, "fx.revalue"); err != nil {
			return nil, err
		}
		if b.Currency == req.Base {
			continue // base positions need no revaluation
		}
		rate, ok := req.Rates[b.Currency]
		if !ok || rate <= 0 {
			return nil, fmt.Errorf("fx.revalue: no positive rate for %s", b.Currency)
		}
		baseNow := float64(toCents(b.Amount/rate)) / 100
		gain := math.Round((baseNow-b.BookedBase)*100) / 100
		key := fmt.Sprintf("fx-%s-%s", req.Period, b.Currency)
		if id, found, err := s.store.FindEntryByKey(ctx, key); err != nil {
			return nil, fmt.Errorf("fx.revalue: idempotency lookup: %w", err)
		} else if found {
			adjustments = append(adjustments, FXAdjustment{b.Currency, b.Amount, baseNow, b.BookedBase, gain, id})
			continue
		}
		gainCents := toCents(gain)
		var lines []Line
		switch {
		case gainCents > 0:
			lines = []Line{{Account: fxOffsetAccount, Debit: gain}, {Account: fxGainAccount, Credit: gain}}
		case gainCents < 0:
			loss := -gain
			lines = []Line{{Account: fxGainAccount, Debit: loss}, {Account: fxOffsetAccount, Credit: loss}}
		default:
			adjustments = append(adjustments, FXAdjustment{b.Currency, b.Amount, baseNow, b.BookedBase, 0, ""})
			continue // no movement, no entry: a zero-value post is noise
		}
		id, err := s.store.PostEntry(ctx, PostRequest{
			Memo:   fmt.Sprintf("FX revaluation %s %s", req.Period, b.Currency),
			Period: req.Period, Lines: lines, Key: key,
		}, postedBy)
		if err != nil {
			return nil, fmt.Errorf("fx.revalue: %w", err)
		}
		adjustments = append(adjustments, FXAdjustment{b.Currency, b.Amount, baseNow, b.BookedBase, gain, id})
	}
	return json.Marshal(map[string]any{"adjustments": adjustments})
}

// ---- Expenses ----------------------------------------------------------

// ExpenseLineItem is one claimed line. Amounts are strictly positive: a
// zero line is a caller bug, and credits arrive as separate adjustment
// reports, never negative lines (same rule as bills).
type ExpenseLineItem struct {
	Description string  `json:"description"`
	Amount      float64 `json:"amount"`
	Category    string  `json:"category,omitempty"`
}

// ExpenseRequest is one call to `expenses.submit`. Employee+Period is the
// natural key: one report per person per period, amended by resubmission
// flow in the follow-up, never by silent duplicates.
type ExpenseRequest struct {
	Employee string            `json:"employee"`
	Period   string            `json:"period"`
	Lines    []ExpenseLineItem `json:"lines"`
	Total    float64           `json:"total"`
	TicketID string            `json:"ticket_id,omitempty"`
}

func checkExpense(req ExpenseRequest) error {
	if strings.TrimSpace(req.Employee) == "" || strings.TrimSpace(req.Period) == "" {
		return fmt.Errorf("expenses.submit: employee and period are required (the natural key)")
	}
	if len(req.Lines) == 0 {
		return fmt.Errorf("expenses.submit: no lines")
	}
	var sum int64
	for i, l := range req.Lines {
		if strings.TrimSpace(l.Description) == "" {
			return fmt.Errorf("expenses.submit: line %d has no description", i)
		}
		if l.Amount <= 0 {
			return fmt.Errorf("expenses.submit: line %d is not positive", i)
		}
		sum += toCents(l.Amount)
	}
	if sum != toCents(req.Total) {
		return fmt.Errorf("expenses.submit: total %v does not equal lines sum", req.Total)
	}
	return nil
}

func (s *server) submitExpense(ctx context.Context, body []byte) ([]byte, error) {
	var req ExpenseRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("expenses.submit: malformed request: %w", err)
	}
	if err := checkExpense(req); err != nil {
		return nil, err
	}
	if id, found, err := s.store.FindExpenseReport(ctx, req.Employee, req.Period); err != nil {
		return nil, fmt.Errorf("expenses.submit: idempotency lookup: %w", err)
	} else if found {
		return json.Marshal(map[string]any{"report_id": id, "duplicate": true})
	}
	id, err := s.store.CreateExpenseReport(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("expenses.submit: %w", err)
	}
	return json.Marshal(map[string]any{"report_id": id})
}

// setExpenseStatus is the shared approve/reject core: only a submitted
// report moves, and rejection requires the reason the employee will read.
func (s *server) setExpenseStatus(ctx context.Context, body []byte, want, verb string) ([]byte, error) {
	var req struct {
		ReportID string `json:"report_id"`
		Reason   string `json:"reason,omitempty"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("%s: malformed request: %w", verb, err)
	}
	if strings.TrimSpace(req.ReportID) == "" {
		return nil, fmt.Errorf("%s: report_id is required", verb)
	}
	row, err := s.store.GetExpenseReport(ctx, req.ReportID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", verb, err)
	}
	if row == nil {
		return nil, fmt.Errorf("%s: not found", verb)
	}
	switch statusOf(row) {
	case "submitted":
		if want == "rejected" && strings.TrimSpace(req.Reason) == "" {
			return nil, fmt.Errorf("expenses.reject: reason is required (the employee reads it)")
		}
		if err := s.store.SetExpenseStatus(ctx, req.ReportID, want); err != nil {
			return nil, fmt.Errorf("%s: %w", verb, err)
		}
		return json.Marshal(map[string]any{"report_id": req.ReportID, "status": want})
	case want:
		return json.Marshal(map[string]any{"report_id": req.ReportID, "status": want, "duplicate": true})
	default:
		return nil, fmt.Errorf("%s: report is %q, only a submitted report moves", verb, statusOf(row))
	}
}

func (s *server) approveExpense(ctx context.Context, body []byte) ([]byte, error) {
	return s.setExpenseStatus(ctx, body, "approved", "expenses.approve")
}

func (s *server) rejectExpense(ctx context.Context, body []byte) ([]byte, error) {
	return s.setExpenseStatus(ctx, body, "rejected", "expenses.reject")
}

// ---- GraphQL store: bills and expenses ---------------------------------

func (g *gqlStore) FindBill(ctx context.Context, number, vendor string) (string, bool, error) {
	var out struct {
		VendorBills []struct {
			ID     string `json:"id"`
			Vendor string `json:"vendor"`
		} `json:"vendorBills"`
	}
	err := g.client.Mutation(ctx,
		`query($number: String!) { vendorBills(filter:{number:{_eq:$number}}, limit:10){ id vendor } }`,
		map[string]any{"number": number}, &out)
	if err != nil {
		return "", false, err
	}
	for _, row := range out.VendorBills {
		if row.Vendor == vendor {
			return row.ID, true, nil
		}
	}
	return "", false, nil
}

func (g *gqlStore) CreateBill(ctx context.Context, req BillRequest) (string, error) {
	lines, _ := json.Marshal(req.Lines)
	var out struct {
		CreateVendorBills struct {
			ID string `json:"id"`
		} `json:"createVendorBills"`
	}
	err := g.client.Mutation(ctx,
		`mutation($number: String!, $vendor: String!, $issue: String!, $due: String, $currency: String!, $total: Float!, $lines: JSON!, $ubl: JSON, $ticket: UUID) {
			createVendorBills(input: {number: $number, vendor: $vendor, issue_date: $issue, due_date: $due, currency: $currency, total: $total, lines: $lines, ubl: $ubl, ticket_id: $ticket}) { id }
		}`,
		map[string]any{"number": req.Number, "vendor": req.Vendor, "issue": req.IssueDate,
			"due": nullIfEmpty(req.DueDate), "currency": req.Currency, "total": req.Total,
			"lines": json.RawMessage(lines), "ubl": req.UBL, "ticket": nullIfEmpty(req.TicketID)}, &out)
	if err != nil {
		return "", err
	}
	return out.CreateVendorBills.ID, nil
}

func (g *gqlStore) GetBill(ctx context.Context, id string) (map[string]any, error) {
	var out struct {
		VendorBills []map[string]any `json:"vendorBills"`
	}
	err := g.client.Mutation(ctx,
		`query($id: UUID!) { vendorBills(filter:{id:{_eq:$id}}, limit:1){ id number vendor total status } }`,
		map[string]any{"id": id}, &out)
	if err != nil {
		return nil, err
	}
	if len(out.VendorBills) == 0 {
		return nil, nil
	}
	return out.VendorBills[0], nil
}

func (g *gqlStore) SetBillStatus(ctx context.Context, id, status string) error {
	var out struct {
		UpdateVendorBills struct {
			ID string `json:"id"`
		} `json:"updateVendorBills"`
	}
	return g.client.Mutation(ctx,
		`mutation($id: UUID!, $status: String!) { updateVendorBills(id: $id, input: {status: $status}) { id } }`,
		map[string]any{"id": id, "status": status}, &out)
}

func (g *gqlStore) FindExpenseReport(ctx context.Context, employee, period string) (string, bool, error) {
	var out struct {
		ExpenseReports []struct {
			ID       string `json:"id"`
			Employee string `json:"employee"`
			Period   string `json:"period"`
		} `json:"expenseReports"`
	}
	err := g.client.Mutation(ctx,
		`query($employee: String!) { expenseReports(filter:{employee:{_eq:$employee}}, limit:20){ id employee period } }`,
		map[string]any{"employee": employee}, &out)
	if err != nil {
		return "", false, err
	}
	for _, row := range out.ExpenseReports {
		if row.Employee == employee && row.Period == period {
			return row.ID, true, nil
		}
	}
	return "", false, nil
}

func (g *gqlStore) CreateExpenseReport(ctx context.Context, req ExpenseRequest) (string, error) {
	lines, _ := json.Marshal(req.Lines)
	var out struct {
		CreateExpenseReports struct {
			ID string `json:"id"`
		} `json:"createExpenseReports"`
	}
	err := g.client.Mutation(ctx,
		`mutation($employee: String!, $period: String!, $lines: JSON!, $total: Float!, $ticket: UUID) {
			createExpenseReports(input: {employee: $employee, period: $period, lines: $lines, total: $total, ticket_id: $ticket}) { id }
		}`,
		map[string]any{"employee": req.Employee, "period": req.Period,
			"lines": json.RawMessage(lines), "total": req.Total,
			"ticket": nullIfEmpty(req.TicketID)}, &out)
	if err != nil {
		return "", err
	}
	return out.CreateExpenseReports.ID, nil
}

func (g *gqlStore) GetExpenseReport(ctx context.Context, id string) (map[string]any, error) {
	var out struct {
		ExpenseReports []map[string]any `json:"expenseReports"`
	}
	err := g.client.Mutation(ctx,
		`query($id: UUID!) { expenseReports(filter:{id:{_eq:$id}}, limit:1){ id employee period total status } }`,
		map[string]any{"id": id}, &out)
	if err != nil {
		return nil, err
	}
	if len(out.ExpenseReports) == 0 {
		return nil, nil
	}
	return out.ExpenseReports[0], nil
}

func (g *gqlStore) SetExpenseStatus(ctx context.Context, id, status string) error {
	var out struct {
		UpdateExpenseReports struct {
			ID string `json:"id"`
		} `json:"updateExpenseReports"`
	}
	return g.client.Mutation(ctx,
		`mutation($id: UUID!, $status: String!) { updateExpenseReports(id: $id, input: {status: $status}) { id } }`,
		map[string]any{"id": id, "status": status}, &out)
}
