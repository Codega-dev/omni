package plugin

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// silentProxy passes TCP bytes to target until goSilent, which leaves every
// connection open at that moment without another byte in either direction:
// what a network adapter that stopped working looks like. Connections made
// afterwards pass normally.
type silentProxy struct {
	ln     net.Listener
	target string
	dialed atomic.Int32

	mu    sync.Mutex
	conns []*silentConn
}

type silentConn struct {
	silent atomic.Bool
}

func newSilentProxy(t *testing.T, target string) *silentProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &silentProxy{ln: ln, target: target}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			down, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				_ = down.Close()
				continue
			}
			t.Cleanup(func() { _ = down.Close(); _ = up.Close() })
			p.dialed.Add(1)
			c := &silentConn{}
			p.mu.Lock()
			p.conns = append(p.conns, c)
			p.mu.Unlock()
			go c.pump(up, down)
			go c.pump(down, up)
		}
	}()
	return p
}

func (c *silentConn) pump(dst io.Writer, src io.Reader) {
	buf := make([]byte, 16<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 && !c.silent.Load() {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *silentProxy) goSilent() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.silent.Store(true)
	}
}

// omniOverSilentProxy is a client of an HTTP/2 test server whose connection
// the returned proxy can silence. The health check runs on short times.
func omniOverSilentProxy(t *testing.T, handler http.HandlerFunc) (*Client, *silentProxy) {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(ca, block, 0o600); err != nil {
		t.Fatal(err)
	}
	proxy := newSilentProxy(t, strings.TrimPrefix(srv.URL, "https://"))
	hc, err := httpClientForCA(ca)
	if err != nil {
		t.Fatal(err)
	}
	h2 := hc.Transport.(*http.Transport).HTTP2
	if h2 == nil {
		t.Fatal("the omni transport has no HTTP/2 health check")
	}
	h2.SendPingTimeout, h2.PingTimeout = 200*time.Millisecond, 200*time.Millisecond
	c, err := NewClient(Credentials{Endpoint: "https://" + proxy.ln.Addr().String() + "/query", APIKey: "k"}, WithHTTPClient(hc))
	if err != nil {
		t.Fatal(err)
	}
	return c, proxy
}

// A connection that stops answering is dropped and the next call dials
// again. Without the health check every retry rides the dead connection
// until the kernel gives up on it (on 2026-12-25 the chat and search plugins
// were cut off this way for minutes while omni was fine).
func TestADeadConnectionIsReplaced(t *testing.T) {
	c, proxy := omniOverSilentProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("request came over %s, want HTTP/2", r.Proto)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"ok": true}})
	})
	call := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err := c.Execute(ctx, `{ ok }`, nil)
		return err
	}
	if err := call(); err != nil {
		t.Fatalf("first call: %v", err)
	}
	proxy.goSilent()
	// The call that meets the dead connection may fail, but not by waiting
	// out its own deadline; the one after it must succeed.
	start := time.Now()
	first := call()
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the call on the dead connection took %s", took)
	}
	if err := call(); err != nil {
		t.Fatalf("after the dead connection: %v (the call before it: %v)", err, first)
	}
	if n := proxy.dialed.Load(); n < 2 {
		t.Errorf("dialed %d time(s), want a new connection", n)
	}
}

// A server that is only slow keeps its connection: it answers the pings
// while the request is still being worked on.
func TestASlowAnswerKeepsItsConnection(t *testing.T) {
	c, proxy := omniOverSilentProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(1200 * time.Millisecond) // several times the health check
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"ok": true}})
	})
	if _, err := c.Execute(context.Background(), `{ ok }`, nil); err != nil {
		t.Fatalf("slow call: %v", err)
	}
	if n := proxy.dialed.Load(); n != 1 {
		t.Errorf("dialed %d times, want 1", n)
	}
}

func TestADeadConnectionIsFoundBeforeACallTimesOut(t *testing.T) {
	if deadAfter := deadConnAfter + deadConnAnswer; deadAfter >= defaultHTTPTimeout {
		t.Errorf("a dead connection is found after %s, later than a call's %s timeout", deadAfter, defaultHTTPTimeout)
	}
}
