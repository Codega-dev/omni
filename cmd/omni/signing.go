package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/oauth2"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
)

// Codes the /auth/sign/ routes answer, in a JSON body or as the signing_error
// of a redirect. The codes a presented proof can be refused with are
// engine.CodeProof*.
const (
	codeSignNotAllowed  = "SIGNING_NOT_ALLOWED"       // not a person's own session or API key
	codeSignBadRequest  = "SIGNING_BAD_REQUEST"       // malformed body, connection or redirect
	codeSignCode        = "SIGNING_CODE_INVALID"      // wrong, expired or spent email code
	codeSignIdentity    = "SIGNING_IDENTITY_MISMATCH" // signed in as somebody else, or as nobody known
	codeSignNotFresh    = "SIGNING_NOT_FRESH"         // the provider did not prove a fresh sign-in
	codeSignDeclined    = "SIGNING_DECLINED"          // the provider ended the flow with an error
	codeSignFailed      = "SIGNING_FAILED"            // anything else; retry
	codeSignUnavailable = "SIGNING_UNAVAILABLE"       // no auth plugin, or one too old for this
)

// useEmailCode is appended to every refusal the email code would get past.
const useEmailCode = "; use the email code instead"

// signPurpose marks an oauthState that belongs to a signing flow.
const signPurpose = "sign"

// signFlowTTL bounds an OIDC signing flow from the redirect to the provider
// until its callback; signTicketTTL bounds opening the begin URL.
const (
	signFlowTTL   = 10 * time.Minute
	signTicketTTL = 2 * time.Minute
)

// signingAccount is what a signing flow reads of its account, at that moment.
type signingAccount struct {
	Email   string
	Kind    string
	Version int
}

// signingStore is the persistence the signing flow needs.
type signingStore interface {
	// account reads a live account; a disabled or deleted one is an error.
	account(ctx context.Context, userID string) (signingAccount, error)
	// linkedUser is the account already linked to a provider identity, or
	// "". It only reads: a signing flow never links or creates.
	linkedUser(ctx context.Context, provider, subject string) (string, error)
	// consumeProof records a proof as used and reports whether this call was
	// the first to do so.
	consumeProof(ctx context.Context, userID, proofID string) (bool, error)
}

// pgSigningStore is the Postgres signingStore.
type pgSigningStore struct{ db adminAuditDB }

func (s pgSigningStore) account(ctx context.Context, userID string) (signingAccount, error) {
	var a signingAccount
	var err error
	if a.Version, err = accountState(ctx, s.db, userID); err != nil {
		return signingAccount{}, err
	}
	if err := s.db.QueryRow(ctx, `SELECT email, kind FROM users WHERE id = $1::uuid`, userID).Scan(&a.Email, &a.Kind); err != nil {
		return signingAccount{}, fmt.Errorf("signing: account lookup: %w", err)
	}
	return a, nil
}

func (s pgSigningStore) linkedUser(ctx context.Context, provider, subject string) (string, error) {
	var id string
	err := s.db.QueryRow(ctx,
		`SELECT user_id::text FROM oauthidentities WHERE provider = $1 AND subject = $2`, provider, subject).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("signing: identity lookup: %w", err)
	}
	return id, nil
}

// consumeProof inserts the proof's id into the idempotency ledger
// (IdempotencyKeys), which already is the shared record of things that may
// happen once. The primary key makes exactly one of any number of concurrent
// inserts, from any server process, affect a row. The key cannot meet a
// client's: those begin with a user id.
func (s pgSigningStore) consumeProof(ctx context.Context, userID, proofID string) (bool, error) {
	tag, err := s.db.Exec(ctx,
		`INSERT INTO idempotencykeys (key, user_id, operation, result, created_at)
		      VALUES ($1, $2::uuid, 'signing.proof', '{}'::jsonb, now())
		 ON CONFLICT (key) DO NOTHING`,
		"signing-proof:"+proofID, userID)
	if err != nil {
		return false, fmt.Errorf("signing: record proof use: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// signingHandler runs the fresh sign-in a signed-in person completes before
// doing something in their own name, mints the signing proof it ends in, and
// redeems that proof beside a plugin invoke (engine.PluginHTTPHandler.Redeem).
//
// **invariant:** a proof is minted only by completing a fresh authentication,
// and only for the account that started the flow. An identity that belongs to
// another account, or to none, is refused; nothing here links or creates one.
// **invariant:** a proof is redeemed at most once, for at most auth.SigningTTL
// after the sign-in, by the person it names, on their own session or API key.
// A use that cannot be recorded is refused.
// **invariant:** every mint, use and refusal leaves a trail row, and none of
// them holds the proof or the code.
type signingHandler struct {
	store    signingStore
	issuer   *auth.Issuer
	dispatch *engine.PluginRouter
	oidc     *oidcHandler // nil when browser sign-in is not configured
	auditDB  adminAuditDB
	log      *slog.Logger
	now      func() time.Time
}

// signingPerson reports whether u is a person on their own credential: never
// a plugin or service account, nor a delegated, OAuth or app token.
func signingPerson(u auth.User) bool {
	return u.ID != "" && u.Kind == "human" && u.Agent() == "" && u.Client == "" && u.Audience == "" && u.GroupBound == ""
}

// start resolves the caller of an authenticated /auth/sign/ route to their
// live account, or answers the refusal.
func (s *signingHandler) start(w http.ResponseWriter, r *http.Request) (string, signingAccount, bool) {
	u, _ := auth.UserFromContext(r.Context())
	if !signingPerson(u) {
		s.refuseMint(r, u.ID, u.Kind, "signing is for a person on their own sign-in")
		signError(w, http.StatusForbidden, codeSignNotAllowed, "only a signed-in person can confirm it is them")
		return "", signingAccount{}, false
	}
	a, err := s.store.account(r.Context(), u.ID)
	if err != nil || a.Kind != "human" {
		s.log.Warn("signing: account not usable", "user", u.ID, "err", err)
		s.refuseMint(r, u.ID, u.Kind, "account not usable")
		signError(w, http.StatusForbidden, codeSignNotAllowed, "this account cannot sign")
		return "", signingAccount{}, false
	}
	return u.ID, a, true
}

// refuseMint records a fresh sign-in that ended without a proof.
func (s *signingHandler) refuseMint(r *http.Request, userID, kind, reason string) {
	auditAdmin(r.Context(), s.auditDB, s.log, adminAuditEvent{Action: "signing.proof.mint", ResourceType: "users", ResourceID: userID, Result: "denied", Message: reason, Source: "auth", RequestIP: r.RemoteAddr, ActorID: userID, ActorKind: kind})
}

// mint issues the proof for a completed sign-in and records it.
func (s *signingHandler) mint(r *http.Request, userID string, a signingAccount, at time.Time, method string) (string, auth.SigningProof, error) {
	token, p, err := s.issuer.IssueSigningProof(auth.User{ID: userID, Kind: a.Kind, PermissionVersion: a.Version}, at, method, s.now())
	if err != nil {
		return "", auth.SigningProof{}, err
	}
	auditAdmin(r.Context(), s.auditDB, s.log, adminAuditEvent{Action: "signing.proof.mint", ResourceType: "users", ResourceID: userID, Message: "fresh sign-in by " + method + "; proof id " + p.ID, Source: "auth", RequestIP: r.RemoteAddr, ActorID: userID, ActorKind: a.Kind})
	return token, p, nil
}

// redeem verifies proof for caller, uses it up, and returns the sign-in to
// vouch for. Everything that can refuse a proof runs before it is used up, so
// someone else presenting a proof cannot spend it.
func (s *signingHandler) redeem(ctx context.Context, caller auth.User, proof, remoteAddr string) (engine.SignIn, error) {
	var proofID string
	refuse := func(code, msg string) (engine.SignIn, error) {
		note := code
		if proofID != "" {
			note += "; proof id " + proofID
		}
		auditAdmin(ctx, s.auditDB, s.log, adminAuditEvent{Action: "signing.proof.use", ResourceType: "users", ResourceID: caller.ID, Result: "denied", Message: note, Source: "auth", RequestIP: remoteAddr, ActorID: caller.ID, ActorKind: caller.Kind})
		return engine.SignIn{}, &engine.SigningProofError{Code: code, Message: msg}
	}
	if !signingPerson(caller) {
		return refuse(engine.CodeProofForeign, "a signing proof works only for the person it belongs to, on their own sign-in")
	}
	p, err := s.issuer.VerifySigningProof(proof, s.now())
	switch {
	case errors.Is(err, auth.ErrProofExpired):
		return refuse(engine.CodeProofExpired, "the signing proof has expired; sign in again")
	case err != nil:
		return refuse(engine.CodeProofInvalid, "the signing proof is not valid; sign in again")
	}
	proofID = p.ID
	if p.UserID != caller.ID {
		return refuse(engine.CodeProofForeign, "the signing proof belongs to another account")
	}
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	a, err := s.store.account(dctx, caller.ID)
	switch {
	case errors.Is(err, errAccountDisabled), errors.Is(err, errAccountGone):
		return refuse(engine.CodeProofInvalid, "this account cannot sign")
	case err != nil:
		s.log.Error("signing: account check failed", "err", err)
		return refuse(engine.CodeProofUnavailable, "the signing proof could not be checked; try again")
	case a.Version != p.PermissionVersion:
		return refuse(engine.CodeProofInvalid, "the account changed since the signing proof was made; sign in again")
	}
	first, err := s.store.consumeProof(dctx, caller.ID, p.ID)
	if err != nil {
		s.log.Error("signing: proof use not recorded", "err", err)
		return refuse(engine.CodeProofUnavailable, "the signing proof could not be recorded as used; try again")
	}
	if !first {
		return refuse(engine.CodeProofUsed, "the signing proof was already used; sign in again")
	}
	auditAdmin(ctx, s.auditDB, s.log, adminAuditEvent{Action: "signing.proof.use", ResourceType: "users", ResourceID: caller.ID, Message: "proof id " + p.ID, Source: "auth", RequestIP: remoteAddr, ActorID: caller.ID, ActorKind: caller.Kind})
	return engine.SignIn{Time: p.AuthTime, Method: p.Method}, nil
}

// --- Email code ---

// call dispatches one request to the auth plugin as the server.
func (s *signingHandler) call(ctx context.Context, handler string, req map[string]any) (json.RawMessage, error) {
	if s.dispatch == nil {
		return nil, engine.ErrNoHandler
	}
	body, _ := json.Marshal(req)
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return s.dispatch.Dispatch(dctx, handler, pluginproto.ServerIdentity(), pluginproto.UnlimitedQuota(), pluginproto.UnlimitedQuota(), body)
}

// emailStart serves POST /auth/sign/email/start: it sends a signing code to
// the caller's own stored address. The request body is never read, so no
// client can name another address.
func (s *signingHandler) emailStart(w http.ResponseWriter, r *http.Request) {
	_, a, ok := s.start(w, r)
	if !ok {
		return
	}
	_, err := s.call(r.Context(), "auth.email.sign.start", map[string]any{"email": a.Email})
	switch {
	case isPluginAbsent(err):
		signError(w, http.StatusServiceUnavailable, codeSignUnavailable, "signing by email code is not available on this server")
	case pluginErrorCode(err) == pluginproto.CodeRateLimited:
		w.Header().Set("Retry-After", "60")
		signError(w, http.StatusTooManyRequests, pluginproto.CodeRateLimited, "too many codes were sent to your address; try again later")
	case err != nil:
		s.log.Warn("signing: auth.email.sign.start failed", "err", err)
		signError(w, http.StatusBadGateway, codeSignFailed, "the code could not be sent")
	default:
		signJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// emailComplete serves POST /auth/sign/email/complete {code}: it checks the
// code against the caller's own stored address and answers the proof.
func (s *signingHandler) emailComplete(w http.ResponseWriter, r *http.Request) {
	userID, a, ok := s.start(w, r)
	if !ok {
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		signError(w, http.StatusBadRequest, codeSignBadRequest, "malformed request")
		return
	}
	raw, err := s.call(r.Context(), "auth.email.sign.complete", map[string]any{"email": a.Email, "code": req.Code})
	switch {
	case isPluginAbsent(err):
		signError(w, http.StatusServiceUnavailable, codeSignUnavailable, "signing by email code is not available on this server")
		return
	case pluginErrorCode(err) == pluginproto.CodeNotAllowed:
		s.refuseMint(r, userID, a.Kind, "email code refused")
		signError(w, http.StatusForbidden, codeSignCode, "the code is wrong or has expired")
		return
	case err != nil:
		s.log.Warn("signing: auth.email.sign.complete failed", "err", err)
		s.refuseMint(r, userID, a.Kind, "email code not checked")
		signError(w, http.StatusBadGateway, codeSignFailed, "the code could not be checked")
		return
	}
	// The plugin says which address it proved and for what; anything but this
	// account's address for signing is not a proof of this person.
	var out struct {
		Email   string `json:"email"`
		Purpose string `json:"purpose"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Purpose != signPurpose || out.Email != normalizeEmail(a.Email) {
		s.refuseMint(r, userID, a.Kind, "auth plugin did not confirm a signing code")
		signError(w, http.StatusBadGateway, codeSignFailed, "the code could not be checked")
		return
	}
	token, p, err := s.mint(r, userID, a, s.now(), auth.SignInEmail)
	if err != nil {
		s.log.Error("signing: mint failed", "err", err)
		s.refuseMint(r, userID, a.Kind, "proof not minted")
		signError(w, http.StatusInternalServerError, codeSignFailed, "internal error")
		return
	}
	signJSON(w, http.StatusOK, map[string]any{"proof": token, "expires_at": p.ExpiresAt.UTC().Format(time.RFC3339), "auth_method": p.Method})
}

// --- OIDC ---

// signTicket carries an authenticated start into the browser that runs the
// flow, which holds no credential of its own. It grants nothing: whoever opens
// it must still sign in as the account it names.
type signTicket struct {
	Kind       string `json:"k"` // always "sign-ticket": the same key seals other payloads
	UserID     string `json:"u"`
	Version    int    `json:"n"`
	Connection string `json:"c"`
	Redirect   string `json:"to"`
	Expires    int64  `json:"x"`
}

const signTicketKind = "sign-ticket"

// oidcStart serves POST /auth/sign/oidc/start {connection, redirect}: it
// answers the {url} to open in a browser. redirect follows the sign-in rules
// (redirectAllowed) and receives signing_proof or signing_error.
func (s *signingHandler) oidcStart(w http.ResponseWriter, r *http.Request) {
	userID, a, ok := s.start(w, r)
	if !ok {
		return
	}
	var req struct {
		Connection string `json:"connection"`
		Redirect   string `json:"redirect"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		signError(w, http.StatusBadRequest, codeSignBadRequest, "malformed request")
		return
	}
	if req.Redirect == oauthContinuePath || strings.Contains(req.Redirect, "#") || !s.oidc.redirectAllowed(req.Redirect) {
		signError(w, http.StatusBadRequest, codeSignBadRequest, "redirect not allowed")
		return
	}
	name := strings.ToLower(strings.TrimSpace(req.Connection))
	// Only a plugin connection can prove a fresh sign-in; the deprecated env
	// providers report no auth_time.
	if !s.oidc.servesPlugin(r.Context(), name) {
		signError(w, http.StatusServiceUnavailable, codeSignUnavailable, "this sign-in cannot confirm it is you"+useEmailCode)
		return
	}
	payload, _ := json.Marshal(signTicket{Kind: signTicketKind, UserID: userID, Version: a.Version, Connection: name,
		Redirect: req.Redirect, Expires: s.now().Add(signTicketTTL).Unix()})
	signJSON(w, http.StatusOK, map[string]any{"url": s.oidc.redirectBase + "/auth/sign/oidc/begin?ticket=" + url.QueryEscape(s.oidc.sealBytes(payload))})
}

// oidcBegin serves GET /auth/sign/oidc/begin: the browser's first step. It
// seals the flow into the sign-in state cookie and redirects to the provider,
// asking it to authenticate the person again.
func (s *signingHandler) oidcBegin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	var t signTicket
	payload, ok := s.oidc.openBytes(r.URL.Query().Get("ticket"))
	if !ok || json.Unmarshal(payload, &t) != nil || t.Kind != signTicketKind || s.now().Unix() >= t.Expires {
		http.Error(w, "this link has expired; start again", http.StatusBadRequest)
		return
	}
	st := oauthState{State: randToken(), Verifier: oauth2.GenerateVerifier(), Redirect: t.Redirect,
		Purpose: signPurpose, UserID: t.UserID, Version: t.Version, Connection: t.Connection, Started: s.now().Unix()}
	u, err := s.oidc.beginPluginFlow(r.Context(), t.Connection, st.State, st.Verifier, s.oidc.callbackRedirectURL(t.Connection), true)
	if err == nil && !asksForFreshSignIn(u) {
		// An auth plugin from before signing ignores the request for a fresh
		// sign-in and answers an ordinary login URL.
		err = errors.New("the auth plugin did not ask for a fresh sign-in")
	}
	if err != nil {
		s.log.Warn("signing: auth.oidc.begin failed", "connection", t.Connection, "err", err)
		s.refuseMint(r, t.UserID, "human", "provider cannot be asked for a fresh sign-in")
		s.oidc.redirectSigning(w, r, t.Redirect, "signing_error", codeSignUnavailable)
		return
	}
	s.oidc.setSignInCookie(w, s.oidc.sealState(st), int(signFlowTTL.Seconds()))
	http.Redirect(w, r, u, http.StatusFound)
}

// asksForFreshSignIn reports whether a provider URL carries prompt=login and
// max_age=0.
func asksForFreshSignIn(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	q := u.Query()
	return q.Get("prompt") == "login" && q.Get("max_age") == "0"
}

// oidcCallback finishes a signing flow whose sealed state the sign-in callback
// has already verified. It never signs anyone in.
//
// **invariant:** a proof needs the provider's verified auth_time inside
// auth.SigningTTL. The round trip itself proves nothing: a provider may ignore
// the request and answer from an old session, and an older auth plugin reports
// no auth_time; both are refused.
func (s *signingHandler) oidcCallback(w http.ResponseWriter, r *http.Request, name string, st oauthState) {
	refuse := func(code, reason string) {
		s.refuseMint(r, st.UserID, "human", reason)
		s.oidc.redirectSigning(w, r, st.Redirect, "signing_error", code)
	}
	ctx := r.Context()
	if r.URL.Query().Get("error") != "" {
		refuse(codeSignDeclined, "provider ended the sign-in with an error")
		return
	}
	if name != st.Connection || s.now().Sub(time.Unix(st.Started, 0)) >= signFlowTTL {
		refuse(codeSignFailed, "signing flow expired or crossed connections")
		return
	}
	a, err := s.store.account(ctx, st.UserID)
	if err != nil || a.Kind != "human" || a.Version != st.Version {
		refuse(codeSignNotAllowed, "account not usable, or changed since the flow began")
		return
	}
	pid, err := s.oidc.completePluginFlow(ctx, name, r.URL.Query().Get("code"), st.Verifier, s.oidc.callbackRedirectURL(name))
	if err != nil || !pid.Verified {
		s.log.Warn("signing: auth.oidc.complete failed", "connection", name, "err", err)
		refuse(codeSignFailed, "provider sign-in not verified")
		return
	}
	provider := pid.Provider
	if strings.TrimSpace(provider) == "" {
		provider = name
	}
	owner, err := s.store.linkedUser(ctx, provider, pid.Subject)
	if err != nil {
		s.log.Error("signing: identity lookup failed", "err", err)
		refuse(codeSignFailed, "identity lookup failed")
		return
	}
	if owner != st.UserID {
		reason := "signed in as another account"
		if owner == "" {
			reason = "identity is linked to no account"
		}
		refuse(codeSignIdentity, reason)
		return
	}
	token, _, err := s.mint(r, st.UserID, a, time.Unix(pid.AuthTime, 0), auth.SignInOIDC)
	switch {
	case errors.Is(err, auth.ErrSignInNotFresh):
		refuse(codeSignNotFresh, "provider reported no fresh auth_time")
	case err != nil:
		s.log.Error("signing: mint failed", "err", err)
		refuse(codeSignFailed, "proof not minted")
	default:
		s.oidc.redirectSigning(w, r, st.Redirect, "signing_proof", token)
	}
}

// signState returns the state of the signing flow this callback belongs to;
// ok is false for an ordinary sign-in, and for anything unverified.
func (h *oidcHandler) signState(r *http.Request) (oauthState, bool) {
	cookie, err := r.Cookie(hostPrefixedCookie(h.redirectBase, stateCookie))
	if h.signing == nil || err != nil {
		return oauthState{}, false
	}
	st, ok := h.openState(cookie.Value)
	return st, ok && st.Purpose == signPurpose && stateMatches(st, r)
}

// redirectSigning returns the browser to a flow's redirect target with one
// result, carried as appendResult carries a sign-in token.
func (h *oidcHandler) redirectSigning(w http.ResponseWriter, r *http.Request, redirect, key, value string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, appendResult(h.redirectBase, redirect, key, value), http.StatusFound)
}

func signJSON(w http.ResponseWriter, status int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func signError(w http.ResponseWriter, status int, code, message string) {
	signJSON(w, status, map[string]any{"code": code, "message": message})
}
