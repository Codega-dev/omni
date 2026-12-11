package inbound

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

// Fetched is one unseen message: its UID (the seen cursor) and raw bytes.
type Fetched struct {
	UID uint32
	Raw []byte
}

// Source fetches unseen mail and advances the seen cursor. The poll loop
// programs to this interface; imapSource is the production dialer, tests
// substitute a slice.
type Source interface {
	Fetch(ctx context.Context) ([]Fetched, error)
	MarkSeen(ctx context.Context, uids []uint32) error
	Close() error
}

// IMAPConfig dials one inbox: host:port with implicit TLS (465) or
// STARTTLS upgrade (143/587), exactly the notify SMTP posture.
type IMAPConfig struct {
	Host     string
	Port     int
	Username string
	Password string
	UseTLS   bool
	Mailbox  string
}

func (c IMAPConfig) addr() string {
	return fmt.Sprintf("%s:%d", c.Host, c.Port)
}

// imapSource polls one IMAP INBOX for UNSEEN messages.
type imapSource struct {
	cfg IMAPConfig
	c   *client.Client
}

// NewIMAPSource validates config without dialing: the loop dials per
// poll so a down server degrades to retried ticks, never a dead
// process. Cancellation rides the poll context (go-imap dials without
// one); the login races ctx so a hung server cannot wedge the loop.
func NewIMAPSource(cfg IMAPConfig) (Source, error) {
	if cfg.Host == "" || cfg.Username == "" || cfg.Password == "" {
		return nil, fmt.Errorf("inbound: imap host, username, and password are required")
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		return nil, fmt.Errorf("inbound: bad imap port %d", cfg.Port)
	}
	if cfg.Mailbox == "" {
		cfg.Mailbox = "INBOX"
	}
	return &imapSource{cfg: cfg}, nil
}

func (s *imapSource) dial(ctx context.Context) (*client.Client, error) {
	var c *client.Client
	var err error
	if s.cfg.UseTLS {
		c, err = client.DialTLS(s.cfg.addr(), nil)
	} else {
		c, err = client.Dial(s.cfg.addr())
	}
	if err != nil {
		return nil, fmt.Errorf("inbound: dial: %w", err)
	}
	done := make(chan error, 1)
	go func() {
		var loginErr error
		if !s.cfg.UseTLS {
			if sup, err := c.SupportStartTLS(); err == nil && sup {
				loginErr = c.StartTLS(&tls.Config{ServerName: s.cfg.Host})
			}
		}
		if loginErr == nil {
			loginErr = c.Login(s.cfg.Username, s.cfg.Password)
		}
		done <- loginErr
	}()
	select {
	case <-ctx.Done():
		c.Logout()
		return nil, ctx.Err()
	case loginErr := <-done:
		if loginErr != nil {
			c.Logout()
			return nil, fmt.Errorf("inbound: login: %w", loginErr)
		}
	}
	return c, nil
}

// Fetch selects the mailbox, searches UNSEEN, and pulls full bodies.
func (s *imapSource) Fetch(ctx context.Context) ([]Fetched, error) {
	c, err := s.dial(ctx)
	if err != nil {
		return nil, err
	}
	s.c = c
	if _, err := c.Select(s.cfg.Mailbox, false); err != nil {
		c.Logout()
		s.c = nil
		return nil, fmt.Errorf("inbound: select: %w", err)
	}
	criteria := imap.NewSearchCriteria()
	criteria.WithoutFlags = []string{imap.SeenFlag}
	uids, err := c.UidSearch(criteria)
	if err != nil {
		c.Logout()
		s.c = nil
		return nil, fmt.Errorf("inbound: search: %w", err)
	}
	if len(uids) == 0 {
		c.Logout()
		s.c = nil
		return nil, nil
	}
	seqset := new(imap.SeqSet)
	seqset.AddNum(uids...)
	section := &imap.BodySectionName{}
	items := []imap.FetchItem{section.FetchItem(), imap.FetchUid}
	messages := make(chan *imap.Message, len(uids))
	done := make(chan error, 1)
	go func() { done <- c.UidFetch(seqset, items, messages) }()
	var out []Fetched
	for msg := range messages {
		r := msg.GetBody(section)
		if r == nil {
			continue
		}
		raw, err := io.ReadAll(r)
		if err != nil {
			continue
		}
		out = append(out, Fetched{UID: msg.Uid, Raw: raw})
	}
	if err := <-done; err != nil {
		c.Logout()
		s.c = nil
		return nil, fmt.Errorf("inbound: fetch: %w", err)
	}
	return out, nil
}

// MarkSeen flags uids Seen so the next poll skips them: skipped mail
// (loops, allowlist misses) is marked too — the decision is logged,
// and refetching a verdict forever is a loop of our own making.
func (s *imapSource) MarkSeen(ctx context.Context, uids []uint32) error {
	if len(uids) == 0 || s.c == nil {
		return nil
	}
	seqset := new(imap.SeqSet)
	seqset.AddNum(uids...)
	op := imap.FormatFlagsOp(imap.AddFlags, true)
	if err := s.c.UidStore(seqset, op, []interface{}{imap.SeenFlag}, nil); err != nil {
		return fmt.Errorf("inbound: mark seen: %w", err)
	}
	return nil
}

func (s *imapSource) Close() error {
	if s.c == nil {
		return nil
	}
	c := s.c
	s.c = nil
	return c.Logout()
}
