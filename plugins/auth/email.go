package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"example.com/omni/plugin"
)

// defaultResendInterval is the minimum gap between two codes for one
// address. Without it the endpoint is a spam oracle via comms.send: every
// call burns one SMTP delivery. It is measured from the last code issued,
// not from a live challenge, so exhausting or expiring a code never
// unlocks an early resend. The interval is deliberately not
// operator-tunable: shorter only helps abusers, longer only annoys users
// who typo'd their address.
const defaultResendInterval = time.Minute

// The per-address budget bounds online guessing across codes. The attempt
// cap bounds one code; without a budget an attacker exhausts a code,
// requests the next, and keeps guessing indefinitely. With it an address
// takes at most maxFailuresPerWindow wrong codes per failureWindow, then
// refuses new codes and verifies until the oldest failure ages out. Like
// the resend interval these are not operator-tunable.
const (
	maxCodesPerWindow    = 3
	codeWindow           = time.Hour
	maxFailuresPerWindow = 15
	failureWindow        = 24 * time.Hour
	// sweepInterval paces the pass that drops expired challenges and
	// quiet addresses, so neither map grows without bound.
	sweepInterval = time.Minute
)

// What a code is for. A code verifies only under the purpose it was issued
// for; the budgets are per address, shared by all purposes.
const (
	purposeLogin = "login"
	purposeSign  = "sign" // confirms a signed-in person, never signs anyone in
)

// challenge is one outstanding OTP: only the SHA-256 hash persists (in
// the plugin's own store today, the AuthChallenges table once the
// fragment is approved). Plaintext codes live only in the send call.
type challenge struct {
	hash     string
	purpose  string // purposeLogin | purposeSign | "second_factor"
	attempts int
	expires  time.Time
}

// addressHistory is the per-address record that outlives individual
// challenges, so replacing, exhausting, or expiring a code never resets
// the budget. Both slices are oldest first and pruned to their windows.
type addressHistory struct {
	issued   []time.Time // codes issued inside codeWindow
	failures []time.Time // wrong codes inside failureWindow
}

// prune drops entries that have aged out of their windows.
func (h *addressHistory) prune(now time.Time) {
	h.issued = dropThrough(h.issued, now.Add(-codeWindow))
	h.failures = dropThrough(h.failures, now.Add(-failureWindow))
}

// locked reports whether the address has spent its failure budget, and
// how long until the oldest failure ages out and frees one slot.
func (h *addressHistory) locked(now time.Time) (bool, time.Duration) {
	if len(h.failures) < maxFailuresPerWindow {
		return false, 0
	}
	return true, h.failures[0].Add(failureWindow).Sub(now)
}

// dropThrough returns ts without its leading entries at or before cutoff.
func dropThrough(ts []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(ts) && !ts[i].After(cutoff) {
		i++
	}
	return ts[i:]
}

// challengeStore is the in-memory OTP store. Single-process and
// restart-volatile by design for v1: codes live <= 30 minutes, so a
// restart invalidates at most one code generation per in-flight login,
// and it keeps the skeleton free of a database until the fragment lands.
// A restart also clears the per-address budgets; the server's per-client
// limit on the sign-in routes is the bound that survives it. The store
// interface keeps the AuthChallenges migration a drop-in.
//
// **invariant:** an address never holds more than maxCodesPerWindow
// issues per codeWindow or maxFailuresPerWindow failures per
// failureWindow; issue and verify check and record under one lock.
type challengeStore struct {
	mu        sync.Mutex
	byMail    map[string]challenge       // keyed email|purpose
	history   map[string]*addressHistory // keyed email; shared across purposes
	maxAtt    int
	now       func() time.Time
	lastSweep time.Time
}

func newChallengeStore(maxAttempts int) *challengeStore {
	return &challengeStore{
		byMail:  map[string]challenge{},
		history: map[string]*addressHistory{},
		maxAtt:  maxAttempts,
		now:     time.Now,
	}
}

// issue creates (or replaces) the challenge for email and returns the
// plaintext code for the send path. It refuses without issuing when the
// address is locked, when its last code is younger than resendInterval,
// or when it has used its codes for the window. Codes are numeric,
// length 6..8.
func (s *challengeStore) issue(email, purpose string, length int, ttl, resendInterval time.Duration) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.sweepLocked(now)
	h := s.historyLocked(email, now)
	if locked, wait := h.locked(now); locked {
		return "", plugin.Refusef(plugin.CodeRateLimited, "email: too many wrong codes for this address; try again in %s", wait.Round(time.Second))
	}
	if n := len(h.issued); n > 0 {
		if wait := h.issued[n-1].Add(resendInterval).Sub(now); wait > 0 {
			return "", plugin.Refusef(plugin.CodeRateLimited, "email: code already sent; wait %s before requesting another", wait.Round(time.Second))
		}
	}
	if len(h.issued) >= maxCodesPerWindow {
		wait := h.issued[0].Add(codeWindow).Sub(now)
		return "", plugin.Refusef(plugin.CodeRateLimited, "email: too many codes requested for this address; try again in %s", wait.Round(time.Second))
	}
	code := numericCode(length)
	if code == "" {
		return "", fmt.Errorf("email: code generation failed")
	}
	h.issued = append(h.issued, now)
	s.byMail[email+"|"+purpose] = challenge{
		hash:    sha256Hex(code),
		purpose: purpose,
		expires: now.Add(ttl),
	}
	return code, nil
}

// verify checks code for email+purpose: constant-time compare, single-use
// (deleted on success AND on exhaustion/expiry), and each wrong code is
// charged to both the challenge and the address. A locked address fails
// every verify, even with the right code, until its failures age out.
func (s *challengeStore) verify(email, purpose, code string) bool {
	key := email + "|" + purpose
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.sweepLocked(now)
	ch, ok := s.byMail[key]
	if !ok {
		return false
	}
	if now.After(ch.expires) || ch.attempts >= s.maxAtt {
		delete(s.byMail, key)
		return false
	}
	h := s.historyLocked(email, now)
	if locked, _ := h.locked(now); locked {
		delete(s.byMail, key)
		return false
	}
	if subtle.ConstantTimeCompare([]byte(ch.hash), []byte(sha256Hex(strings.TrimSpace(code)))) != 1 {
		ch.attempts++
		h.failures = append(h.failures, now)
		if locked, _ := h.locked(now); locked || ch.attempts >= s.maxAtt {
			delete(s.byMail, key)
		} else {
			s.byMail[key] = ch
		}
		return false
	}
	delete(s.byMail, key)
	return true
}

// historyLocked returns email's history pruned to now, creating it on
// first use. The caller holds s.mu.
func (s *challengeStore) historyLocked(email string, now time.Time) *addressHistory {
	h := s.history[email]
	if h == nil {
		h = &addressHistory{}
		s.history[email] = h
	}
	h.prune(now)
	return h
}

// sweepLocked drops expired challenges and addresses with nothing left in
// either window, at most once per sweepInterval. The caller holds s.mu.
func (s *challengeStore) sweepLocked(now time.Time) {
	if now.Sub(s.lastSweep) < sweepInterval {
		return
	}
	s.lastSweep = now
	for key, ch := range s.byMail {
		if now.After(ch.expires) {
			delete(s.byMail, key)
		}
	}
	for email, h := range s.history {
		h.prune(now)
		if len(h.issued) == 0 && len(h.failures) == 0 {
			delete(s.history, email)
		}
	}
}

// numericCode returns a cryptographically random numeric string of length
// n. crypto/rand only — never math/rand for credentials.
func numericCode(n int) string {
	var sb strings.Builder
	for i := 0; i < n; i++ {
		d, err := rand.Int(rand.Reader, big.NewInt(10))
		if err != nil {
			// rand.Reader failing is a fatal environment fault; callers
			// treat "" as refuse-to-issue rather than a weak code.
			return ""
		}
		sb.WriteByte(byte('0' + d.Int64()))
	}
	return sb.String()
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// formatTTL renders a TTL for the message body ("10 minutes", "90 seconds")
// so the text agrees with AUTH_OTP_TTL instead of hardcoding it.
func formatTTL(d time.Duration) string {
	if m := int(d.Minutes()); time.Duration(m)*time.Minute == d && m >= 1 {
		if m == 1 {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", m)
	}
	if s := int(d.Seconds()); time.Duration(s)*time.Second == d && s >= 1 {
		if s == 1 {
			return "1 second"
		}
		return fmt.Sprintf("%d seconds", s)
	}
	return d.String()
}

// emailDriver is the ConnEmail driver: passwordless login by one-time
// code (and, later, the second-factor step reusing purpose="second_factor"
// with the 5-minute TTL). Sending goes through the comms plugin's
// reverse-RPC handler — this plugin never speaks SMTP itself, so there is
// exactly one mail path to operate.
// sender delivers a rendered message. It takes the final subject and
// text (TTL already rendered by the driver) so the message can never
// disagree with the configured TTL — see Start.
type sender func(ctx context.Context, to, subject, text string) error

type emailDriver struct {
	name   string
	cfg    TTLConfig
	store  *challengeStore
	sender sender
	// resendInterval gates replacement codes; defaultResendInterval in
	// production, shortened by tests.
	resendInterval time.Duration
}

func newEmailDriver(cfg Config, send sender) *emailDriver {
	return &emailDriver{
		name:           "email",
		cfg:            cfg.OTP,
		store:          newChallengeStore(cfg.OTP.MaxAttempts),
		sender:         send,
		resendInterval: defaultResendInterval,
	}
}

func (d *emailDriver) Type() ConnectionType { return ConnEmail }

func (d *emailDriver) Describe() Connection {
	return Connection{Name: d.name, Type: ConnEmail, Enabled: true,
		Detail:      fmt.Sprintf("otp ttl=%s attempts=%d", d.cfg.TTL, d.cfg.MaxAttempts),
		DisplayName: "Email", Login: "email"}
}

// Start issues a login challenge and sends it. The store refuses a code
// inside the resend interval or past the address's budget, so the
// endpoint is neither a one-SMTP-per-call spam oracle nor an unbounded
// guessing loop.
func (d *emailDriver) Start(ctx context.Context, email string) error {
	return d.send(ctx, email, purposeLogin, "Your omni sign-in code",
		"Your omni sign-in code is %s. It expires in %s. If you didn't ask for it, ignore this message.")
}

// StartSign issues a signing challenge under the same budgets as Start.
func (d *emailDriver) StartSign(ctx context.Context, email string) error {
	return d.send(ctx, email, purposeSign, "Your omni signing code",
		"Your omni signing code is %s. It expires in %s. Enter it only to sign something yourself. If you didn't ask for it, someone may be using your account: don't share the code, and sign out everywhere.")
}

// send issues a code for purpose and mails it. format takes the code and its
// lifetime.
func (d *emailDriver) send(ctx context.Context, email, purpose, subject, format string) error {
	email = normalizeEmail(email)
	if email == "" || !strings.Contains(email, "@") {
		return fmt.Errorf("email: malformed address")
	}
	code, err := d.store.issue(email, purpose, d.cfg.Length, d.cfg.TTL, d.resendInterval)
	if err != nil {
		return err
	}
	if d.sender == nil {
		return fmt.Errorf("email: no sender configured (comms not reachable)")
	}
	if err := d.sender(ctx, email,
		subject,
		fmt.Sprintf(format, code, formatTTL(d.cfg.TTL))); err != nil {
		return fmt.Errorf("email: send: %w", err)
	}
	return nil
}

// Verify checks the code and returns the verified identity for the
// resolver. Subject is the lowercased email — stable within this
// provider namespace ("email").
func (d *emailDriver) Verify(_ context.Context, email, credential string) (VerifiedIdentity, error) {
	email = normalizeEmail(email)
	if !d.store.verify(email, purposeLogin, credential) {
		return VerifiedIdentity{}, fmt.Errorf("email: invalid or expired code")
	}
	return VerifiedIdentity{Provider: "email", Subject: email, Email: email, EmailVerified: true, LinkByEmail: true}, nil
}

// VerifySign checks a signing code and returns the address it proved.
//
// **invariant:** a login code never verifies here and a signing code never
// verifies in Verify: the store keys every code by its purpose.
func (d *emailDriver) VerifySign(email, code string) (string, error) {
	email = normalizeEmail(email)
	if !d.store.verify(email, purposeSign, code) {
		return "", plugin.Refusef(plugin.CodeNotAllowed, "email: invalid or expired code")
	}
	return email, nil
}
