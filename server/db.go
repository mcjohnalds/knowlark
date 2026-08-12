package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/awslabs/aurora-dsql-connectors/go/pgx/dsql"
	"github.com/awslabs/aurora-dsql-connectors/go/pgx/occretry"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	openTimeout    = time.Second
	queryTimeout   = time.Second
	txTimeout      = 2 * time.Second
	migrateTimeout = time.Minute
)

const versionTable = `CREATE TABLE IF NOT EXISTS schema_migrations (
  version text NOT NULL,
  PRIMARY KEY (version)
)`

type migration struct {
	version    string
	statements []string
}

var migrations = []migration{{
	version: "20260812-foos",
	statements: []string{
		`CREATE TABLE IF NOT EXISTS foos (
			id  uuid NOT NULL,
			bar text NOT NULL,
			PRIMARY KEY (id)
		)`,
	},
}, {
	version: "20260812-auth",
	statements: []string{
		`CREATE TABLE IF NOT EXISTS authorization_codes (
			code_hash      text        NOT NULL,
			grant_id       uuid        NOT NULL,
			user_id        uuid        NOT NULL,
			client_id      text        NOT NULL,
			redirect_uri   text        NOT NULL,
			code_challenge text        NOT NULL,
			used           boolean     NOT NULL,
			expires_at     timestamptz NOT NULL,
			PRIMARY KEY (code_hash)
		)`,
		`CREATE TABLE IF NOT EXISTS refresh_grants (
			id        uuid    NOT NULL,
			user_id   uuid    NOT NULL,
			client_id text    NOT NULL,
			rotation  integer NOT NULL,
			PRIMARY KEY (id)
		)`,
		`CREATE TABLE IF NOT EXISTS authorized_clients (
			user_id   uuid NOT NULL,
			client_id text NOT NULL,
			PRIMARY KEY (user_id, client_id)
		)`,
	},
}}

func openDB(ctx context.Context, endpoint string) (*pgxpool.Pool, error) {
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()

	pool, err := dsql.NewPool(ctx, dsql.Config{Host: endpoint})
	if err != nil {
		return nil, fmt.Errorf("cannot open the database: %w", err)
	}
	return pool, nil
}

func migrate(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger) error {
	retry := occretry.DefaultConfig()
	if err := occretry.ExecWithRetry(ctx, pool, retry, versionTable); err != nil {
		return fmt.Errorf("cannot create schema_migrations: %w", err)
	}
	applied, err := appliedVersions(ctx, pool)
	if err != nil {
		return err
	}

	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		log.InfoContext(ctx, "applying a migration", "version", m.version)
		for _, stmt := range m.statements {
			if err := occretry.ExecWithRetry(ctx, pool, retry, stmt); err != nil {
				return fmt.Errorf("migration %s failed: %w", m.version, err)
			}
		}
		if err := occretry.ExecWithRetry(ctx, pool, retry,
			"INSERT INTO schema_migrations (version) VALUES ($1) ON CONFLICT DO NOTHING",
			m.version); err != nil {
			return fmt.Errorf("cannot record migration %s: %w", m.version, err)
		}
	}
	return nil
}

func appliedVersions(ctx context.Context, pool *pgxpool.Pool) (map[string]bool, error) {
	rows, err := pool.Query(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return nil, fmt.Errorf("cannot read schema_migrations: %w", err)
	}
	defer rows.Close()

	applied := map[string]bool{}
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return nil, err
		}
		applied[version] = true
	}
	return applied, rows.Err()
}
