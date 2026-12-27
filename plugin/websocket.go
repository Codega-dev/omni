package plugin

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"example.com/omni/internal/pluginproto"
)

// Ported from garnish/gqlsource/websocket.go. The two implementations
// are intentionally kept in sync: both speak the same client side of
// RFC 6455 over a raw net.Conn so the engine's websocket.go server
// sees identical behavior whether the caller is the designer or a
// plugin. Drift between the two is the main maintenance risk; see
// codegen/docs/plans/plugin-sdk.md "Open risks".

const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA
)

const wsMagic = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

const (
	wsHandshakeTimeout = 10 * time.Second
	wsCloseTimeout     = 500 * time.Millisecond
	wsMaxFrameSize     = pluginproto.MaxRequestBytes
)

// Liveness. Once subscribed, the client pings every wsPingInterval and
// expects some frame — the pong, an event, the server's own ping — within
// wsPongWait; a link silent for longer is dead and the pump returns so
// Run re-dials. A write that cannot finish within wsWriteWait is treated
// the same way. The engine runs the mirror protocol
// (internal/engine/websocket.go), so either side alone detects a dead
// link. Vars so tests can shrink them.
var (
	wsPingInterval = 30 * time.Second
	wsPongWait     = 60 * time.Second
	wsWriteWait    = 10 * time.Second
)

// wsConn is a minimal RFC 6455 WebSocket *client* connection over a
// raw net.Conn, with just enough of the protocol for
// graphql-transport-ws: masked client frames out, server frames in,
// ping answered with pong, close on demand.
//
// **invariant:** every client-sent frame is masked (RFC 6455 §5.3);
// concurrent writes are serialised so a frame is never interleaved.
type wsConn struct {
	conn net.Conn
	r    *bufio.Reader
	wmu  sync.Mutex
	// readTimeout, when set, bounds the wait for EACH frame in
	// readMessage — a pong counts, so a quiet subscription never trips
	// it while a dead link does. Zero means no deadline.
	readTimeout time.Duration
}

// dialWebSocket opens a WebSocket connection to rawURL, performing
// the HTTP/1.1 upgrade. extra headers (typically Authorization) are
// added to the upgrade request. caFile, when non-empty, adds a private CA
// bundle to the roots a wss dial trusts.
func dialWebSocket(ctx context.Context, rawURL string, extra http.Header, caFile string) (*wsConn, error) {
	if err := requireRemoteTLS(rawURL); err != nil {
		return nil, err
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("plugin: bad websocket URL %q: %w", rawURL, err)
	}
	useTLS := u.Scheme == "wss"
	host := u.Host
	if u.Port() == "" {
		if useTLS {
			host += ":443"
		} else {
			host += ":80"
		}
	}

	var conn net.Conn
	if useTLS {
		tlsCfg := &tls.Config{ServerName: u.Hostname()}
		if ca, err := caTLSConfig(caFile, u.Hostname()); err != nil {
			return nil, err
		} else if ca != nil {
			tlsCfg = ca
		}
		conn, err = (&tls.Dialer{Config: tlsCfg}).DialContext(ctx, "tcp", host)
	} else {
		conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", host)
	}
	if err != nil {
		return nil, fmt.Errorf("plugin: dialing %s: %w", rawURL, err)
	}
	_ = conn.SetDeadline(time.Now().Add(wsHandshakeTimeout))

	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes[:])

	if err := writeUpgradeRequest(conn, u, key, extra); err != nil {
		conn.Close()
		return nil, fmt.Errorf("plugin: websocket handshake: %w", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("plugin: reading handshake response: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, fmt.Errorf("plugin: websocket upgrade refused: HTTP %d", resp.StatusCode)
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != wsAcceptKey(key) {
		conn.Close()
		return nil, fmt.Errorf("plugin: websocket handshake: bad Sec-WebSocket-Accept")
	}
	_ = conn.SetDeadline(time.Time{})
	return &wsConn{conn: conn, r: br}, nil
}

func writeUpgradeRequest(w io.Writer, u *url.URL, key string, extra http.Header) error {
	var b strings.Builder
	fmt.Fprintf(&b, "GET %s HTTP/1.1\r\n", u.RequestURI())
	fmt.Fprintf(&b, "Host: %s\r\n", u.Host)
	b.WriteString("Upgrade: websocket\r\n")
	b.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&b, "Sec-WebSocket-Key: %s\r\n", key)
	b.WriteString("Sec-WebSocket-Version: 13\r\n")
	b.WriteString("Sec-WebSocket-Protocol: graphql-transport-ws\r\n")
	for name, values := range extra {
		for _, v := range values {
			fmt.Fprintf(&b, "%s: %s\r\n", name, v)
		}
	}
	b.WriteString("\r\n")
	_, err := io.WriteString(w, b.String())
	return err
}

func wsAcceptKey(clientKey string) string {
	h := sha1.New()
	h.Write([]byte(clientKey + wsMagic))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func (c *wsConn) writeText(data []byte) error { return c.send(opText, data) }

// send writes one masked frame, serialised against other writers and
// bounded by wsWriteWait so a peer that stopped reading fails the write
// instead of blocking the pump forever.
func (c *wsConn) send(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
	return writeFrame(c.conn, opcode, payload, true)
}

// keepalive pings the peer every wsPingInterval until stop closes. A
// ping that cannot be written closes the connection, which fails the
// pump's next read.
func (c *wsConn) keepalive(stop <-chan struct{}) {
	t := time.NewTicker(wsPingInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if err := c.send(opPing, nil); err != nil {
				_ = c.conn.Close()
				return
			}
		}
	}
}

func (c *wsConn) readMessage() ([]byte, error) {
	var msg []byte
	for {
		if c.readTimeout > 0 {
			_ = c.conn.SetReadDeadline(time.Now().Add(c.readTimeout))
		}
		fin, opcode, payload, err := readFrame(c.r)
		if err != nil {
			return nil, err
		}
		switch opcode {
		case opPing:
			if err := c.send(opPong, payload); err != nil {
				return nil, err
			}
		case opPong:
			// keepalive acknowledgement — nothing to do
		case opClose:
			return nil, fmt.Errorf("plugin: websocket closed by server")
		case opText, opBinary, opContinuation:
			msg = append(msg, payload...)
			if fin {
				return msg, nil
			}
		default:
			return nil, fmt.Errorf("plugin: unexpected websocket opcode %#x", opcode)
		}
	}
}

func (c *wsConn) close() error {
	c.wmu.Lock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(wsCloseTimeout))
	_ = writeFrame(c.conn, opClose, nil, true)
	c.wmu.Unlock()
	return c.conn.Close()
}

func writeFrame(w io.Writer, opcode byte, payload []byte, mask bool) error {
	n := len(payload)
	header := make([]byte, 0, 14)
	header = append(header, 0x80|opcode)

	var lenByte byte
	switch {
	case n <= 125:
		lenByte = byte(n)
	case n <= 0xFFFF:
		lenByte = 126
	default:
		lenByte = 127
	}
	if mask {
		lenByte |= 0x80
	}
	header = append(header, lenByte)
	switch {
	case n > 0xFFFF:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		header = append(header, ext[:]...)
	case n > 125:
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(n))
		header = append(header, ext[:]...)
	}

	body := payload
	if mask {
		var key [4]byte
		if _, err := rand.Read(key[:]); err != nil {
			return err
		}
		header = append(header, key[:]...)
		body = make([]byte, n)
		for i := 0; i < n; i++ {
			body[i] = payload[i] ^ key[i%4]
		}
	}
	if _, err := w.Write(header); err != nil {
		return err
	}
	if len(body) > 0 {
		if _, err := w.Write(body); err != nil {
			return err
		}
	}
	return nil
}

func readFrame(r *bufio.Reader) (fin bool, opcode byte, payload []byte, err error) {
	b0, err := r.ReadByte()
	if err != nil {
		return false, 0, nil, err
	}
	b1, err := r.ReadByte()
	if err != nil {
		return false, 0, nil, err
	}
	fin = b0&0x80 != 0
	opcode = b0 & 0x0F
	masked := b1&0x80 != 0

	length := int64(b1 & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(r, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(r, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = int64(binary.BigEndian.Uint64(ext[:]))
	}
	if length < 0 || length > wsMaxFrameSize {
		return false, 0, nil, fmt.Errorf("plugin: websocket frame too large (%d bytes)", length)
	}

	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(r, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload = make([]byte, length)
	if _, err = io.ReadFull(r, payload); err != nil {
		return false, 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return fin, opcode, payload, nil
}
