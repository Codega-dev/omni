package engine

import "testing"

// The names of the server's own handlers are not for a plugin, however they are written.
func TestRegister_OwnNamesAreRefused(t *testing.T) {
	r := NewPluginRouter()
	conn := &fakePluginConn{identity: "plugin-test", id: "p1", router: r}
	for _, name := range []string{"omni.views.describe", "Omni.clock"} {
		if err := r.Register(conn, RegisterPayload{Handlers: []string{"fine.one", name}}); err == nil {
			t.Errorf("%s is taken", name)
		}
	}
	if r.pickEntry("fine.one") != nil {
		t.Error("a refused registration left a handler")
	}
	if err := r.Register(conn, RegisterPayload{Handlers: []string{"omnibus.one"}}); err != nil {
		t.Error(err)
	}
}
