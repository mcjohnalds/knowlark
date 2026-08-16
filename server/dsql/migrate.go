package dsql

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/awslabs/aurora-dsql-connectors/go/pgx/occretry"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	migrateTimeout = 5 * time.Minute
	ddlAttempts    = 5
)

// ExecDDL runs every statement in one round trip. This is faster than
// executing DDL statements over multiple trips.
func ExecDDL(ctx context.Context, pool *pgxpool.Pool, stmts []string) error {
	var err error
	for range ddlAttempts {
		if err = execDDL(ctx, pool, stmts); err == nil {
			return nil
		}
		if !occretry.IsOCCError(err) {
			return err
		}
	}
	return err
}

func execDDL(ctx context.Context, pool *pgxpool.Pool, stmts []string) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()

	p := conn.Conn().PgConn().StartPipeline(ctx)
	for _, sql := range stmts {
		p.SendQueryParams(sql, nil, nil, nil, nil)
		p.SendPipelineSync()
	}
	if err := p.Flush(); err != nil {
		p.Close()
		return err
	}

	var failure error
	for {
		result, err := p.GetResults()
		if err != nil {
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) {
				p.Close()
				return err
			}
			if failure == nil {
				failure = err
			}
			continue
		}
		if result == nil {
			break
		}
		if reader, ok := result.(*pgconn.ResultReader); ok {
			if _, err := reader.Close(); err != nil && failure == nil {
				failure = err
			}
		}
	}
	if err := p.Close(); err != nil {
		return err
	}
	return failure
}

func Migrate(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger) error {
	ctx, cancel := context.WithTimeout(ctx, migrateTimeout)
	defer cancel()

	err := execWithRetry(ctx, pool, `
		CREATE TABLE IF NOT EXISTS schema_version (
			id      integer NOT NULL,
			version integer NOT NULL,
			PRIMARY KEY (id)
		)
	`)
	if err != nil {
		return fmt.Errorf("create schema_version: %w", err)
	}
	current, err := readVersion(ctx, pool)
	if err != nil {
		return err
	}

	ms := []migration{
		{8, runMigration8},
	}
	for _, m := range ms {
		if m.version <= current {
			continue
		}
		if err := m.run(ctx, pool, log); err != nil {
			return fmt.Errorf("migration %d: %w", m.version, err)
		}
		if err := writeVersion(ctx, pool, log, m.version); err != nil {
			return err
		}
	}
	return nil
}

type migration struct {
	version int
	run     func(context.Context, *pgxpool.Pool, *slog.Logger) error
}

func runMigration8(
	ctx context.Context, pool *pgxpool.Pool, log *slog.Logger,
) error {
	err := ExecDDL(ctx, pool, []string{
		"DROP TABLE IF EXISTS users",
		"DROP TABLE IF EXISTS login_codes",
		"DROP TABLE IF EXISTS one_time_passwords",
		"DROP TABLE IF EXISTS authorization_codes",
		"DROP TABLE IF EXISTS refresh_grants",
		"DROP TABLE IF EXISTS authorized_clients",
		"DROP TABLE IF EXISTS topics",
		"DROP TABLE IF EXISTS concepts",
		"DROP TABLE IF EXISTS attempts",
	})
	if err != nil {
		return err
	}
	err = ExecDDL(ctx, pool, []string{`
		CREATE TABLE IF NOT EXISTS users (
			id            uuid        NOT NULL,
			email_address text        NOT NULL,
			created_at    timestamptz NOT NULL,
			PRIMARY KEY (id),
			UNIQUE (email_address)
		)
	`, `
		CREATE TABLE IF NOT EXISTS one_time_passwords (
			id            uuid        NOT NULL,
			email_address text        NOT NULL,
			hash          text        NOT NULL,
			attempts      integer     NOT NULL,
			expires_at    timestamptz NOT NULL,
			PRIMARY KEY (id),
			UNIQUE (email_address)
		)
	`, `
		CREATE TABLE IF NOT EXISTS authorization_codes (
			id             uuid        NOT NULL,
			code_hash      text        NOT NULL,
			grant_id       uuid        NOT NULL,
			user_id        uuid        NOT NULL,
			client_id      text        NOT NULL,
			redirect_uri   text        NOT NULL,
			code_challenge text        NOT NULL,
			used           boolean     NOT NULL,
			expires_at     timestamptz NOT NULL,
			PRIMARY KEY (id),
			UNIQUE (code_hash)
		)
	`, `
		CREATE TABLE IF NOT EXISTS refresh_grants (
			id        uuid    NOT NULL,
			user_id   uuid    NOT NULL,
			client_id text    NOT NULL,
			rotation  integer NOT NULL,
			PRIMARY KEY (id)
		)
	`, `
		CREATE TABLE IF NOT EXISTS authorized_clients (
			id        uuid NOT NULL,
			user_id   uuid NOT NULL,
			client_id text NOT NULL,
			PRIMARY KEY (id),
			UNIQUE (user_id, client_id)
		)
	`, `
		CREATE TABLE IF NOT EXISTS topics (
			id      uuid NOT NULL,
			user_id uuid NOT NULL,
			content text NOT NULL,
			PRIMARY KEY (id)
		)
	`, `
		CREATE TABLE IF NOT EXISTS concepts (
			id       uuid NOT NULL,
			topic_id uuid NOT NULL,
			PRIMARY KEY (id)
		)
	`, `
		CREATE TABLE IF NOT EXISTS attempts (
			id         uuid        NOT NULL,
			concept_id uuid        NOT NULL,
			created_at timestamptz NOT NULL,
			question   text        NOT NULL,
			answer     text        NOT NULL,
			score      integer     NOT NULL,
			PRIMARY KEY (id)
		)
	`})
	if err != nil {
		return err
	}
	err = createIndex(
		ctx, pool, log, "topics_user_id_idx", "topics (user_id)")
	if err != nil {
		return err
	}
	err = createIndex(
		ctx, pool, log, "concepts_topic_id_idx", "concepts (topic_id)")
	if err != nil {
		return err
	}
	return createIndex(
		ctx, pool, log, "attempts_concept_id_idx", "attempts (concept_id)")
}

func createIndex(
	ctx context.Context, pool *pgxpool.Pool, log *slog.Logger,
	name string, target string,
) error {
	stmt := fmt.Sprintf(
		"CREATE INDEX ASYNC IF NOT EXISTS %s ON %s", name, target)

	var job *string
	err := occretry.Retry(ctx, occretry.DefaultConfig(), func() error {
		job = nil
		err := pool.QueryRow(ctx, stmt).Scan(&job)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("create index %s: %w", name, err)
	}
	if job == nil {
		return nil
	}
	log.InfoContext(ctx, "waiting for an index build",
		"index", name, "job", *job)

	var built bool
	err = pool.QueryRow(ctx, "CALL sys.wait_for_job(@job)",
		pgx.NamedArgs{"job": *job}).Scan(&built)
	if err != nil {
		return fmt.Errorf("wait for index %s: %w", name, err)
	}
	if built {
		return nil
	}
	drop := "DROP INDEX " + pgx.Identifier{name}.Sanitize()
	if err := execWithRetry(ctx, pool, drop); err != nil {
		return fmt.Errorf(
			"drop invalid index %s: %w",
			name, err)
	}
	return fmt.Errorf("index %s build failed", name)
}

func readVersion(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	var version int
	err := pool.QueryRow(
		ctx, "SELECT version FROM schema_version WHERE id = 1").Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read schema_version: %w", err)
	}
	return version, nil
}

func writeVersion(
	ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, version int,
) error {
	err := execWithRetry(ctx, pool, `
		INSERT INTO schema_version (id, version)
		VALUES (1, @version)
		ON CONFLICT (id) DO UPDATE SET version = EXCLUDED.version
	`, pgx.NamedArgs{"version": version})
	if err != nil {
		return fmt.Errorf("write schema_version %d: %w", version, err)
	}
	log.InfoContext(ctx, "applied a migration", "version", version)
	return nil
}
