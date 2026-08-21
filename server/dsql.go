package main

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

const (
	dsqlOpenTimeout = time.Second
	dsqlTxTimeout   = 10 * time.Second
	dsqlDDLAttempts = 5
)

var errNotFound = errors.New("not found")

func openDSQL(ctx context.Context, host string) (*pgxpool.Pool, error) {
	ctx, cancel := context.WithTimeout(ctx, dsqlOpenTimeout)
	defer cancel()

	pool, err := connector.NewPool(ctx, connector.Config{Host: host})
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	return pool, nil
}

func withDSQLTransaction(
	ctx context.Context, pool *pgxpool.Pool,
	run func(context.Context, pgx.Tx) error,
) error {
	ctx, cancel := context.WithTimeout(ctx, dsqlTxTimeout)
	defer cancel()

	return occretry.WithRetry(ctx, pool, occretry.DefaultConfig(),
		func(tx pgx.Tx) error {
			return run(ctx, tx)
		})
}

func withDSQLTransactionResult[T any](
	ctx context.Context, pool *pgxpool.Pool,
	run func(context.Context, pgx.Tx) (T, error),
) (T, error) {
	var result T
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		var err error
		result, err = run(ctx, tx)
		return err
	})
	if err != nil {
		var zero T
		return zero, err
	}
	return result, nil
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
	for range dsqlDDLAttempts {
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

func checkUserExists(
	ctx context.Context, tx pgx.Tx, userId uuid.UUID,
) error {
	_, err := queryExactlyOneRow[int](ctx, tx,
		"SELECT 1 FROM users WHERE id = @user_id",
		pgx.NamedArgs{"user_id": userId})
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	return err
}

func checkUserExistsInPool(
	ctx context.Context, pool *pgxpool.Pool, userId uuid.UUID,
) error {
	return withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		return checkUserExists(ctx, tx, userId)
	})
}

func deleteUser(
	ctx context.Context, pool *pgxpool.Pool, userId uuid.UUID,
) error {
	return withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		if err := checkUserExists(ctx, tx, userId); err != nil {
			if errors.Is(err, errNotFound) {
				return err
			}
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
			DELETE FROM topics WHERE user_id = @user_id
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
		for _, stmt := range stmts {
			if _, err := tx.Exec(ctx, stmt, args); err != nil {
				return fmt.Errorf("delete user rows: %w", err)
			}
		}
		return nil
	})
}
