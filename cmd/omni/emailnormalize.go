package main

import (
	"context"
	"fmt"
	"log/slog"
)

// normalizeUserEmails lowercases stored user emails, so every sign-in path
// (the server's case-insensitive lookup, the auth plugin's exact GraphQL
// filter on a lowercased address) finds the same account and none creates
// a second one in another letter case. A row whose lowercase form another
// account already holds is left alone: merging two accounts is an
// operator's decision, so those are only counted and reported. Idempotent;
// runs on every boot.
//
// There is no unique index on lower(email): the schema DSL cannot declare
// one, and self-migration drops indexes the schema does not declare.
func normalizeUserEmails(ctx context.Context, db adminAuditDB, log *slog.Logger) error {
	tag, err := db.Exec(ctx, `
		UPDATE users u SET email = lower(u.email)
		 WHERE u.email <> lower(u.email)
		   AND NOT EXISTS (SELECT 1 FROM users o
		                    WHERE o.id <> u.id AND lower(o.email) = lower(u.email))`)
	if err != nil {
		return fmt.Errorf("normalize user emails: %w", err)
	}
	if n := tag.RowsAffected(); n > 0 {
		log.Info("user emails lowercased", "rows", n)
		auditAdmin(ctx, db, log, adminAuditEvent{Action: "users.normalize", ResourceType: "users",
			Message: fmt.Sprintf("lowercased %d stored email addresses", n), Source: "admin"})
	}
	var dup int
	if err := db.QueryRow(ctx, `
		SELECT count(*) FROM (SELECT 1 FROM users WHERE email IS NOT NULL
		                       GROUP BY lower(email) HAVING count(*) > 1) d`).Scan(&dup); err != nil {
		return fmt.Errorf("count case-duplicate emails: %w", err)
	}
	if dup > 0 {
		log.Warn("email addresses held by several accounts in different letter cases; merge them by hand",
			"addresses", dup)
	}
	return nil
}
