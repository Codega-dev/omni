package storage

import "testing"

// Open hands adapters the credentials installed by SetCredentials, never the
// process environment.
func TestOpenUsesInstalledCredentials(t *testing.T) {
	cfg := map[string]string{"bucket": "b", "region": "us-east-005"}
	t.Cleanup(func() { SetCredentials(nil) })

	t.Setenv("B2_KEY_ID", "env-id")
	t.Setenv("B2_APP_KEY", "env-key")
	SetCredentials(nil)
	if _, err := Open("backblaze", cfg); err == nil {
		t.Fatal("Open must not read B2 credentials from the environment")
	}

	SetCredentials(Credentials{"B2_KEY_ID": "id", "B2_APP_KEY": "key"})
	if _, err := Open("backblaze", cfg); err != nil {
		t.Fatalf("Open with installed credentials: %v", err)
	}
}
