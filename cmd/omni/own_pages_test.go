package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
)

const clockPage = `package pages

type Clock struct{}

func (clock *Clock) Build() {
	clock_now := inputs.NewLabel("clock-now", "")
	clock.AddChild(clock_now)
}
`

// A page of the server's own is read and filled as a plugin's is, by the same address.
func TestOwnPages(t *testing.T) {
	h := engine.NewPluginHTTPHandler(engine.NewPluginRouter())
	h.Own = ownPages(fstest.MapFS{"pages/clock.glimmer.go": {Data: []byte(clockPage)}})
	h.Own["omni.clock"] = engine.OwnHandler{Answer: func(context.Context, []byte) ([]byte, error) { return []byte(`{"now":"noon"}`), nil }}
	h.Authorize = func(ctx context.Context, action, resource string) error {
		if u, _ := auth.UserFromContext(ctx); u.ID == "operator" && action == "invoke" && resource == "handler:omni.clock" {
			return nil
		}
		return errors.New("no")
	}
	post := func(user, handler string, header ...string) (int, string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/plugin/"+handler, strings.NewReader("{}"))
		if user != "" {
			r = r.WithContext(auth.WithUser(r.Context(), auth.User{ID: user, Kind: "human"}))
		}
		if len(header) > 0 {
			r.Header.Set(engine.SigningProofHeader, header[0])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		raw, _ := io.ReadAll(w.Body)
		return w.Code, string(raw)
	}
	code, body := post("reader", "omni.views.describe")
	var got struct {
		Views []struct{ Kind, Source string }
	}
	if err := json.Unmarshal([]byte(body), &got); code != http.StatusOK || err != nil || len(got.Views) != 1 || got.Views[0].Kind != "clock" || got.Views[0].Source != clockPage {
		t.Errorf("the pages: %d %s", code, body)
	}
	for _, c := range []struct {
		user, handler string
		want          int
	}{
		{"", "omni.views.describe", http.StatusForbidden},
		{"operator", "omni.clock", http.StatusOK},
		{"reader", "omni.clock", http.StatusForbidden},
		{"", "omni.clock", http.StatusForbidden},
		{"reader", "omni.nothing", http.StatusForbidden},
	} {
		if code, body := post(c.user, c.handler); code != c.want {
			t.Errorf("%q calls %s: %d %s, want %d", c.user, c.handler, code, body, c.want)
		}
	}
	if code, _ := post("operator", "omni.clock", "a-proof"); code != http.StatusServiceUnavailable {
		t.Errorf("with a signing proof: %d", code)
	}
}

// What a page of the server ships with is there: every handler that it names answers, and
// what is not about the caller alone has a right.
func TestOwnPages_Shipped(t *testing.T) {
	own := ownPages(corePages)
	maps.Copy(own, keysPage{}.handlers())
	maps.Copy(own, serverPages{plugins: &pluginStore{}}.handlers())
	raw, err := own["omni.views.describe"].Answer(t.Context(), nil)
	var got struct {
		Views []struct{ Kind, Source string }
	}
	if err != nil || json.Unmarshal(raw, &got) != nil || len(got.Views) == 0 {
		t.Fatalf("%s, %v", raw, err)
	}
	for _, v := range got.Views {
		for _, name := range regexp.MustCompile(`"omni\.[a-z_.]+"`).FindAllString(v.Source, -1) {
			if _, ok := own[strings.Trim(name, `"`)]; !ok {
				t.Errorf("%s calls %s, which nobody answers", v.Kind, name)
			}
		}
	}
	for name, public := range map[string]bool{"keys.list": true, "keys.make": true, "keys.everybody": false, "keys.revoke_any": false,
		"logs.sources": false, "logs.read": false, "plugins.list": false, "plugins.restart": false, "plugins.settings": false, "plugins.set": false} {
		if h, ok := own["omni."+name]; !ok || h.Public != public {
			t.Errorf("%s: %v, public %v", name, ok, h.Public)
		}
	}
}

// The server's own handlers answer a person themselves, and nobody who acts for them or
// may do less.
func TestPersonally(t *testing.T) {
	answer := personally(nil, func(_ context.Context, u auth.User, q struct{ Say string }) (any, error) {
		switch q.Say {
		case "no":
			return nil, refusal("not that")
		case "broken":
			return nil, errors.New("the password of the database is wrong")
		}
		return u.ID, nil
	})
	ask := func(u auth.User, body string) (string, error) {
		raw, err := answer(auth.WithUser(t.Context(), u), []byte(body))
		return string(raw), err
	}
	me := auth.User{ID: "ann", Kind: "human", KeyID: "a-key"}
	if got, err := ask(me, `{}`); got != `"ann"` || err != nil {
		t.Errorf("%s, %v", got, err)
	}
	for body, want := range map[string]string{`{"say":"no"}`: "plugin error refused: not that", `{"say":"broken"}`: "plugin error internal: internal error", `[`: "plugin error bad_request: the body is not the JSON this expects"} {
		if _, err := ask(me, body); err == nil || err.Error() != want {
			t.Errorf("%s: %v", body, err)
		}
	}
	for what, change := range map[string]func(*auth.User){
		"nobody":         func(u *auth.User) { u.ID = "" },
		"a plugin":       func(u *auth.User) { u.Kind = "plugin" },
		"a service":      func(u *auth.User) { u.Kind = "service" },
		"a limited key":  func(u *auth.User) { u.Limit = &auth.Limit{Roles: []string{"wiki/reader"}} },
		"for them":       func(u *auth.User) { u.Actor = "wiki" },
		"an application": func(u *auth.User) { u.Client = "assistant" },
		"an audience":    func(u *auth.User) { u.Audience = "https://omni.test/mcp" },
		"bound":          func(u *auth.User) { u.GroupBound = "acme" },
	} {
		u := me
		change(&u)
		if _, err := ask(u, `{}`); !errors.Is(err, engine.ErrNotAuthorized) {
			t.Errorf("%s: %v", what, err)
		}
	}
}

func TestLimitWords(t *testing.T) {
	offered := []keyAccess{{Label: "Read only", Roles: []string{"wiki/wiki_viewer", "search/user"}}}
	for _, c := range []struct {
		held *keyLimits
		want string
	}{
		{nil, "Everything its owner may do"},
		{&keyLimits{Roles: []string{"wiki/wiki_viewer", "search/user"}}, "Read only"},
		{&keyLimits{Roles: []string{"wiki/wiki_viewer"}}, "viewer of wiki"},
		{&keyLimits{Roles: []string{"wiki/wiki_viewer", "files/keeper_of_all"}, Groups: []string{"a", "b"}}, "viewer of wiki, keeper of all of files, in 2 groups"},
	} {
		if got := limitWords(c.held, offered); got != c.want {
			t.Errorf("%+v: %q, want %q", c.held, got, c.want)
		}
	}
}
