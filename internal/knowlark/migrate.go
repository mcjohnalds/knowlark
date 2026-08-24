package knowlark

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/awslabs/aurora-dsql-connectors/go/pgx/occretry"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const dsqlMigrateTimeout = 5 * time.Minute

type migrateDSQLOptions struct {
	SkipIndexes bool
}

func migrateDSQL(
	ctx context.Context, pool *pgxpool.Pool, log *slog.Logger,
	opts migrateDSQLOptions,
) error {
	ctx, cancel := context.WithTimeout(ctx, dsqlMigrateTimeout)
	defer cancel()

	err := executeDSQLWithRetry(ctx, pool, `
		CREATE TABLE IF NOT EXISTS schema_version (
			id      integer NOT NULL,
			version integer NOT NULL,
			PRIMARY KEY (id)
		)
	`)
	if err != nil {
		return fmt.Errorf("create schema_version: %w", err)
	}
	current, err := readDSQLVersion(ctx, pool)
	if err != nil {
		return err
	}

	ms := []dsqlMigration{
		// Old migrations removed after compaction.
		{8, runDSQLMigration8},
		{9, runDSQLMigration9},
		{10, runDSQLMigration10},
		{11, runDSQLMigration11},
		{12, runDSQLMigration12},
	}
	for _, m := range ms {
		if m.version <= current {
			continue
		}
		if err := m.run(ctx, pool, log, opts); err != nil {
			return fmt.Errorf("dsqlMigration %d: %w", m.version, err)
		}
		if err := writeDSQLVersion(ctx, pool, log, m.version); err != nil {
			return err
		}
	}
	return nil
}

type dsqlMigration struct {
	version int
	run     func(
		context.Context, *pgxpool.Pool, *slog.Logger, migrateDSQLOptions,
	) error
}

func runDSQLMigration8(
	ctx context.Context, pool *pgxpool.Pool, log *slog.Logger,
	opts migrateDSQLOptions,
) error {
	err := executeDSQLDDLWithRetry(ctx, pool, []string{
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
		return fmt.Errorf("drop tables: %w", err)
	}
	err = executeDSQLDDLWithRetry(ctx, pool, []string{`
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
		return fmt.Errorf("create tables: %w", err)
	}
	if opts.SkipIndexes {
		return nil
	}
	err = createDSQLIndex(
		ctx, pool, log, "topics_user_id_idx", "topics (user_id)")
	if err != nil {
		return err
	}
	err = createDSQLIndex(
		ctx, pool, log, "concepts_topic_id_idx", "concepts (topic_id)")
	if err != nil {
		return err
	}
	return createDSQLIndex(
		ctx, pool, log, "attempts_concept_id_idx", "attempts (concept_id)")
}

func runDSQLMigration9(
	ctx context.Context, pool *pgxpool.Pool, log *slog.Logger,
	opts migrateDSQLOptions,
) error {
	err := executeDSQLDDLWithRetry(ctx, pool, []string{
		"DROP TABLE IF EXISTS attempts",
		"DROP TABLE IF EXISTS concepts",
		"DROP TABLE IF EXISTS topics",
	})
	if err != nil {
		return fmt.Errorf("drop quiz tables: %w", err)
	}
	err = executeDSQLDDLWithRetry(ctx, pool, []string{`
		CREATE TABLE IF NOT EXISTS topics (
			id        uuid    NOT NULL,
			user_id   uuid    NOT NULL,
			name      text    NOT NULL,
			content   text    NOT NULL,
			exhausted boolean NOT NULL,
			PRIMARY KEY (id)
		)
	`, `
		CREATE TABLE IF NOT EXISTS concepts (
			id       uuid NOT NULL,
			topic_id uuid NOT NULL,
			name     text NOT NULL,
			PRIMARY KEY (id)
		)
	`, `
		CREATE TABLE IF NOT EXISTS attempts (
			id         uuid        NOT NULL,
			concept_id uuid        NOT NULL,
			created_at timestamptz NOT NULL,
			question   text        NOT NULL,
			score      integer     NOT NULL,
			PRIMARY KEY (id)
		)
	`})
	if err != nil {
		return fmt.Errorf("create quiz tables: %w", err)
	}
	if opts.SkipIndexes {
		return nil
	}
	err = createDSQLIndex(
		ctx, pool, log, "topics_user_id_idx", "topics (user_id)")
	if err != nil {
		return err
	}
	err = createDSQLIndex(
		ctx, pool, log, "concepts_topic_id_idx", "concepts (topic_id)")
	if err != nil {
		return err
	}
	return createDSQLIndex(
		ctx, pool, log, "attempts_concept_id_idx", "attempts (concept_id)")
}

func runDSQLMigration10(
	ctx context.Context, pool *pgxpool.Pool, log *slog.Logger,
	opts migrateDSQLOptions,
) error {
	err := executeDSQLDDLWithRetry(ctx, pool, []string{
		"DROP TABLE IF EXISTS attempts",
	})
	if err != nil {
		return fmt.Errorf("drop attempts: %w", err)
	}
	err = executeDSQLDDLWithRetry(ctx, pool, []string{`
		CREATE TABLE IF NOT EXISTS attempts (
			id         uuid        NOT NULL,
			concept_id uuid        NOT NULL,
			created_at timestamptz NOT NULL,
			question   text        NOT NULL,
			correct    boolean     NOT NULL,
			PRIMARY KEY (id)
		)
	`})
	if err != nil {
		return fmt.Errorf("create attempts: %w", err)
	}
	if opts.SkipIndexes {
		return nil
	}
	return createDSQLIndex(
		ctx, pool, log, "attempts_concept_id_idx", "attempts (concept_id)")
}

func runDSQLMigration11(
	ctx context.Context, pool *pgxpool.Pool, log *slog.Logger,
	opts migrateDSQLOptions,
) error {
	err := executeDSQLDDLWithRetry(ctx, pool, []string{
		"DROP TABLE IF EXISTS attempts",
		"DROP TABLE IF EXISTS concepts",
		"DROP TABLE IF EXISTS topics",
	})
	if err != nil {
		return fmt.Errorf("drop quiz tables: %w", err)
	}
	err = executeDSQLDDLWithRetry(ctx, pool, []string{`
		CREATE TABLE IF NOT EXISTS topics (
			id        uuid    NOT NULL,
			user_id   uuid    NOT NULL,
			name      text    NOT NULL,
			content   text    NOT NULL,
			exhausted boolean NOT NULL,
			PRIMARY KEY (id),
			UNIQUE (user_id, name)
		)
	`, `
		CREATE TABLE IF NOT EXISTS concepts (
			id       uuid NOT NULL,
			topic_id uuid NOT NULL,
			name     text NOT NULL,
			PRIMARY KEY (id),
			UNIQUE (topic_id, name)
		)
	`, `
		CREATE TABLE IF NOT EXISTS attempts (
			id         uuid        NOT NULL,
			concept_id uuid        NOT NULL,
			created_at timestamptz NOT NULL,
			question   text        NOT NULL,
			correct    boolean     NOT NULL,
			PRIMARY KEY (id)
		)
	`})
	if err != nil {
		return fmt.Errorf("create quiz tables: %w", err)
	}
	if opts.SkipIndexes {
		return nil
	}
	return createDSQLIndex(
		ctx, pool, log, "attempts_concept_id_idx", "attempts (concept_id)")
}

func runDSQLMigration12(
	ctx context.Context, pool *pgxpool.Pool, log *slog.Logger,
	opts migrateDSQLOptions,
) error {
	err := executeDSQLDDLWithRetry(ctx, pool, []string{
		"DROP TABLE IF EXISTS attempts",
		"DROP TABLE IF EXISTS concepts",
		"DROP TABLE IF EXISTS topics",
	})
	if err != nil {
		return fmt.Errorf("drop quiz tables: %w", err)
	}
	err = executeDSQLDDLWithRetry(ctx, pool, []string{`
		CREATE TABLE IF NOT EXISTS topics (
			id         uuid        NOT NULL,
			user_id    uuid        NOT NULL,
			created_at timestamptz NOT NULL,
			name       text        NOT NULL,
			content    text        NOT NULL,
			exhausted  boolean     NOT NULL,
			PRIMARY KEY (id),
			UNIQUE (user_id, name)
		)
	`, `
		CREATE TABLE IF NOT EXISTS concepts (
			id         uuid        NOT NULL,
			topic_id   uuid        NOT NULL,
			created_at timestamptz NOT NULL,
			name       text        NOT NULL,
			PRIMARY KEY (id),
			UNIQUE (topic_id, name)
		)
	`, `
		CREATE TABLE IF NOT EXISTS attempts (
			id         uuid        NOT NULL,
			concept_id uuid        NOT NULL,
			created_at timestamptz NOT NULL,
			question   text        NOT NULL,
			correct    boolean     NOT NULL,
			PRIMARY KEY (id)
		)
	`})
	if err != nil {
		return fmt.Errorf("create quiz tables: %w", err)
	}
	if opts.SkipIndexes {
		return nil
	}
	return createDSQLIndex(
		ctx, pool, log, "attempts_concept_id_idx", "attempts (concept_id)")
}

func createDSQLIndex(
	ctx context.Context, pool *pgxpool.Pool, log *slog.Logger,
	name string, target string,
) error {
	stmt := fmt.Sprintf(
		"CREATE INDEX ASYNC IF NOT EXISTS %s ON %s", name, target)

	var job *string
	err := occretry.Retry(ctx, occretry.DefaultConfig(), func() error {
		rows, err := pool.Query(ctx, stmt)
		if err != nil {
			return err
		}
		job, err = pgx.CollectExactlyOneRow(rows, pgx.RowTo[*string])
		if errors.Is(err, pgx.ErrNoRows) {
			job = nil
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
	err = occretry.Retry(ctx, occretry.DefaultConfig(), func() error {
		rows, err := pool.Query(ctx, "CALL sys.wait_for_job(@job)",
			pgx.NamedArgs{"job": *job})
		if err != nil {
			return err
		}
		built, err = pgx.CollectExactlyOneRow(rows, pgx.RowTo[bool])
		return err
	})
	if err != nil {
		return fmt.Errorf("wait for index %s: %w", name, err)
	}
	if built {
		return nil
	}
	drop := "DROP INDEX " + pgx.Identifier{name}.Sanitize()
	if err := executeDSQLWithRetry(ctx, pool, drop); err != nil {
		return fmt.Errorf(
			"drop invalid index %s: %w",
			name, err)
	}
	return fmt.Errorf("index %s build failed", name)
}

func readDSQLVersion(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	version, err := withDSQLTransactionResult(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) (int, error) {
		return queryExactlyOneRow[int](ctx, tx,
			"SELECT version FROM schema_version WHERE id = 1", nil)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read schema_version: %w", err)
	}
	return version, nil
}

func writeDSQLVersion(
	ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, version int,
) error {
	err := executeDSQLWithRetry(ctx, pool, `
		INSERT INTO schema_version (id, version)
		VALUES (1, @version)
		ON CONFLICT (id) DO UPDATE SET version = EXCLUDED.version
	`, pgx.NamedArgs{"version": version})
	if err != nil {
		return fmt.Errorf("write schema_version %d: %w", version, err)
	}
	log.InfoContext(ctx, "applied a dsqlMigration", "version", version)
	return nil
}
