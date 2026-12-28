package main

import (
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

var errTest = errors.New("test failure")

type fakeS3Client struct {
	url, region string
	err         error
}

func (f fakeS3Client) AuthorizeS3() error           { return f.err }
func (f fakeS3Client) S3Endpoint() (string, string) { return f.url, f.region }

// TestPgBackRestSetup_FullStartNoSecrets captures every command line and
// log line of a full start (setup + a schedule pass) and finds neither the
// application key nor the key id in them.
func TestPgBackRestSetup_FullStartNoSecrets(t *testing.T) {
	dir := t.TempDir()
	withCfg(t, func(c *Config) {
		c.B2KeyID, c.B2AppKey, c.B2Bucket, c.B2Prefix = "SECRET-KID-123", "SECRET-APP-456", "b", "backups/dom"
		c.PgDataDir = dir + "/data"
		c.PgBackRestConfig = dir + "/pgbackrest.conf"
		c.PGHost, c.PGUser, c.PGDatabase, c.PgUnit = "/var/run/postgresql", "postgres", "omni", "postgresql-18.service"
	})
	logLines := setLogCapture(t)
	r := &fakeRunner{respond: func(name string, args []string) ([]byte, error) {
		switch {
		case name == "pgbackrest" && contains(args, "info") && contains(args, "--output=json"):
			return []byte(`[{"name":"omni","backup":[]}]`), nil
		case name == "pgbackrest" && contains(args, "info"):
			return nil, errors.New("no stanza")
		case name == "pgbackrest" && contains(args, "stanza-create"):
			return nil, nil
		case contains(args, "current_setting"):
			return []byte("on|" + pgBackRestArchiveCommand() + "|300"), nil
		case contains(args, "extversion"):
			return []byte("2.32.0"), nil
		}
		return nil, nil
	}}
	withRunner(t, r)
	oldAvail, oldExists := pgBackRestExists, pgUnitExists
	pgBackRestExists = func() bool { return true }
	pgUnitExists = func(string) bool { return true }
	t.Cleanup(func() { pgBackRestExists, pgUnitExists = oldAvail, oldExists })

	pgBackRestSetup(fakeS3Client{url: "https://s3.example.com", region: "us-west-004"})
	st := &localState{LastBackupAt: map[string]string{}, LastPgBackRestExpire: time.Now().Format(time.RFC3339)}
	pgBackRestSchedule(st, time.Now(), &backupBackoff{})

	for _, c := range r.all() {
		if strings.Contains(c, "SECRET-KID-123") || strings.Contains(c, "SECRET-APP-456") {
			t.Errorf("secret on command line: %s", c)
		}
	}
	for _, l := range *logLines {
		if strings.Contains(l, "SECRET-KID-123") || strings.Contains(l, "SECRET-APP-456") {
			t.Errorf("secret in log: %s", l)
		}
	}
}

// TestPgBackRestFailure_DoesNotBlockDumps: every pgBackRest command fails;
// the dump tiers still store their copies.
func TestPgBackRestFailure_DoesNotBlockDumps(t *testing.T) {
	withCfg(t, func(c *Config) { c.B2Prefix = "backups" })
	oldDump := dumpDBFunc
	t.Cleanup(func() { dumpDBFunc = oldDump })
	dumpDBFunc = func() ([]byte, error) { return []byte("dump"), nil }
	r := &fakeRunner{respond: func(name string, args []string) ([]byte, error) {
		return nil, errors.New("pgbackrest: boom")
	}}
	withRunner(t, r)
	oldAvail, oldExists := pgBackRestExists, pgUnitExists
	pgBackRestExists = func() bool { return true }
	pgUnitExists = func(string) bool { return true }
	t.Cleanup(func() { pgBackRestExists, pgUnitExists = oldAvail, oldExists })

	st := &localState{LastBackupAt: map[string]string{}}
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	// Schedule must not panic or stop the pass.
	pgBackRestSchedule(st, now, &backupBackoff{})
	store := newFakeStore()
	backupPass(store, st, &backupBackoff{}, now)
	if len(store.uploaded) == 0 {
		t.Errorf("dump tiers stored nothing after pgBackRest failure; uploads=%v", store.uploaded)
	}
}

// TestPgBackRestFailure_StillSignalsREADY: every pgBackRest command fails
// during setup; the agent still reaches sdNotifyReady. runAgent's start
// sequence is reproduced here with a fake notify socket: pgBackRestSetup
// must return (logging), then sdNotifyReady writes READY=1.
func TestPgBackRestFailure_StillSignalsREADY(t *testing.T) {
	dir := t.TempDir()
	withCfg(t, func(c *Config) {
		c.B2KeyID, c.B2AppKey, c.B2Bucket, c.B2Prefix = "kid", "appkey", "b", "backups"
		c.PgDataDir = dir + "/data"
		c.PgBackRestConfig = dir + "/pgbackrest.conf"
		c.PGHost, c.PGUser, c.PGDatabase, c.PgUnit = "/var/run/postgresql", "postgres", "omni", "postgresql-18.service"
	})
	r := &fakeRunner{respond: func(name string, args []string) ([]byte, error) {
		return nil, errors.New("pgbackrest: boom")
	}}
	withRunner(t, r)
	oldAvail, oldExists := pgBackRestExists, pgUnitExists
	pgBackRestExists = func() bool { return true }
	pgUnitExists = func(string) bool { return true }
	t.Cleanup(func() { pgBackRestExists, pgUnitExists = oldAvail, oldExists })

	// Fake notify socket (unix datagram): sdNotifyReady writes READY=1 here.
	sockPath := dir + "/notify"
	addr := &net.UnixAddr{Name: sockPath, Net: "unixgram"}
	ln, err := net.ListenUnixgram("unixgram", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ready := make(chan []byte, 1)
	go func() {
		buf := make([]byte, 64)
		n, _, err := ln.ReadFromUnix(buf)
		if err == nil {
			ready <- buf[:n]
		}
	}()
	t.Setenv("NOTIFY_SOCKET", sockPath)

	// Setup with every command failing must not abort the start sequence.
	pgBackRestSetup(fakeS3Client{url: "https://s3.example.com", region: "us-west-004"})
	sdNotifyReady()

	select {
	case got := <-ready:
		if string(got) != "READY=1\n" {
			t.Errorf("notify got %q, want READY=1", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("READY not signalled after pgBackRest failure")
	}
}
