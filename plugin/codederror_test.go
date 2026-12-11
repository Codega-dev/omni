package plugin

import (
	"errors"
	"fmt"
	"testing"
)

func TestHandlerErrorCode(t *testing.T) {
	refusal := Refusef(CodeNotAllowed, "no")
	cases := []struct {
		err  error
		want string
	}{
		{refusal, CodeNotAllowed},
		{fmt.Errorf("wrapped: %w", refusal), CodeNotAllowed},
		{Refusef(CodeRateLimited, "later"), CodeRateLimited},
		{errors.New("boom"), "HANDLER_ERROR"},
		{&CodedError{Message: "no code"}, "HANDLER_ERROR"},
	}
	for _, c := range cases {
		if got := handlerErrorCode(c.err); got != c.want {
			t.Errorf("handlerErrorCode(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}
