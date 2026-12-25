package plugin

import (
	"fmt"

	"example.com/omni/internal/pluginproto"
)

// Codes a handler can attach to an error with CodedError, so the caller
// sees a decision instead of a fault. See pluginproto for their meaning.
const (
	CodeNotAllowed          = pluginproto.CodeNotAllowed
	CodeRateLimited         = pluginproto.CodeRateLimited
	CodeUnsupported         = pluginproto.CodeUnsupported
	CodeNotFound            = pluginproto.CodeNotFound
	CodeFreshSignInRequired = pluginproto.CodeFreshSignInRequired
)

// CodedError is a handler error that reaches the caller with Code as its
// rpc.error code instead of HANDLER_ERROR. Return one (or wrap one) when the
// caller must distinguish a deliberate answer from a failure: the server
// treats NOT_ALLOWED as a refusal it must honour, never as an outage to
// work around.
type CodedError struct {
	Code    string
	Message string
}

func (e *CodedError) Error() string { return e.Message }

// Refusef builds a CodedError with a formatted message.
func Refusef(code, format string, args ...any) error {
	return &CodedError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// TransportError wraps a low-level failure: HTTP non-2xx, network
// dial errors, decode failures on the response envelope. Callers
// can match against it with errors.Is for retry decisions.
type TransportError struct {
	Op  string // "execute", "dial", "decode", ...
	Err error
}

func (e *TransportError) Error() string { return fmt.Sprintf("plugin: %s: %v", e.Op, e.Err) }
func (e *TransportError) Unwrap() error { return e.Err }

// GraphQLError is a single error entry from a GraphQL response's
// `errors` array. The codegen engine produces structured ones for
// validation failures and permission denials; raw query errors come
// back with just Message populated.
type GraphQLError struct {
	Message    string         `json:"message"`
	Path       []string       `json:"path,omitempty"`
	Extensions map[string]any `json:"extensions,omitempty"`
}

func (e *GraphQLError) Error() string {
	if len(e.Path) > 0 {
		return fmt.Sprintf("plugin: graphql error at %v: %s", e.Path, e.Message)
	}
	return "plugin: graphql error: " + e.Message
}

// GraphQLErrors is returned when a response carries more than one
// error entry. Indexing into it picks the first; callers wanting the
// full list iterate.
type GraphQLErrors []*GraphQLError

func (es GraphQLErrors) Error() string {
	if len(es) == 0 {
		return "plugin: empty graphql error list"
	}
	if len(es) == 1 {
		return es[0].Error()
	}
	return fmt.Sprintf("plugin: %d graphql errors (first: %s)", len(es), es[0].Message)
}

// SubscriptionError is returned by the subscriber when the protocol
// itself reports a problem — server-sent error frame, complete frame
// arriving when not expected, bad connection_ack. Treat as a signal
// that the subscription needs a fresh connection.
type SubscriptionError struct {
	Field string // subscription field that failed
	Cause string // server-supplied reason, when available
}

func (e *SubscriptionError) Error() string {
	if e.Cause == "" {
		return fmt.Sprintf("plugin: subscription %q failed", e.Field)
	}
	return fmt.Sprintf("plugin: subscription %q failed: %s", e.Field, e.Cause)
}
