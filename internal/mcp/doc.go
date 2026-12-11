// Package mcp is the Model Context Protocol wire for omni: JSON-RPC 2.0 over
// Streamable HTTP, one message per POST, answered with a plain JSON body.
//
// It is protocol only. The tools, resources and the engine they call live
// with the caller; this package knows nothing of schemas or queries and
// imports nothing from mci (mci depends on omni, not the reverse).
//
// Invariants: every request carrying an id receives exactly one response
// with that id, even when a tool panics; a notification never receives one;
// a tool's error is isError content, never a protocol error; a request whose
// Origin header names another host is refused (DNS-rebinding guard).
package mcp
