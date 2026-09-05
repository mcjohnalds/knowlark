package knowlark

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	connector "github.com/awslabs/aurora-dsql-connectors/go/pgx/dsql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const testConns = 16

var (
	testDSQLOnce sync.Once
	testDSQLPool *pgxpool.Pool
	testDSQLErr  error
)

func testDSQL(t *testing.T) *pgxpool.Pool {
	t.Helper()
	testDSQLOnce.Do(func() {
		testDSQLPool, testDSQLErr = openTestDSQL()
	})
	if testDSQLErr != nil {
		t.Fatalf("no test cluster: %v", testDSQLErr)
	}
	return testDSQLPool
}

func openTestDSQL() (*pgxpool.Pool, error) {
	host := os.Getenv("DSQL_HOST")
	schema := os.Getenv("DSQL_SCHEMA")
	if host == "" || schema == "" {
		return nil, errors.New("DSQL_HOST and DSQL_SCHEMA must be set")
	}
	ctx := context.Background()

	poolConfig, err := newDSQLPoolConfig(schema)
	if err != nil {
		return nil, err
	}
	poolConfig.MaxConns = testConns
	pool, err := connector.NewPool(
		ctx, connector.Config{Host: host}, poolConfig)
	if err != nil {
		return nil, fmt.Errorf("open pool: %w", err)
	}
	if err := dropTestTables(ctx, pool, schema); err != nil {
		pool.Close()
		return nil, fmt.Errorf("drop tables: %w", err)
	}
	opts := MigrateDSQLOptions{Schema: schema, EnableIndexes: false}
	if err := MigrateDSQL(ctx, pool, NewLogger(io.Discard), opts); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if err := warmTestPool(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("warm pool: %w", err)
	}
	return pool, nil
}

func dropTestTables(
	ctx context.Context, pool *pgxpool.Pool, schema string,
) error {
	var names []string
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		var err error
		names, err = queryRows[string](ctx, tx,
			"SELECT tablename FROM pg_tables WHERE schemaname = @schema",
			pgx.NamedArgs{"schema": schema})
		return err
	})
	if err != nil {
		return fmt.Errorf("list tables: %w", err)
	}

	var drops []string
	for _, name := range names {
		drops = append(drops, "DROP TABLE IF EXISTS "+
			pgx.Identifier{schema, name}.Sanitize())
	}
	return executeDSQLDDLWithRetry(ctx, pool, drops)
}

// warmTestPool warms database connections. We need to warm ahead of time or
// else queries would time out.
func warmTestPool(ctx context.Context, pool *pgxpool.Pool) error {
	conns := make([]*pgxpool.Conn, testConns)
	errs := make([]error, testConns)
	var wg sync.WaitGroup
	for i := range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conns[i], errs[i] = pool.Acquire(ctx)
			if errs[i] != nil {
				return
			}
			var one int
			errs[i] = conns[i].QueryRow(ctx, "SELECT 1").Scan(&one)
		}()
	}
	wg.Wait()

	for _, conn := range conns {
		if conn != nil {
			conn.Release()
		}
	}
	return errors.Join(errs...)
}

type testUserRows struct {
	emailAddress string
	userId       uuid.UUID
	topicId      uuid.UUID
	conceptId    uuid.UUID
}

func createTestUserRows(t *testing.T, pool *pgxpool.Pool) testUserRows {
	t.Helper()
	ctx := context.Background()
	clock := newTestClock()
	rows := testUserRows{emailAddress: uuid.NewString() + "@example.com"}

	var err error
	rows.userId, err = ensureUser(ctx, pool, rows.emailAddress)
	if err != nil {
		t.Fatal(err)
	}
	err = saveOneTimePassword(ctx, pool, saveOneTimePasswordOptions{
		EmailAddress: rows.emailAddress,
		Hash:         "hash",
		ExpiresAt:    clock.Now().Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := authorizeClient(ctx, pool, rows.userId, "client"); err != nil {
		t.Fatal(err)
	}
	code, err := createAuthorizationCode(ctx, pool,
		createAuthorizationCodeOptions{
			UserId:    rows.userId,
			ClientId:  "client",
			Redirect:  "http://127.0.0.1:1/",
			Challenge: "challenge",
			ExpiresAt: clock.Now().Add(time.Minute),
		})
	if err != nil {
		t.Fatal(err)
	}
	_, err = redeemAuthorizationCode(ctx, pool,
		redeemAuthorizationCodeOptions{
			Hash:     hashAuthorizationCode(code),
			ClientId: "client",
			Redirect: "http://127.0.0.1:1/",
			Verifier: "challenge",
			Now:      clock.Now(),
		})
	if err != nil {
		t.Fatal(err)
	}
	rows.topicId, err = createTopic(ctx, pool, createTopicOptions{
		UserId:    rows.userId,
		Name:      "name",
		Content:   "content",
		CreatedAt: clock.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	rows.conceptId = uuid.New()
	err = withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO concepts (id, topic_id, created_at, name)
			VALUES (@id, @topic_id, @created_at, 'concept')
		`, pgx.NamedArgs{
			"id":         rows.conceptId,
			"topic_id":   rows.topicId,
			"created_at": clock.Now(),
		})
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO attempts (
				id, concept_id, created_at, question, answer, correct
			)
			VALUES (@id, @concept_id, @created_at, 'q', 'a', true)
		`, pgx.NamedArgs{
			"id":         uuid.New(),
			"concept_id": rows.conceptId,
			"created_at": clock.Now(),
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = createIssue(ctx, pool, createIssueOptions{
		UserId:    rows.userId,
		Content:   "content",
		CreatedAt: clock.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func checkUserRows(t *testing.T, what string, rows testUserRows, want int) {
	t.Helper()
	userId := rows.userId.String()
	counts := []struct {
		table  string
		column string
		value  string
	}{
		{table: "users", column: "id", value: userId},
		{
			table:  "one_time_passwords",
			column: "email_address",
			value:  rows.emailAddress,
		},
		{table: "authorized_clients", column: "user_id", value: userId},
		{table: "authorization_codes", column: "user_id", value: userId},
		{table: "refresh_grants", column: "user_id", value: userId},
		{table: "topics", column: "user_id", value: userId},
		{table: "issues", column: "user_id", value: userId},
		{
			table:  "concepts",
			column: "topic_id",
			value:  rows.topicId.String(),
		},
		{
			table:  "attempts",
			column: "concept_id",
			value:  rows.conceptId.String(),
		},
	}
	for _, c := range counts {
		if n := countRows(t, c.table, c.column, c.value); n != want {
			t.Errorf("%s has %d %s rows, want %d",
				what, n, c.table, want)
		}
	}
}

func TestMigrateRerunsTheLastMigration(t *testing.T) {
	// TestMigrateRerunsTheLastMigration must not run in parallel because it
	// rewinds the shared schema version row that the other tests rely on.
	pool := testDSQL(t)
	ctx := context.Background()
	log := NewLogger(io.Discard)
	opts := MigrateDSQLOptions{
		Schema:        os.Getenv("DSQL_SCHEMA"),
		EnableIndexes: false,
	}

	want, err := readDSQLVersion(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDSQLVersion(ctx, pool, log, want-1); err != nil {
		t.Fatal(err)
	}
	if err := MigrateDSQL(ctx, pool, log, opts); err != nil {
		t.Fatal(err)
	}
	got, err := readDSQLVersion(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("schema version = %d, want %d", got, want)
	}
}

func TestDeleteUser(t *testing.T) {
	t.Parallel()
	pool := testDSQL(t)
	ctx := context.Background()
	user := createTestUserRows(t, pool)
	other := createTestUserRows(t, pool)
	checkUserRows(t, "the new user", user, 1)

	if err := deleteUser(ctx, pool, user.userId); err != nil {
		t.Fatal(err)
	}
	checkUserRows(t, "the deleted user", user, 0)
	checkUserRows(t, "the other user", other, 1)

	err := deleteUser(ctx, pool, user.userId)
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("want no rows, got %v", err)
	}
}
