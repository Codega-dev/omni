package inbound

import (
	"context"
	"errors"
	"testing"
)

type fakeSource struct {
	fetched  []Fetched
	marked   []uint32
	fetchErr error
}

func (f *fakeSource) Fetch(ctx context.Context) ([]Fetched, error) {
	if f.fetchErr != nil {
		return nil, f.fetchErr
	}
	return f.fetched, nil
}

func (f *fakeSource) MarkSeen(ctx context.Context, uids []uint32) error {
	f.marked = append(f.marked, uids...)
	return nil
}

func (f *fakeSource) Close() error { return nil }

func TestPollOnceRoutesNewAndThreaded(t *testing.T) {
	raw1 := "From: a@example.com\r\nSubject: help\r\nMessage-ID: <n1>\r\nContent-Type: text/plain\r\n\r\nbody\r\n"
	raw2 := "From: b@example.com\r\nSubject: Re: help\r\nMessage-ID: <n2>\r\nIn-Reply-To: <out-1>\r\nContent-Type: text/plain\r\n\r\nthanks\r\n"
	src := &fakeSource{fetched: []Fetched{{UID: 1, Raw: []byte(raw1)}, {UID: 2, Raw: []byte(raw2)}}}
	var got []Decision
	owner := func(ctx context.Context, handler string, msg Message, ticket string, d Decision) error {
		if handler != "helpdesk.mail.receive" {
			t.Fatalf("handler = %q", handler)
		}
		got = append(got, d)
		if d == DecisionReply && ticket != "ticket-9" {
			t.Fatalf("reply ticket = %q", ticket)
		}
		return nil
	}
	cfg := PollConfig{Handler: "helpdesk.mail.receive", Known: map[string]string{"<out-1>": "ticket-9"}}
	if err := PollOnce(context.Background(), src, cfg, owner); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != DecisionNew || got[1] != DecisionReply {
		t.Fatalf("decisions = %v", got)
	}
	if len(src.marked) != 2 {
		t.Fatalf("marked = %v, want both uids on owner-ok", src.marked)
	}
}

func TestPollOnceSkipsLoopsButMarks(t *testing.T) {
	raw := "From: x@example.com\r\nSubject: s\r\nMessage-ID: <n3>\r\nAuto-Submitted: auto-replied\r\nContent-Type: text/plain\r\n\r\nb\r\n"
	src := &fakeSource{fetched: []Fetched{{UID: 7, Raw: []byte(raw)}}}
	called := false
	owner := func(ctx context.Context, handler string, msg Message, ticket string, d Decision) error {
		called = true
		return nil
	}
	if err := PollOnce(context.Background(), src, PollConfig{Handler: "h"}, owner); err != nil {
		t.Fatal(err)
	}
	if called || len(src.marked) != 1 {
		t.Fatalf("called=%v marked=%v, want skip+mark", called, src.marked)
	}
}

func TestPollOnceOwnerFailureLeavesUnseen(t *testing.T) {
	raw := "From: a@example.com\r\nSubject: s\r\nMessage-ID: <n4>\r\nContent-Type: text/plain\r\n\r\nb\r\n"
	src := &fakeSource{fetched: []Fetched{{UID: 9, Raw: []byte(raw)}}}
	owner := func(ctx context.Context, handler string, msg Message, ticket string, d Decision) error {
		return errors.New("down")
	}
	if err := PollOnce(context.Background(), src, PollConfig{Handler: "h"}, owner); err == nil {
		t.Fatal("owner failure must surface for retry")
	}
	if len(src.marked) != 0 {
		t.Fatalf("marked=%v, want nothing on failure", src.marked)
	}
}
