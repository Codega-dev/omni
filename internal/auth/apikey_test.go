package auth

import "testing"

func TestAPIKey_RoundTrip(t *testing.T) {
	key, hash, err := GenerateAPIKey()
	if err != nil {
		t.Fatalf("GenerateAPIKey: %v", err)
	}
	if key == "" || hash == "" {
		t.Fatal("GenerateAPIKey returned an empty key or hash")
	}
	if !VerifyAPIKey(key, hash) {
		t.Error("VerifyAPIKey should accept the matching key")
	}
	if VerifyAPIKey(key+"x", hash) {
		t.Error("VerifyAPIKey should reject a wrong key")
	}
}

func TestAPIKey_Unique(t *testing.T) {
	k1, _, _ := GenerateAPIKey()
	k2, _, _ := GenerateAPIKey()
	if k1 == k2 {
		t.Error("GenerateAPIKey should return a unique key on each call")
	}
}

// TestHashAPIKey_Deterministic is the property the auth middleware depends on:
// the same key always hashes to the same value, so a presented key can be
// looked up by hash.
func TestHashAPIKey_Deterministic(t *testing.T) {
	key, hash, _ := GenerateAPIKey()
	if HashAPIKey(key) != hash {
		t.Error("HashAPIKey is not deterministic — a key cannot be looked up by hash")
	}
	if HashAPIKey("other-key") == hash {
		t.Error("HashAPIKey collided for different keys")
	}
}
