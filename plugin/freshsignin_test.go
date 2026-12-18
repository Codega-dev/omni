package plugin

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRequireFreshSignIn(t *testing.T) {
	at := func(ago time.Duration) int64 { return time.Now().Add(-ago).Unix() }
	for name, tc := range map[string]struct {
		id Identity
		ok bool
	}{
		"fresh":            {Identity{UserID: "u", Kind: "human", AuthTime: at(time.Minute), AuthMethod: "email"}, true},
		"clocks differ":    {Identity{UserID: "u", Kind: "human", AuthTime: at(-20 * time.Second), AuthMethod: "oidc"}, true},
		"ordinary request": {Identity{UserID: "u", Kind: "human"}, false},
		"too old":          {Identity{UserID: "u", Kind: "human", AuthTime: at(7 * time.Minute), AuthMethod: "email"}, false},
		"in the future":    {Identity{UserID: "u", Kind: "human", AuthTime: at(-5 * time.Minute), AuthMethod: "email"}, false},
		"no method":        {Identity{UserID: "u", Kind: "human", AuthTime: at(0)}, false},
		"plugin":           {Identity{UserID: "u", Kind: "plugin", AuthTime: at(0), AuthMethod: "email"}, false},
		"server":           {Identity{Kind: KindServer, AuthTime: at(0), AuthMethod: "email"}, false},
	} {
		id, err := RequireFreshSignIn(WithIdentity(context.Background(), tc.id), 5*time.Minute)
		if tc.ok {
			if err != nil || id.UserID != "u" || id.AuthMethod != tc.id.AuthMethod {
				t.Errorf("%s: %+v, %v", name, id, err)
			}
			continue
		}
		var coded *CodedError
		if !errors.As(err, &coded) || coded.Code != CodeFreshSignInRequired || id.UserID != "" {
			t.Errorf("%s: %+v, %v; want FRESH_SIGN_IN_REQUIRED", name, id, err)
		}
	}
	if _, err := RequireFreshSignIn(context.Background(), time.Hour); err == nil {
		t.Error("a request without an identity passed")
	}
}
