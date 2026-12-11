package main

import "testing"

// resolveSignup is the security-critical policy: deny always wins,
// scoped by the ltree hierarchy. These cases pin the contract shared
// with cmd/omni/oidc.go — any divergence is a privilege bug.

func TestResolveSignupAllow(t *testing.T) {
	placements, allowed := resolveSignup([]signupRule{
		{effect: "allow", path: "system.acme", group: "g1", role: "r1"},
	})
	if !allowed || len(placements) != 1 || placements[0].group != "g1" {
		t.Fatalf("allow: got %v %v", placements, allowed)
	}
}

func TestResolveSignupClosedByDefault(t *testing.T) {
	if _, allowed := resolveSignup(nil); allowed {
		t.Fatal("empty rules must deny")
	}
}

func TestResolveSignupGlobalDenyWins(t *testing.T) {
	_, allowed := resolveSignup([]signupRule{
		{effect: "allow", path: "system.acme", group: "g1", role: "r1"},
		{effect: "deny", path: "", group: "", role: ""},
	})
	if allowed {
		t.Fatal("global deny must override the allow")
	}
}

func TestResolveSignupAncestorDenyCovers(t *testing.T) {
	_, allowed := resolveSignup([]signupRule{
		{effect: "allow", path: "system.acme.east", group: "g1", role: "r1"},
		{effect: "deny", path: "system.acme", group: "g0"},
	})
	if allowed {
		t.Fatal("ancestor deny must cover descendant allow")
	}
}

func TestResolveSignupSiblingDenyDoesNotCover(t *testing.T) {
	_, allowed := resolveSignup([]signupRule{
		{effect: "allow", path: "system.acme.east", group: "g1", role: "r1"},
		{effect: "deny", path: "system.acme.west", group: "g0"},
	})
	if !allowed {
		t.Fatal("sibling deny must not cover the allow")
	}
}

func TestResolveSignupGlobalAllowGrantsNoMembership(t *testing.T) {
	placements, allowed := resolveSignup([]signupRule{
		{effect: "allow", path: "", group: "", role: ""},
	})
	if !allowed || len(placements) != 1 || placements[0].group != "" {
		t.Fatalf("global allow: got %v %v", placements, allowed)
	}
}

// TestResolveSignupAddressDenyWins: deny still beats allow in every
// combination of address and domain rules. The rule sets below are what
// fetchSignupRules returns for the candidate named in each case — the
// fetch filters by domain, exact address or "*", and resolveSignup
// applies deny-overrides without regard to which shape admitted a row.
// Mirrors TestResolveSignupAddressDenyWins in cmd/omni/oidc_test.go.
func TestResolveSignupAddressDenyWins(t *testing.T) {
	allowDomain := signupRule{effect: "allow", path: "system", group: "g", role: "r"}
	allowAddress := signupRule{effect: "allow", path: "system", group: "g", role: "r"}
	denyAddress := signupRule{effect: "deny", path: "system"}
	denyDomain := signupRule{effect: "deny", path: "system"}

	if _, ok := resolveSignup([]signupRule{allowAddress}); !ok {
		t.Error("an address allow alone must admit")
	}
	if _, ok := resolveSignup([]signupRule{allowDomain, allowAddress}); !ok {
		t.Error("a domain allow plus an address allow must admit")
	}
	// A deny on the address beats an allow on its domain.
	if _, ok := resolveSignup([]signupRule{allowDomain, denyAddress}); ok {
		t.Error("an address deny must beat a domain allow")
	}
	// A deny on the domain beats an allow on the address.
	if _, ok := resolveSignup([]signupRule{allowAddress, denyDomain}); ok {
		t.Error("a domain deny must beat an address allow")
	}
}

// TestSignupRuleMatches: the domain column holds domains, exact addresses
// and "*"; a row matches the candidate's domain, the candidate's exact
// address, or the wildcard — and no other address's rows.
func TestSignupRuleMatches(t *testing.T) {
	for _, tc := range []struct {
		domain, address, row string
		want                  bool
	}{
		{"example.com", "alice@example.com", "example.com", true},
		{"example.com", "alice@example.com", "*", true},
		{"example.com", "alice@example.com", "alice@example.com", true},
		{"example.com", "bob@example.com", "alice@example.com", false},
		{"example.com", "alice@example.com", "other.com", false},
		{"example.com", "alice@example.com", "example.com.evil.com", false},
		{"example.com", "alice@example.com", "", false},
	} {
		if got := signupRuleMatches(tc.domain, tc.address, tc.row); got != tc.want {
			t.Errorf("signupRuleMatches(%q, %q, %q) = %v, want %v",
				tc.domain, tc.address, tc.row, got, tc.want)
		}
	}
}

func TestPathCovers(t *testing.T) {
	cases := []struct {
		anc, desc string
		want      bool
	}{
		{"", "anything.at.all", true},
		{"a.b", "a.b", true},
		{"a.b", "a.b.c", true},
		{"a.b", "a.bc", false},
		{"a.b", "a", false},
		{"a.b", "other", false},
	}
	for _, c := range cases {
		if got := pathCovers(c.anc, c.desc); got != c.want {
			t.Errorf("pathCovers(%q,%q) = %v, want %v", c.anc, c.desc, got, c.want)
		}
	}
}

func TestEmailDomain(t *testing.T) {
	if got := emailDomain("Alice@Example.COM"); got != "example.com" {
		t.Errorf("domain = %q", got)
	}
	if got := emailDomain("no-at-sign"); got != "" {
		t.Errorf("malformed = %q, want empty", got)
	}
	if got := normalizeEmail("  ALICE@example.com "); got != "alice@example.com" {
		t.Errorf("normalize = %q", got)
	}
}
