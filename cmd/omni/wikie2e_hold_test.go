//go:build e2e

package main

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	// e2eHoldEnv names the file TestWikiE2EHold writes its connection details to.
	e2eHoldEnv = "OMNI_E2E_HOLD"
	// e2eHoldForEnv is how long it holds at most, as a Go duration.
	e2eHoldForEnv     = "OMNI_E2E_HOLD_FOR"
	e2eDefaultHoldFor = 30 * time.Minute
)

// heldServer is what the file says: a wiki people use, for the tests of a client
// in another repository. The keys are the people's own and good for nothing once
// the hold ends.
type heldServer struct {
	Endpoint string                `json:"endpoint"` // the GraphQL URL
	Control  string                `json:"control"`  // see holdControl
	Secret   string                `json:"secret"`   // the bearer Control wants
	People   map[string]heldPerson `json:"people"`
}

type heldPerson struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"` // "" when the account has none
	Key   string `json:"key"`
	// Password is theirs at the test's sign-in provider, for a client that signs in
	// with a browser.
	Password string `json:"password"`
}

// TestWikiE2EHold sets up what TestWikiE2E does and keeps it running for somebody
// else's test: a server, its plugins, the content repository of harbour() and
// people of every role, who have signed in. It says where they are in the file
// $OMNI_E2E_HOLD, which only its owner can read, and holds until it is told to
// stop, its parent process ends, or its time is over. Then everything goes, the
// file too; the janitor sees to it when the test is killed.
//
//	OMNI_E2E_HOLD=/path/to/new/file go test -tags e2e -count=1 -timeout 40m -run '^TestWikiE2EHold$' ./cmd/omni/
//
// Rita reads, Eli and Emma edit, Pat publishes. Pat's account has no name, as
// after a sign-in with an email code, so Pat cannot sign.
func TestWikiE2EHold(t *testing.T) {
	file := os.Getenv(e2eHoldEnv)
	if file == "" {
		t.Skipf("holds a wiki for another program's test when %s names a file", e2eHoldEnv)
	}
	limit := e2eDefaultHoldFor
	if s := os.Getenv(e2eHoldForEnv); s != "" {
		var err error
		if limit, err = time.ParseDuration(s); err != nil {
			t.Fatal(err)
		}
	}
	parent := os.Getppid()

	in := newE2EEnv(t).newInstall(t, harbour())
	o := operate(t, in)
	o.newGroup("Harbour")
	o.enable()
	o.idp.calls("eli@example.test", "Eli Mole")
	o.idp.calls("emma@example.test", "Emma Reed")
	w := newWorld(t, o)

	jobs := make(chan func())
	secret := randomText()
	control := httptest.NewServer(w.holdControl(secret, jobs))
	defer control.Close()
	held := heldServer{Endpoint: w.base + "/query", Control: control.URL, Secret: secret, People: map[string]heldPerson{}}
	for name, p := range map[string]*person{"rita": w.rita, "eli": w.eli, "emma": w.emma, "pat": w.pat} {
		held.People[name] = heldPerson{ID: p.id, Email: p.email, Name: w.nameOf(p), Key: p.key, Password: p.password()}
	}
	raw, err := json.Marshal(held)
	if err != nil {
		t.Fatal(err)
	}
	// A new file under another name first, so that nobody reads half of it or
	// chose who may read it.
	part := file + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(part); _ = os.Remove(file) })
	if _, err := f.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(part, file); err != nil {
		t.Fatal(err)
	}
	t.Logf("holding for %v at most", limit)

	over := time.After(limit)
	for {
		select {
		case job := <-jobs:
			if job == nil {
				t.Log("told to stop")
				return
			}
			job()
		case <-over:
			t.Fatalf("nobody said stop within %v", limit)
		case <-time.After(time.Second):
			if os.Getppid() != parent {
				t.Log("the program this was started for is gone")
				return
			}
		}
	}
}

// publishApp publishes the built web app in dir with omni's command, as the operator.
func (w *world) publishApp(dir string) (string, error) {
	out, err := w.tryOmniWith([]string{"OMNI_API_KEY=" + w.op.key}, "app", "publish", "-server", w.base, "-dir", dir)
	if err != nil {
		return "", fmt.Errorf("omni app publish: %w\n%s", err, out)
	}
	return out, nil
}

func (w *world) nameOf(p *person) string {
	w.t.Helper()
	var out struct{ Users []struct{ Name string } }
	w.graph(`query($id: UUID!) { users(filter: {id: {_eq: $id}}) { name } }`, obj{"id": p.id}, &out)
	if len(out.Users) != 1 {
		w.t.Fatalf("the account of %s: %+v", p.email, out)
	}
	return out.Users[0].Name
}

// holdControl does what a client's test cannot do as one of the people. Each
// request is carried out by the test's own goroutine through jobs, one at a time,
// and answered when it is done.
//
//	POST /stop                 end the hold
//	POST /omni/stop            stop omni, as a restart or a crash does
//	POST /omni/start           start it, and wait until the wiki answers
//	POST /signin?who=eli       a new key for that person, from a new sign-in
//	POST /chat?who=eli         install the chat plugin, with a scripted model, for them
//	POST /search?who=eli       install the search plugin, with scripted models, for them
//	POST /operator?who=pat     make that person an operator (omni admin grant)
//	POST /push?path=a.md       commit the body to the published branch past omni
//	POST /languages?folders=en,de  the wiki plugin again, with these language folders
//	POST /app?dir=/built       publish a folder as the web app the server has at "/"
//	GET  /published?path=a.md  a file of the published branch, from the repository
//	GET  /log?draft=id         the last commits of a draft, or of the published
//	                           branch: author and subject, then the files
func (w *world) holdControl(secret string, jobs chan<- func()) http.Handler {
	mux := http.NewServeMux()
	handle := func(route string, do func(r *http.Request, body string) (string, error)) {
		mux.HandleFunc(route, func(rw http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			if err != nil {
				http.Error(rw, err.Error(), http.StatusBadRequest)
				return
			}
			var out string
			done := make(chan struct{})
			select {
			case jobs <- func() { defer close(done); out, err = do(r, string(body)) }:
			case <-r.Context().Done():
				return
			}
			select {
			case <-done:
			case <-r.Context().Done():
				return
			}
			if err != nil {
				http.Error(rw, err.Error(), http.StatusUnprocessableEntity)
				return
			}
			_, _ = io.WriteString(rw, out)
		})
	}
	mux.HandleFunc("POST /stop", func(_ http.ResponseWriter, r *http.Request) {
		select {
		case jobs <- nil:
		case <-r.Context().Done():
		}
	})
	handle("POST /omni/stop", func(*http.Request, string) (string, error) {
		w.stop("omni", syscall.SIGTERM)
		return "", nil
	})
	handle("POST /omni/start", func(*http.Request, string) (string, error) {
		w.startServer()
		w.answers(w.t, w.rita)
		return "", nil
	})
	handle("POST /signin", func(r *http.Request, _ string) (string, error) {
		who := r.URL.Query().Get("who")
		for _, p := range w.staff() {
			if strings.HasPrefix(p.email, who+"@") {
				again := &person{in: w.install, email: p.email, browser: p.browser}
				var err error
				// After a restart of omni the auth plugin takes a few seconds.
				for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
					if err = again.signIn("apikey"); err == nil {
						return again.key, nil
					}
				}
				return "", err
			}
		}
		return "", fmt.Errorf("nobody is called %q", who)
	})
	handle("POST /chat", func(r *http.Request, _ string) (string, error) {
		for _, p := range w.staff() {
			if strings.HasPrefix(p.email, r.URL.Query().Get("who")+"@") {
				return "", w.addChat(p)
			}
		}
		return "", fmt.Errorf("nobody is called %q", r.URL.Query().Get("who"))
	})
	handle("POST /search", func(r *http.Request, _ string) (string, error) {
		for _, p := range w.staff() {
			if strings.HasPrefix(p.email, r.URL.Query().Get("who")+"@") {
				return "", w.addSearch(p)
			}
		}
		return "", fmt.Errorf("nobody named %s", r.URL.Query().Get("who"))
	})
	handle("POST /operator", func(r *http.Request, _ string) (string, error) {
		for _, p := range w.staff() {
			if strings.HasPrefix(p.email, r.URL.Query().Get("who")+"@") {
				w.omni("admin", "grant", "--email", p.email)
				return "", nil
			}
		}
		return "", fmt.Errorf("nobody is called %q", r.URL.Query().Get("who"))
	})
	handle("POST /push", func(r *http.Request, body string) (string, error) {
		w.pushPast(r.URL.Query().Get("path"), body)
		return "", nil
	})
	handle("POST /languages", func(r *http.Request, _ string) (string, error) {
		if err := w.speak(r.URL.Query().Get("folders")); err != nil {
			return "", err
		}
		w.answers(w.t, w.rita)
		return "", nil
	})
	handle("POST /repository", func(r *http.Request, body string) (string, error) {
		var pages map[string]string
		if err := json.Unmarshal([]byte(body), &pages); err != nil {
			return "", err
		}
		q := r.URL.Query()
		return "", w.addRepository(q.Get("name"), q.Get("title"), pages, q["editor"])
	})
	handle("POST /app", func(r *http.Request, _ string) (string, error) {
		return w.publishApp(r.URL.Query().Get("dir"))
	})
	handle("GET /published", func(r *http.Request, _ string) (string, error) {
		return w.tryGit(w.origin, "show", "main:"+r.URL.Query().Get("path"))
	})
	handle("GET /log", func(r *http.Request, _ string) (string, error) {
		ref := "main"
		if d := r.URL.Query().Get("draft"); d != "" {
			ref = "garnish-draft/" + d
		}
		return w.tryGit(w.origin, "log", "--format=%ae %s", "--name-status", "-n", "20", "refs/heads/"+ref)
	})
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+secret)) != 1 {
			http.Error(rw, "no", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(rw, r)
	})
}
