//go:build linux

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// peerUIDKey carries the connecting process's uid from ConnContext to the
// handler.
type peerUIDKey struct{}

// listenBootstrapSocket serves peer-checked bootstrap on a Unix socket at
// path. The directory must already exist: in production systemd creates it
// (RuntimeDirectory=omni). A missing directory means the server is not
// running under its unit, and the caller keeps the loopback route instead.
func listenBootstrapSocket(path string, reg *pluginRegistry, log *slog.Logger) error {
	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		return fmt.Errorf("bootstrap socket directory: %w", err)
	}
	_ = os.Remove(path) // a stale socket from the previous process
	ln, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("listen %s: %w", path, err)
	}
	// Any local process may connect; the peer check decides who gets a
	// key, so the file mode is not the gate.
	if err := os.Chmod(path, 0o666); err != nil {
		ln.Close()
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	srv := &http.Server{
		Handler:           peerBootstrapHandler(reg, peerOSUser, log),
		ReadHeaderTimeout: 5 * time.Second,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if uid, err := peerUID(c); err == nil {
				return context.WithValue(ctx, peerUIDKey{}, uid)
			}
			return ctx
		},
	}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Error("bootstrap socket stopped", "err", err)
		}
	}()
	return nil
}

// peerUID asks the kernel which uid owns the other end of a Unix socket.
func peerUID(c net.Conn) (uint32, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return 0, fmt.Errorf("not a unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return cred.Uid, nil
}

// peerOSUser names the OS account of the request's peer.
func peerOSUser(r *http.Request) (string, bool) {
	uid, ok := r.Context().Value(peerUIDKey{}).(uint32)
	if !ok {
		return "", false
	}
	u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10))
	if err != nil {
		return "", false
	}
	return u.Username, true
}
