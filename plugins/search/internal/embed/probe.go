package embed

import (
	"errors"
	"fmt"
	"strings"
)

// ErrMisconfigured reports an endpoint that answered but cannot embed: a
// non-200 status, a wrong model, or a vector width other than Dims. The
// fault will not fix itself, so the caller registers unconfigured with the
// reason instead of crash-looping.
//
// ErrUnreachable reports a transport fault (connection refused, DNS,
// timeout): the endpoint may come up on its own, so the caller exits
// non-zero and lets the supervisor retry.
var (
	ErrMisconfigured = errors.New("embed: misconfigured")
	ErrUnreachable   = errors.New("embed: unreachable")
)

// probeText is the single short input Probe embeds. Fixed so a probe
// failure is reproducible and never a function of caller data.
const probeText = "embed configuration probe"

// Probe embeds one short fixed string and requires exactly one vector of
// Dims floats. It classifies the failure so startup can route it: a
// transport error is operational (ErrUnreachable, wrapped); a response
// that arrives but is not a 200 with one Dims-long vector is
// configuration (ErrMisconfigured, wrapped).
func Probe(e Embedder) error {
	vecs, err := e.Embed([]string{probeText})
	if err != nil {
		if errors.Is(err, ErrMisconfigured) || errors.Is(err, ErrUnreachable) {
			return err
		}
		if isTransportErr(err) {
			return fmt.Errorf("%w: %v", ErrUnreachable, err)
		}
		return fmt.Errorf("%w: %v", ErrMisconfigured, err)
	}
	if len(vecs) != 1 {
		return fmt.Errorf("%w: probe: expected 1 vector, got %d", ErrMisconfigured, len(vecs))
	}
	if len(vecs[0]) != Dims {
		return fmt.Errorf("%w: probe: model returned %d dims, expected %d", ErrMisconfigured, len(vecs[0]), Dims)
	}
	return nil
}

// isTransportErr reports whether an unclassified embed error looks like the
// network never answered, as opposed to an answer that was wrong.
func isTransportErr(err error) bool {
	s := strings.ToLower(err.Error())
	for _, sub := range []string{
		"connection refused", "connection reset", "no such host",
		"timeout", "deadline exceeded", "temporary failure",
		"dial", "unreachable", "connection aborted", "network is unreachable",
	} {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
