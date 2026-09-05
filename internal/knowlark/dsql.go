package knowlark

import (
	"context"
	"errors"
	"fmt"
	"time"

	connector "github.com/awslabs/aurora-dsql-connectors/go/pgx/dsql"
	"github.com/awslabs/aurora-dsql-connectors/go/pgx/occretry"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func OpenDSQL(
	ctx context.Context, host string, schema string,
) (*pgxpool.Pool, error) {
	poolConfig, err := newDSQLPoolConfig(schema)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	pool, err := connector.NewPool(
		ctx, connector.Config{Host: host}, poolConfig)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	return pool, nil
}

func newDSQLPoolConfig(schema string) (*pgxpool.Config, error) {
	poolConfig, err := pgxpool.ParseConfig("")
	if err != nil {
		return nil, fmt.Errorf("parse pool config: %w", err)
	}
	// A pool config turns off the connector defaults, so we restore them.
	poolConfig.MaxConnLifetime = connector.DefaultMaxConnLifetime
	poolConfig.MaxConnIdleTime = connector.DefaultMaxConnIdleTime

	setPath := "SET search_path TO " + pgx.Identifier{schema}.Sanitize()
	poolConfig.AfterConnect = func(
		ctx context.Context, conn *pgx.Conn,
	) error {
		_, err := conn.Exec(ctx, setPath)
		return err
	}
	return poolConfig, nil
}

func withDSQLTransaction(
	ctx context.Context, pool *pgxpool.Pool,
	run func(context.Context, pgx.Tx) error,
) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	return occretry.WithRetry(ctx, pool, occretry.DefaultConfig(),
		func(tx pgx.Tx) error {
			return run(ctx, tx)
		})
}

func queryStructs[T any](
	ctx context.Context, tx pgx.Tx, sql string, args pgx.NamedArgs,
) ([]T, error) {
	rows, err := tx.Query(ctx, sql, args)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[T])
}

func queryExactlyOneStruct[T any](
	ctx context.Context, tx pgx.Tx, sql string, args pgx.NamedArgs,
) (T, error) {
	rows, err := tx.Query(ctx, sql, args)
	if err != nil {
		var zero T
		return zero, err
	}
	return pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[T])
}

func queryRows[T any](
	ctx context.Context, tx pgx.Tx, sql string, args pgx.NamedArgs,
) ([]T, error) {
	rows, err := tx.Query(ctx, sql, args)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[T])
}

func queryExactlyOneRow[T any](
	ctx context.Context, tx pgx.Tx, sql string, args pgx.NamedArgs,
) (T, error) {
	rows, err := tx.Query(ctx, sql, args)
	if err != nil {
		var zero T
		return zero, err
	}
	return pgx.CollectExactlyOneRow(rows, pgx.RowTo[T])
}

func executeDSQLWithRetry(
	ctx context.Context, pool *pgxpool.Pool, sql string, args ...any,
) error {
	return occretry.ExecWithRetry(
		ctx, pool, occretry.DefaultConfig(), sql, args...)
}

// executeDSQLDDLWithRetry runs every statement in one round trip. This is
// faster than executing DDL statements over multiple trips.
func executeDSQLDDLWithRetry(
	ctx context.Context, pool *pgxpool.Pool, stmts []string,
) error {
	var err error
	for range 5 {
		if err = executeDSQLDDL(ctx, pool, stmts); err == nil {
			return nil
		}
		if !occretry.IsOCCError(err) {
			return err
		}
	}
	return err
}

func executeDSQLDDL(
	ctx context.Context, pool *pgxpool.Pool, stmts []string,
) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection: %w", err)
	}
	defer conn.Release()

	p := conn.Conn().PgConn().StartPipeline(ctx)
	for _, sql := range stmts {
		p.SendQueryParams(sql, nil, nil, nil, nil)
		p.SendPipelineSync()
	}
	if err := p.Flush(); err != nil {
		p.Close()
		return fmt.Errorf("flush ddl pipeline: %w", err)
	}

	var failure error
	for {
		result, err := p.GetResults()
		if err != nil {
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) {
				p.Close()
				return fmt.Errorf("read ddl result: %w", err)
			}
			if failure == nil {
				failure = fmt.Errorf("execute ddl statement: %w", err)
			}
			continue
		}
		if result == nil {
			break
		}
		if reader, ok := result.(*pgconn.ResultReader); ok {
			if _, err := reader.Close(); err != nil && failure == nil {
				failure = fmt.Errorf("close ddl result: %w", err)
			}
		}
	}
	if err := p.Close(); err != nil {
		return fmt.Errorf("close ddl pipeline: %w", err)
	}
	return failure
}

func deleteUser(
	ctx context.Context, pool *pgxpool.Pool, userId uuid.UUID,
) error {
	return withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		_, err := queryExactlyOneRow[int](ctx, tx,
			"SELECT 1 FROM users WHERE id = @user_id",
			pgx.NamedArgs{"user_id": userId})
		if err != nil {
			return fmt.Errorf("select user: %w", err)
		}
		stmts := []string{`
			DELETE FROM attempts
			WHERE concept_id IN (
				SELECT c.id
				FROM concepts c
				JOIN topics t ON t.id = c.topic_id
				WHERE t.user_id = @user_id
			)
		`, `
			DELETE FROM concepts
			WHERE topic_id IN (
				SELECT id FROM topics WHERE user_id = @user_id
			)
		`, `
			DELETE FROM one_time_passwords
			WHERE email_address = (
				SELECT email_address FROM users WHERE id = @user_id
			)
		`, `
			DELETE FROM one_time_password_sends
			WHERE email_address = (
				SELECT email_address FROM users WHERE id = @user_id
			)
		`, `
			DELETE FROM topics WHERE user_id = @user_id
		`, `
			DELETE FROM issues WHERE user_id = @user_id
		`, `
			DELETE FROM authorization_codes WHERE user_id = @user_id
		`, `
			DELETE FROM refresh_grants WHERE user_id = @user_id
		`, `
			DELETE FROM authorized_clients WHERE user_id = @user_id
		`, `
			DELETE FROM users WHERE id = @user_id
		`}
		args := pgx.NamedArgs{"user_id": userId}
		batch := &pgx.Batch{}
		for _, stmt := range stmts {
			batch.Queue(stmt, args)
		}
		results := tx.SendBatch(ctx, batch)
		var failure error
		for range stmts {
			if _, err := results.Exec(); err != nil && failure == nil {
				failure = fmt.Errorf("delete user rows: %w", err)
			}
		}
		if err := results.Close(); err != nil && failure == nil {
			failure = fmt.Errorf("close the delete batch: %w", err)
		}
		return failure
	})
}
