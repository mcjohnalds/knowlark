package dsql

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	connector "github.com/awslabs/aurora-dsql-connectors/go/pgx/dsql"
	"github.com/awslabs/aurora-dsql-connectors/go/pgx/occretry"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	openTimeout    = time.Second
	txTimeout      = 10 * time.Second
	migrateTimeout = 5 * time.Minute
)

type Reason string

const (
	NoTopic           Reason = "no topic"
	NoConcept         Reason = "no concept"
	NoAttempt         Reason = "no attempt"
	TopicTaken        Reason = "topic taken"
	NoConceptContent  Reason = "no concept content"
	ConceptLimit      Reason = "concept limit"
	ConceptNotInTopic Reason = "concept not in topic"
	ConceptUnassigned Reason = "concept unassigned"
	NoCode            Reason = "no code"
	UsedCode          Reason = "used code"
	WrongClient       Reason = "wrong client"
	WrongVerifier     Reason = "wrong verifier"
	NoGrant           Reason = "no grant"
	UsedGrant         Reason = "used grant"
)

type Denial struct {
	Reason Reason
	Slug   string
}

const versionTable = `
	CREATE TABLE IF NOT EXISTS schema_migrations (
		version text NOT NULL,
		PRIMARY KEY (version)
	)
`

const indexPrefix = "CREATE INDEX ASYNC IF NOT EXISTS "

type migration struct {
	version    string
	statements []string
}

var migrations = []migration{{
	version: "20260812-foos",
	statements: []string{`
		CREATE TABLE IF NOT EXISTS foos (
			id  uuid NOT NULL,
			bar text NOT NULL,
			PRIMARY KEY (id)
		)
	`},
}, {
	version: "20260812-auth",
	statements: []string{`
		CREATE TABLE IF NOT EXISTS authorization_codes (
			code_hash      text        NOT NULL,
			grant_id       uuid        NOT NULL,
			user_id        uuid        NOT NULL,
			client_id      text        NOT NULL,
			redirect_uri   text        NOT NULL,
			code_challenge text        NOT NULL,
			used           boolean     NOT NULL,
			expires_at     timestamptz NOT NULL,
			PRIMARY KEY (code_hash)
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
			user_id   uuid NOT NULL,
			client_id text NOT NULL,
			PRIMARY KEY (user_id, client_id)
		)
	`},
}, {
	version: "20260813-quiz",
	statements: []string{`
		CREATE TABLE IF NOT EXISTS topics (
			id      uuid NOT NULL,
			user_id text NOT NULL,
			slug    text NOT NULL,
			content text NOT NULL,
			PRIMARY KEY (id),
			UNIQUE (user_id, slug)
		)
	`, `
		CREATE TABLE IF NOT EXISTS concepts (
			id       uuid NOT NULL,
			topic_id uuid NOT NULL,
			slug     text NOT NULL,
			content  text NOT NULL,
			PRIMARY KEY (id),
			UNIQUE (topic_id, slug)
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
	`, `
		CREATE INDEX ASYNC IF NOT EXISTS attempts_concept_id_idx
			ON attempts (concept_id)
	`},
}}

func Open(ctx context.Context, host string) (*pgxpool.Pool, error) {
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()

	pool, err := connector.NewPool(ctx, connector.Config{Host: host})
	if err != nil {
		return nil, fmt.Errorf("cannot open the database: %w", err)
	}
	return pool, nil
}

func withTx(
	ctx context.Context, pool *pgxpool.Pool,
	run func(context.Context, pgx.Tx) error,
) error {
	ctx, cancel := context.WithTimeout(ctx, txTimeout)
	defer cancel()

	return occretry.WithRetry(ctx, pool, occretry.DefaultConfig(),
		func(tx pgx.Tx) error {
			return run(ctx, tx)
		})
}

func execWithRetry(
	ctx context.Context, pool *pgxpool.Pool, sql string, args ...any,
) error {
	return occretry.ExecWithRetry(
		ctx, pool, occretry.DefaultConfig(), sql, args...)
}

func Migrate(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger) error {
	ctx, cancel := context.WithTimeout(ctx, migrateTimeout)
	defer cancel()

	if err := execWithRetry(ctx, pool, versionTable); err != nil {
		return fmt.Errorf("cannot create schema_migrations: %w", err)
	}
	applied, err := listAppliedVersions(ctx, pool)
	if err != nil {
		return err
	}

	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		log.InfoContext(ctx, "applying a migration", "version", m.version)
		for _, stmt := range m.statements {
			var err error
			if strings.HasPrefix(strings.TrimSpace(stmt), indexPrefix) {
				err = buildIndex(ctx, pool, log, stmt)
			} else {
				err = execWithRetry(ctx, pool, stmt)
			}
			if err != nil {
				return fmt.Errorf("migration %s failed: %w", m.version, err)
			}
		}
		err := execWithRetry(ctx, pool, `
			INSERT INTO schema_migrations (version) VALUES ($1)
			ON CONFLICT DO NOTHING
		`, m.version)
		if err != nil {
			return fmt.Errorf(
				"cannot record migration %s: %w", m.version, err)
		}
	}
	return nil
}

func buildIndex(
	ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, stmt string,
) error {
	name, _, _ := strings.Cut(
		strings.TrimPrefix(strings.TrimSpace(stmt), indexPrefix), "\n")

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
		return fmt.Errorf("cannot start the build of %s: %w", name, err)
	}
	if job == nil {
		return nil
	}
	log.InfoContext(ctx, "waiting for an index build",
		"index", name, "job", *job)

	var built bool
	err = pool.QueryRow(ctx, "CALL sys.wait_for_job($1)", *job).Scan(&built)
	if err != nil {
		return fmt.Errorf("cannot wait for the build of %s: %w", name, err)
	}
	if built {
		return nil
	}
	drop := "DROP INDEX " + pgx.Identifier{name}.Sanitize()
	if err := execWithRetry(ctx, pool, drop); err != nil {
		return fmt.Errorf(
			"the build of %s failed and the invalid index remains: %w",
			name, err)
	}
	return fmt.Errorf("the build of %s failed", name)
}

func listAppliedVersions(
	ctx context.Context, pool *pgxpool.Pool,
) (map[string]bool, error) {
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

type Foo struct {
	Id  uuid.UUID
	Bar string
}

func ListFoos(ctx context.Context, pool *pgxpool.Pool) ([]Foo, error) {
	var foos []Foo
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		foos, err = listFoos(ctx, tx)
		return err
	})
	return foos, err
}

func listFoos(ctx context.Context, tx pgx.Tx) ([]Foo, error) {
	rows, err := tx.Query(ctx, "SELECT id, bar FROM foos")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	foos := []Foo{}
	for rows.Next() {
		var id [16]byte
		var f Foo
		if err := rows.Scan(&id, &f.Bar); err != nil {
			return nil, err
		}
		f.Id = id
		foos = append(foos, f)
	}
	return foos, rows.Err()
}

func InsertFoo(
	ctx context.Context, pool *pgxpool.Pool, bar string,
) (Foo, error) {
	var foo Foo
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		foo, err = insertFoo(ctx, tx, bar)
		return err
	})
	return foo, err
}

func insertFoo(ctx context.Context, tx pgx.Tx, bar string) (Foo, error) {
	f := Foo{Id: uuid.New(), Bar: bar}
	_, err := tx.Exec(ctx,
		"INSERT INTO foos (id, bar) VALUES ($1, $2)", [16]byte(f.Id), f.Bar)
	return f, err
}
