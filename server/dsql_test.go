package main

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

const (
	testTimeout = 10 * time.Second
	testSetup   = 5 * time.Minute
	testConns   = 16
)

var (
	testDSQLOnce sync.Once
	testDSQLPool *pgxpool.Pool
	testDSQLErr  error
)

func testDSQL(t *testing.T) *pgxpool.Pool {
	t.Helper()
	testDSQLOnce.Do(func() {
		testDSQLPool, testDSQLErr = openTestDSQL()
		dsqlPool = testDSQLPool
	})
	if testDSQLErr != nil {
		t.Fatalf("no test cluster: %v", testDSQLErr)
	}
	return testDSQLPool
}

func openTestDSQL() (*pgxpool.Pool, error) {
	endpoint := os.Getenv("TEST_CLUSTER_ENDPOINT")
	if endpoint == "" {
		return nil, errors.New("TEST_CLUSTER_ENDPOINT is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), testSetup)
	defer cancel()

	poolConfig, err := pgxpool.ParseConfig("")
	if err != nil {
		return nil, fmt.Errorf("parse pool config: %w", err)
	}
	poolConfig.MaxConns = testConns
	pool, err := connector.NewPool(
		ctx, connector.Config{Host: endpoint}, poolConfig)
	if err != nil {
		return nil, fmt.Errorf("open pool: %w", err)
	}
	if err := dropTables(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("drop tables: %w", err)
	}
	opts := migrateDSQLOptions{SkipIndexes: true}
	if err := migrateDSQL(ctx, pool, newLogger(io.Discard), opts); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if err := warmDSQL(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("warm pool: %w", err)
	}
	return pool, nil
}

func dropTables(ctx context.Context, pool *pgxpool.Pool) error {
	names, err := queryRows[string](ctx, pool,
		"SELECT tablename FROM pg_tables WHERE schemaname = 'public'", nil)
	if err != nil {
		return fmt.Errorf("list test tables: %w", err)
	}

	var drops []string
	for _, name := range names {
		drops = append(drops,
			"DROP TABLE IF EXISTS "+pgx.Identifier{name}.Sanitize())
	}
	if err := executeDSQLDDLWithRetry(ctx, pool, drops); err != nil {
		return fmt.Errorf("drop test tables: %w", err)
	}
	return nil
}

// warmDSQL acquires idle database connections. We need to acquire ahead of time
// or else queries would time out.
func warmDSQL(ctx context.Context, pool *pgxpool.Pool) error {
	conns := make([]*pgxpool.Conn, testConns)
	errs := make([]error, testConns)
	var wg sync.WaitGroup
	for i := range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conns[i], errs[i] = pool.Acquire(ctx)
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

func TestMigrateRunsTwice(t *testing.T) {
	pool := testDSQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), testSetup)
	defer cancel()
	opts := migrateDSQLOptions{SkipIndexes: true}
	if err := migrateDSQL(ctx, pool, newLogger(io.Discard), opts); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteUser(t *testing.T) {
	t.Parallel()
	pool := testDSQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), testSetup)
	defer cancel()

	emailAddress := uuid.NewString() + "@example.com"
	userId, err := ensureUser(ctx, pool, emailAddress)
	if err != nil {
		t.Fatal(err)
	}
	if err := authorizeClient(ctx, pool, userId, "client"); err != nil {
		t.Fatal(err)
	}
	err = createAuthorizationCode(ctx, pool,
		createAuthorizationCodeOptions{
			Hash:      emailAddress,
			UserId:    userId,
			ClientId:  "client",
			Redirect:  "http://127.0.0.1:1/",
			Challenge: "challenge",
			ExpiresAt: time.Now().Add(time.Minute),
		})
	if err != nil {
		t.Fatal(err)
	}
	_, err = redeemAuthorizationCode(ctx, pool,
		redeemAuthorizationCodeOptions{
			Hash:     emailAddress,
			ClientId: "client",
			Redirect: "http://127.0.0.1:1/",
			Verifier: "challenge",
		})
	if err != nil {
		t.Fatal(err)
	}
	topicId, err := createTopic(ctx, pool, userId, "name", "content")
	if err != nil {
		t.Fatal(err)
	}
	conceptId, err := createConcept(ctx, pool, userId, topicId, "concept")
	if err != nil {
		t.Fatal(err)
	}
	_, err = createAttempt(ctx, pool, createAttemptOptions{
		UserId:    userId,
		ConceptId: conceptId,
		Question:  "q",
		Score:     100,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	if err := deleteUser(ctx, pool, userId); err != nil {
		t.Fatal(err)
	}

	counts := []struct {
		table  string
		column string
		arg    any
	}{
		{"users", "id", userId},
		{"authorized_clients", "user_id", userId},
		{"authorization_codes", "user_id", userId},
		{"refresh_grants", "user_id", userId},
		{"topics", "user_id", userId},
		{"concepts", "topic_id", topicId},
		{"attempts", "concept_id", conceptId},
	}
	for _, c := range counts {
		sql := fmt.Sprintf(
			"SELECT count(*) FROM %s WHERE %s = @arg", c.table, c.column)
		args := pgx.NamedArgs{"arg": c.arg}
		n, err := queryExactlyOneRow[int](ctx, pool, sql, args)
		if err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("%s still has %d rows", c.table, n)
		}
	}

	err = deleteUser(ctx, pool, userId)
	if !errors.Is(err, errNotFound) {
		t.Errorf("want not found, got %v", err)
	}
}
