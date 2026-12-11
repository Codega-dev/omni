package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

// mustIssue issues with no resend interval, so store tests control timing
// through the clock alone.
func mustIssue(t *testing.T, s *challengeStore, email, purpose string, ttl time.Duration) string {
	t.Helper()
	code, err := s.issue(email, purpose, 6, ttl, 0)
	if err != nil {
		t.Fatalf("issue %s/%s: %v", email, purpose, err)
	}
	return code
}

// frozenClock pins s to a controllable time and returns the advancer.
func frozenClock(s *challengeStore) func(time.Duration) {
	now := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return now }
	return func(d time.Duration) { now = now.Add(d) }
}

// wrongCode is a six-digit code guaranteed not to equal code.
func wrongCode(code string) string {
	if code == "000000" {
		return "111111"
	}
	return "000000"
}

func TestChallengeIssueVerifySingleUse(t *testing.T) {
	s := newChallengeStore(5)
	code := mustIssue(t, s, "alice@example.com", "login", 10*time.Minute)
	if len(code) != 6 {
		t.Fatalf("code length = %d", len(code))
	}
	if !s.verify("alice@example.com", "login", code) {
		t.Fatal("first verify must succeed")
	}
	if s.verify("alice@example.com", "login", code) {
		t.Fatal("challenge is single-use: second verify must fail")
	}
}

func TestChallengeWrongCodeCountsAttempts(t *testing.T) {
	s := newChallengeStore(3)
	code := mustIssue(t, s, "bob@example.com", "login", 10*time.Minute)
	for i := 0; i < 3; i++ {
		if s.verify("bob@example.com", "login", wrongCode(code)) {
			t.Fatal("wrong code must fail")
		}
	}
	// Exhausted: even the right code now fails.
	if s.verify("bob@example.com", "login", code) {
		t.Fatal("exhausted challenge must fail")
	}
}

func TestChallengeExpiry(t *testing.T) {
	s := newChallengeStore(5)
	code := mustIssue(t, s, "carol@example.com", "login", -time.Minute)
	if s.verify("carol@example.com", "login", code) {
		t.Fatal("expired challenge must fail")
	}
}

func TestChallengePurposeIsolation(t *testing.T) {
	s := newChallengeStore(5)
	login := mustIssue(t, s, "dave@example.com", "login", 10*time.Minute)
	mustIssue(t, s, "dave@example.com", "second_factor", 5*time.Minute)
	if s.verify("dave@example.com", "second_factor", login) {
		t.Fatal("login code must not verify as second factor")
	}
}

// Regression: exhausting a code used to delete it, and the resend check
// only looked at live challenges, so a fresh code could be requested
// immediately and guessing never slowed down.
func TestEmailDriverExhaustionKeepsResendThrottle(t *testing.T) {
	var sent []string
	d := newEmailDriver(Config{OTP: TTLConfig{TTL: 10 * time.Minute, Length: 6, MaxAttempts: 5}},
		func(_ context.Context, _, _, text string) error { sent = append(sent, text); return nil })
	advance := frozenClock(d.store)
	ctx := context.Background()
	if err := d.Start(ctx, "gina@example.com"); err != nil {
		t.Fatalf("start: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := d.Verify(ctx, "gina@example.com", "not-it"); err == nil {
			t.Fatal("wrong code must fail")
		}
	}
	if err := d.Start(ctx, "gina@example.com"); err == nil {
		t.Fatal("exhausting a code must not unlock an immediate resend")
	}
	advance(defaultResendInterval + time.Second)
	if err := d.Start(ctx, "gina@example.com"); err != nil {
		t.Fatalf("resend after the interval: %v", err)
	}
	if len(sent) != 2 {
		t.Fatalf("sent %d messages, want 2", len(sent))
	}
}

func TestChallengeCodesPerWindow(t *testing.T) {
	s := newChallengeStore(5)
	advance := frozenClock(s)
	for i := 0; i < maxCodesPerWindow; i++ {
		mustIssue(t, s, "hank@example.com", "login", 10*time.Minute)
	}
	if _, err := s.issue("hank@example.com", "login", 6, 10*time.Minute, 0); err == nil {
		t.Fatalf("code %d inside one window must be refused", maxCodesPerWindow+1)
	}
	if _, err := s.issue("ivy@example.com", "login", 6, 10*time.Minute, 0); err != nil {
		t.Fatalf("another address has its own budget: %v", err)
	}
	advance(codeWindow + time.Second)
	mustIssue(t, s, "hank@example.com", "login", 10*time.Minute)
}

// spendFailures burns n wrong codes against email, issuing fresh codes as
// each is exhausted and stepping past the codes-per-window cap as needed.
func spendFailures(t *testing.T, s *challengeStore, advance func(time.Duration), email string, n int) {
	t.Helper()
	issuedInWindow := 0
	for n > 0 {
		if issuedInWindow == maxCodesPerWindow {
			advance(codeWindow + time.Second)
			issuedInWindow = 0
		}
		code := mustIssue(t, s, email, "login", 2*codeWindow)
		issuedInWindow++
		for i := 0; i < s.maxAtt && n > 0; i++ {
			if s.verify(email, "login", wrongCode(code)) {
				t.Fatal("wrong code must fail")
			}
			n--
		}
	}
}

func TestChallengeFailureBudgetLocksAddress(t *testing.T) {
	s := newChallengeStore(5)
	advance := frozenClock(s)
	spendFailures(t, s, advance, "jo@example.com", maxFailuresPerWindow)

	advance(codeWindow + time.Second) // clear the codes cap; only the lock remains
	if _, err := s.issue("jo@example.com", "login", 6, 10*time.Minute, 0); err == nil {
		t.Fatal("a locked address must not receive new codes")
	}
	advance(failureWindow)
	mustIssue(t, s, "jo@example.com", "login", 10*time.Minute)
}

// The lock is per address, so failures under one purpose kill a live
// code under another, even when the right code is presented.
func TestChallengeLockRefusesRightCode(t *testing.T) {
	s := newChallengeStore(5)
	advance := frozenClock(s)
	login := mustIssue(t, s, "kim@example.com", "login", 3*codeWindow)
	sf := mustIssue(t, s, "kim@example.com", "second_factor", 3*codeWindow)
	for i := 0; i < s.maxAtt; i++ {
		s.verify("kim@example.com", "second_factor", wrongCode(sf))
	}
	advance(codeWindow + time.Second)
	for issued := 0; issued < 2; issued++ {
		sf = mustIssue(t, s, "kim@example.com", "second_factor", 3*codeWindow)
		for i := 0; i < s.maxAtt; i++ {
			s.verify("kim@example.com", "second_factor", wrongCode(sf))
		}
	}
	if s.verify("kim@example.com", "login", login) {
		t.Fatal("a locked address must refuse even the right code")
	}
}

func TestChallengeSweepDropsQuietAddresses(t *testing.T) {
	s := newChallengeStore(5)
	advance := frozenClock(s)
	mustIssue(t, s, "lee@example.com", "login", 10*time.Minute)
	advance(codeWindow + sweepInterval)
	mustIssue(t, s, "max@example.com", "login", 10*time.Minute) // triggers the sweep
	if _, ok := s.history["lee@example.com"]; ok {
		t.Fatal("an address with nothing left in either window must be swept")
	}
	if _, ok := s.byMail["lee@example.com|login"]; ok {
		t.Fatal("an expired challenge must be swept")
	}
}

func TestNumericCodeShape(t *testing.T) {
	for i := 0; i < 50; i++ {
		c := numericCode(6)
		if len(c) != 6 {
			t.Fatalf("length = %d", len(c))
		}
		for _, r := range c {
			if r < '0' || r > '9' {
				t.Fatalf("non-digit in %q", c)
			}
		}
	}
}

func TestEmailDriverRejectsBadAddress(t *testing.T) {
	d := newEmailDriver(Config{OTP: TTLConfig{TTL: 10 * time.Minute, Length: 6, MaxAttempts: 5}},
		func(_ context.Context, _, _, _ string) error { return nil })
	if err := d.Start(context.Background(), "not-an-email"); err == nil {
		t.Fatal("malformed address must be refused")
	}
}

func TestEmailDriverRoundTrip(t *testing.T) {
	var sentText string
	d := newEmailDriver(Config{OTP: TTLConfig{TTL: 10 * time.Minute, Length: 6, MaxAttempts: 5}},
		func(_ context.Context, _, _ string, text string) error { sentText = text; return nil })
	if err := d.Start(context.Background(), "erin@example.com"); err != nil {
		t.Fatalf("start: %v", err)
	}
	if !strings.Contains(sentText, "10 minutes") {
		t.Fatalf("message must render the configured TTL, got %q", sentText)
	}
	// Six digits embedded in the text is the code; verify it end to end.
	code := ""
	for _, field := range strings.Fields(sentText) {
		digits := strings.Trim(field, ".")
		if len(digits) == 6 {
			ok := true
			for _, r := range digits {
				if r < '0' || r > '9' {
					ok = false
				}
			}
			if ok {
				code = digits
			}
		}
	}
	if code == "" {
		t.Fatalf("no 6-digit code in %q", sentText)
	}
	id, err := d.Verify(context.Background(), "erin@example.com", code)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if id.Provider != "email" || id.Subject != "erin@example.com" || !id.EmailVerified {
		t.Fatalf("identity = %+v", id)
	}
}

func TestEmailDriverResendThrottle(t *testing.T) {
	d := newEmailDriver(Config{OTP: TTLConfig{TTL: 10 * time.Minute, Length: 6, MaxAttempts: 5}},
		func(_ context.Context, _, _, _ string) error { return nil })
	if err := d.Start(context.Background(), "frank@example.com"); err != nil {
		t.Fatalf("first start: %v", err)
	}
	if err := d.Start(context.Background(), "frank@example.com"); err == nil {
		t.Fatal("immediate resend must be refused (spam oracle)")
	}
}

func TestFormatTTL(t *testing.T) {
	cases := map[time.Duration]string{
		10 * time.Minute: "10 minutes",
		time.Minute:      "1 minute",
		90 * time.Second: "90 seconds",
		5 * time.Minute:  "5 minutes",
	}
	for d, want := range cases {
		if got := formatTTL(d); got != want {
			t.Errorf("formatTTL(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestStubDriversRefuse(t *testing.T) {
	for _, d := range []Driver{newADStub(Config{}), newLocalStub(), newTOTPStub(), newWebAuthnStub(), newBackupStub(), newSAMLStub()} {
		if d.Describe().Enabled {
			t.Errorf("%s: stub must report disabled", d.Describe().Name)
		}
		if _, err := d.Verify(context.Background(), "a@b.c", "x"); err == nil {
			t.Errorf("%s: stub verify must refuse", d.Describe().Name)
		}
		if !strings.Contains(strings.ToLower(d.Describe().Detail), "stub") &&
			!strings.Contains(strings.ToLower(d.Describe().Detail), "reserved") {
			t.Errorf("%s: detail must say stub/reserved, got %q", d.Describe().Name, d.Describe().Detail)
		}
	}
}
