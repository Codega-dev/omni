package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// setupPostgres creates the omni-app Postgres role and the application
// database owned by that role. It is idempotent and is called from the RPM
// %post script (as the postgres superuser), not from the running server.
//
// adminURL is a superuser connection string; the database component is
// ignored — the function connects to the postgres maintenance database first,
// then to appDB to install the ltree extension. appDB is the application
// database name (typically "omni").
func setupPostgres(ctx context.Context, adminURL, appDB string) error {
	if strings.TrimSpace(adminURL) == "" {
		return nil
	}

	cfg, err := pgx.ParseConfig(adminURL)
	if err != nil {
		return fmt.Errorf("pgsetup: parse admin URL: %w", err)
	}

	// Phase 1: connect to the postgres maintenance database to create the
	// omni-app role and the application database.
	cfg.Database = "postgres"
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("pgsetup: connect to postgres: %w", err)
	}

	_, err = conn.Exec(ctx, `DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'omni-app') THEN
        CREATE ROLE "omni-app" LOGIN;
    END IF;
END
$$`)
	if err != nil {
		conn.Close(ctx)
		return fmt.Errorf("pgsetup: create role: %w", err)
	}

	var dbExists bool
	if err = conn.QueryRow(ctx,
		"SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)", appDB,
	).Scan(&dbExists); err != nil {
		conn.Close(ctx)
		return fmt.Errorf("pgsetup: check database: %w", err)
	}
	if !dbExists {
		// CREATE DATABASE cannot run inside a transaction block.
		if _, err = conn.Exec(ctx,
			"CREATE DATABASE "+pgx.Identifier{appDB}.Sanitize()+` OWNER "omni-app"`,
		); err != nil {
			conn.Close(ctx)
			return fmt.Errorf("pgsetup: create database %q: %w", appDB, err)
		}
	}
	conn.Close(ctx)

	// Phase 2: connect to the app database to install the ltree extension.
	// omni-app owns the database so it has full DDL privileges; no separate
	// GRANT statements are needed.
	cfg.Database = appDB
	appConn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("pgsetup: connect to %q: %w", appDB, err)
	}
	defer appConn.Close(ctx)

	if _, err = appConn.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS ltree`); err != nil {
		return fmt.Errorf("pgsetup: create extension: %w", err)
	}
	return nil
}
