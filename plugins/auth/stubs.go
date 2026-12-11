package main

// Phase-4 stubs. Every family below is a reserved name + honest refusal
// until a customer asks for it. The rules for promoting a stub:
//
//   - AD: implement against go-ldap/ldap/v3 (LDAPS/StartTLS only, join on
//     objectGUID, UPN/mail as login hints, nested groups via
//     memberOf/tokenGroups). Kerberos SSO (SPNEGO, gokrb5) lands inside
//     the SAME ad driver, never as a separate connection. NTLM is
//     explicitly out and stays out.
//   - local: Argon2id via golang.org/x/crypto/argon2 (RFC 9106 params),
//     algo_version column, breached-password screen, explicit operator
//     opt-in. Default OFF. Never read Users.password.
//   - totp: pquerna/otp (RFC 4226/6238) enroll-then-confirm.
//   - webauthn: go-webauthn/webauthn (FIDO2). Covers second-factor now
//     and first-factor passwordless later — one driver, two purposes.
//   - saml: crewjam/saml, and only on enterprise demand. Offer OIDC first.
//   - No SMS driver will exist: email OTP + TOTP cover the need without
//     telephony cost and SS7 exposure.

// newADStub returns the Active Directory stub driver. cfg carries the
// declared-but-unimplemented AD_* values so Describe can say what is
// missing instead of failing silently.
func newADStub(cfg Config) Driver {
	reason := "phase-4 stub: Active Directory is declared but not implemented — no customer has asked for it yet"
	if cfg.ADURL == "" {
		reason += " (AUTH_AD_URL is not set)"
	}
	return &stubDriver{name: "ad", typ: ConnAD, reason: reason}
}

// newLocalStub returns the quarantined-password stub. It refuses even
// when configured — promotion requires explicit operator opt-in plus the
// AuthCredentials migration, never a silent enable.
func newLocalStub() Driver {
	return &stubDriver{name: "local", typ: ConnLocal,
		reason: "phase-4 stub: local passwords are quarantined by policy (delegate auth; never store passwords) — refused until explicitly opted in"}
}

// newTOTPStub returns the TOTP second-factor stub.
func newTOTPStub() Driver {
	return &stubDriver{name: "totp", typ: ConnTOTP,
		reason: "phase-4 stub: TOTP second factor (pquerna/otp) is reserved — enroll/verify land on first customer demand"}
}

// newWebAuthnStub returns the WebAuthn/passkey stub.
func newWebAuthnStub() Driver {
	return &stubDriver{name: "webauthn", typ: ConnWebAuthn,
		reason: "phase-4 stub: WebAuthn/passkeys (go-webauthn/webauthn) are reserved — second factor now, passwordless later"}
}

// newBackupStub returns the recovery-code stub. Codes are SHA-256-hashed,
// single-use, shown once — but none of that exists until the factors
// tables are promoted with it.
func newBackupStub() Driver {
	return &stubDriver{name: "backup-codes", typ: ConnTOTP,
		reason: "phase-4 stub: single-use recovery codes land with the second-factor phase"}
}

// newSAMLStub reserves the SAML name so a future enterprise ask fills in
// one driver instead of inventing a parallel namespace.
func newSAMLStub() Driver {
	return &stubDriver{name: "saml", typ: ConnSAML,
		reason: "reserved stub: SAML (crewjam/saml) is built only on enterprise demand — prefer OIDC"}
}
