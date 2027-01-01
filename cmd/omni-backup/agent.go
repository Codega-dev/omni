package main

import (
	"fmt"
	"log"
	"net"
	"time"

	"example.com/omni/internal/b2"
	"example.com/omni/platform"
)

func sdNotifyReady() {
	sock := platform.NotifySocket()
	if sock == "" {
		return
	}
	addr := &net.UnixAddr{Name: sock, Net: "unixgram"}
	conn, err := net.DialUnix("unixgram", nil, addr)
	if err != nil {
		log.Printf("sd_notify: %v", err)
		return
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("READY=1\n")); err != nil {
		log.Printf("sd_notify write: %v", err)
	}
}

func runAgent() error {
	client := b2.New(cfg.B2KeyID, cfg.B2AppKey, cfg.B2Bucket)
	if err := client.Authorize(); err != nil {
		return fmt.Errorf("b2 auth: %w", err)
	}

	st, err := loadState()
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}

	// Restore check must finish before signaling READY=1 so that omni.service
	// and the plugin services start against a consistent database.
	// restoreIfNeeded renders the pgBackRest config itself before its
	// info/restore, so they can find the repository; pgBackRestSetup
	// below (after the restore) only ensures the stanza and archive
	// settings.
	if err := restoreIfNeeded(client, st); err != nil {
		// Stop here rather than go on: with an empty database the server
		// would start blank and its backups would become the newest ones.
		return fmt.Errorf("restore: %w", err)
	}
	if err := restorePaths(client); err != nil {
		log.Printf("restore paths: %v (continuing)", err)
	}
	// pgBackRest setup after the restore check: write its config, create
	// the stanza, ensure archiving. Best-effort — failures log and the
	// agent still signals READY.
	pgBackRestClient = client
	if err := pgBackRestSetup(newS3Client()); err != nil {
		log.Printf("pgbackrest: setup: %v (the background pass retries)", err)
	}
	if err := saveState(st); err != nil {
		log.Printf("save state: %v", err)
	}

	// Bind the on-demand socket before signaling READY=1 so that
	// omni.service, ordered after that READY, never races the bind.
	// A listen failure is non-fatal: the daemon still runs its schedule,
	// and migrations fall back to explicit authorization.
	ln, err := listenBackupSocket()
	if err != nil {
		log.Printf("backup socket: listen %s: %v (on-demand backups unavailable)", backupSockPath(), err)
		ln = nil
	}

	sdNotifyReady()

	if ln != nil {
		go serveBackupSocket(ln, client, st)
	}

	// backoff gates the scheduled tier loop after a failure; the
	// on-demand socket path never consults it.
	backoff := &backupBackoff{}
	// pgBackoff is the pgBackRest pass's own, so its failures never delay a dump tier.
	pgBackoff := &backupBackoff{}
	// auditBackoff is the audit archive's own.
	auditBackoff := &backupBackoff{}
	runBackupPass := func(now time.Time) {
		walPassAsync(now)
		testRestorePassAsync(st, now)
		// pgBackRest base backups run in the background,
		// one pass at a time, and never hold backupMu while they run: a
		// multi-hour base backup must not delay the dump tiers, the audit
		// archive, the path backups or a schema change's pre-migration backup.
		pgBackRestScheduleAsync(st, now, pgBackoff)
		// Shared with the on-demand endpoint: one backup writer
		// at a time, so a triggered pre-migration backup and a
		// scheduled tier backup never interleave state.
		backupMu.Lock()
		defer backupMu.Unlock()
		backupPass(client, st, backoff, now)
		// Cold audit months: detached trail partitions archive to B2
		// (verified, then dropped locally) at most once a day. Same
		// agent, same credentials, same state file as the DB tiers —
		// the trail's retention lifecycle rides the backup strategy
		// instead of growing a second one.
		if auditArchiveDue(st.LastAuditArchive, now) && !b2Limit.reached(now) && auditBackoff.allowed(now) {
			if err := archiveAuditPartitions(client, st, now); err != nil {
				b2Limit.note(err, now)
				auditBackoff.recordFailure(now)
				log.Printf("audit-archive: %v", err)
			} else {
				auditBackoff.recordSuccess()
				st.LastAuditArchive = now.UTC().Format(time.RFC3339)
			}
		}
		if err := backupPaths(client, st, now); err != nil {
			log.Printf("backup paths: %v", err)
		}
		if err := saveState(st); err != nil {
			log.Printf("save state: %v", err)
		}
	}

	// One immediate pass so a new/replaced droplet records its first backup
	// health timestamp instead of waiting 60s for the first tick.
	runBackupPass(time.Now())

	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		now := <-ticker.C
		runBackupPass(now)
	}
}
