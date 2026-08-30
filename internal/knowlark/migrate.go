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

type MigrateDSQLOptions struct {
	SkipIndexes bool
}

func MigrateDSQL(
	ctx context.Context, pool *pgxpool.Pool, log *slog.Logger,
	opts MigrateDSQLOptions,
) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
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

	m := &dsqlMigrator{pool: pool, log: log, opts: opts}
	ms := []dsqlMigration{
		// Old migrations removed after compaction.
		{version: 12, run: m.runMigration12},
		{version: 13, run: m.runMigration13},
		{version: 14, run: m.runMigration14},
		{version: 15, run: m.runMigration15},
		{version: 16, run: m.runMigration16},
		{version: 17, run: m.runMigration17},
		{version: 18, run: m.runMigration18},
		{version: 19, run: m.runMigration19},
		{version: 20, run: m.runMigration20},
	}
	var applied []int
	for _, mig := range ms {
		if mig.version <= current {
			continue
		}
		if err := mig.run(ctx); err != nil {
			return fmt.Errorf("dsqlMigration %d: %w", mig.version, err)
		}
		applied = append(applied, mig.version)
	}
	if err := m.waitForIndexes(ctx); err != nil {
		return err
	}
	for _, version := range applied {
		if err := writeDSQLVersion(ctx, pool, log, version); err != nil {
			return err
		}
	}
	return nil
}

type dsqlMigration struct {
	version int
	run     func(context.Context) error
}

type dsqlMigrator struct {
	pool *pgxpool.Pool
	log  *slog.Logger
	opts MigrateDSQLOptions
	jobs []indexJob
}

type indexJob struct {
	name string
	id   string
}

func (m *dsqlMigrator) runMigration12(ctx context.Context) error {
	err := executeDSQLDDLWithRetry(ctx, m.pool, []string{`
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
		return fmt.Errorf("create tables: %w", err)
	}
	err = m.startIndex(ctx, "topics_user_id_idx", "topics (user_id)")
	if err != nil {
		return err
	}
	err = m.startIndex(ctx, "concepts_topic_id_idx", "concepts (topic_id)")
	if err != nil {
		return err
	}
	return m.startIndex(
		ctx, "attempts_concept_id_idx", "attempts (concept_id)")
}

func (m *dsqlMigrator) runMigration13(ctx context.Context) error {
	err := executeDSQLDDLWithRetry(ctx, m.pool, []string{
		"ALTER TABLE attempts ADD COLUMN IF NOT EXISTS answer text",
	})
	if err != nil {
		return fmt.Errorf("add the answer column: %w", err)
	}
	return nil
}

func (m *dsqlMigrator) runMigration14(ctx context.Context) error {
	err := executeDSQLDDLWithRetry(ctx, m.pool, []string{`
		CREATE TABLE IF NOT EXISTS issues (
			id          uuid        NOT NULL,
			user_id     uuid        NOT NULL,
			created_at  timestamptz NOT NULL,
			description text        NOT NULL,
			PRIMARY KEY (id)
		)
	`})
	if err != nil {
		return fmt.Errorf("create the issues table: %w", err)
	}
	return nil
}

func (m *dsqlMigrator) runMigration15(ctx context.Context) error {
	err := executeDSQLDDLWithRetry(ctx, m.pool, []string{`
		CREATE TABLE IF NOT EXISTS spent_challenges (
			id         uuid        NOT NULL,
			nonce      text        NOT NULL,
			expires_at timestamptz NOT NULL,
			PRIMARY KEY (id),
			UNIQUE (nonce)
		)
	`})
	if err != nil {
		return fmt.Errorf("create spent_challenges: %w", err)
	}
	return m.startIndex(ctx,
		"spent_challenges_expires_at_idx", "spent_challenges (expires_at)")
}

func (m *dsqlMigrator) runMigration16(ctx context.Context) error {
	err := executeDSQLDDLWithRetry(ctx, m.pool, []string{`
		CREATE TABLE IF NOT EXISTS one_time_password_sends (
			id            uuid        NOT NULL,
			email_address text        NOT NULL,
			sends         integer     NOT NULL,
			expires_at    timestamptz NOT NULL,
			PRIMARY KEY (id),
			UNIQUE (email_address)
		)
	`})
	if err != nil {
		return fmt.Errorf("create one_time_password_sends: %w", err)
	}
	return m.startIndex(ctx,
		"one_time_password_sends_expires_at_idx",
		"one_time_password_sends (expires_at)")
}

func (m *dsqlMigrator) runMigration17(ctx context.Context) error {
	err := executeDSQLDDLWithRetry(ctx, m.pool, []string{`
		CREATE TABLE IF NOT EXISTS email_sends (
			id            uuid        NOT NULL,
			email_address text        NOT NULL,
			count         integer     NOT NULL,
			expires_at    timestamptz NOT NULL,
			PRIMARY KEY (id),
			UNIQUE (email_address)
		)
	`})
	if err != nil {
		return fmt.Errorf("create email_sends: %w", err)
	}
	return nil
}

func (m *dsqlMigrator) runMigration18(ctx context.Context) error {
	err := executeDSQLDDLWithRetry(ctx, m.pool, []string{
		"ALTER TABLE topics ADD COLUMN IF NOT EXISTS deleted boolean",
	})
	if err != nil {
		return fmt.Errorf("add the deleted column: %w", err)
	}
	return nil
}

func (m *dsqlMigrator) runMigration19(ctx context.Context) error {
	done, err := m.columnExists(ctx, "issues", "content")
	if err != nil {
		return err
	}
	if done {
		return nil
	}
	err = executeDSQLDDLWithRetry(ctx, m.pool, []string{
		"ALTER TABLE issues RENAME COLUMN description TO content",
	})
	if err != nil {
		return fmt.Errorf("rename the description column: %w", err)
	}
	return nil
}

func (m *dsqlMigrator) runMigration20(ctx context.Context) error {
	err := executeDSQLDDLWithRetry(ctx, m.pool, []string{
		"ALTER TABLE users ADD COLUMN IF NOT EXISTS test boolean",
	})
	if err != nil {
		return fmt.Errorf("add the test column: %w", err)
	}
	return nil
}

func (m *dsqlMigrator) columnExists(
	ctx context.Context, table string, column string,
) (bool, error) {
	found, err := withDSQLTransactionResult(ctx, m.pool, func(
		ctx context.Context, tx pgx.Tx,
	) (int, error) {
		return queryExactlyOneRow[int](ctx, tx, `
			SELECT count(*) FROM information_schema.columns
			WHERE table_name = @table AND column_name = @column
		`, pgx.NamedArgs{"table": table, "column": column})
	})
	if err != nil {
		return false, fmt.Errorf(
			"read the %s.%s column: %w", table, column, err)
	}
	return found > 0, nil
}

func (m *dsqlMigrator) startIndex(
	ctx context.Context, name string, target string,
) error {
	if m.opts.SkipIndexes {
		return nil
	}
	stmt := fmt.Sprintf(
		"CREATE INDEX ASYNC IF NOT EXISTS %s ON %s", name, target)

	var job *string
	err := occretry.Retry(ctx, occretry.DefaultConfig(), func() error {
		rows, err := m.pool.Query(ctx, stmt)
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
	m.log.InfoContext(ctx, "started an index build",
		"index", name, "job", *job)
	m.jobs = append(m.jobs, indexJob{name: name, id: *job})
	return nil
}

func (m *dsqlMigrator) waitForIndexes(ctx context.Context) error {
	for _, job := range m.jobs {
		m.log.InfoContext(ctx, "waiting for an index build",
			"index", job.name, "job", job.id)

		var built bool
		err := occretry.Retry(ctx, occretry.DefaultConfig(), func() error {
			rows, err := m.pool.Query(ctx, "CALL sys.wait_for_job(@job)",
				pgx.NamedArgs{"job": job.id})
			if err != nil {
				return err
			}
			built, err = pgx.CollectExactlyOneRow(rows, pgx.RowTo[bool])
			return err
		})
		if err != nil {
			return fmt.Errorf("wait for index %s: %w", job.name, err)
		}
		if built {
			continue
		}
		drop := "DROP INDEX " + pgx.Identifier{job.name}.Sanitize()
		if err := executeDSQLWithRetry(ctx, m.pool, drop); err != nil {
			return fmt.Errorf(
				"drop invalid index %s: %w",
				job.name, err)
		}
		return fmt.Errorf("index %s build failed", job.name)
	}
	m.jobs = nil
	return nil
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
