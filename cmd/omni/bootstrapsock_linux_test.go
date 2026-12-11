//go:build linux

package main

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

// peerUID must report the connecting process's uid, which is what the
// bootstrap socket's whole check rests on.
func TestPeerUIDReportsCaller(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peer.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
		close(accepted)
	}()
	client, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	server, ok := <-accepted
	if !ok {
		t.Fatal("accept failed")
	}
	defer server.Close()
	uid, err := peerUID(server)
	if err != nil {
		t.Fatalf("peerUID: %v", err)
	}
	if int(uid) != os.Getuid() {
		t.Fatalf("peerUID = %d, want %d", uid, os.Getuid())
	}
}
