package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	connector "github.com/awslabs/aurora-dsql-connectors/go/pgx/dsql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	testRegion  = "us-west-2"
	testStack   = "cram"
	testTimeout = 10 * time.Second
	testSetup   = 5 * time.Minute
	testConns   = 16
)

var (
	testDBOnce sync.Once
	testDBPool *pgxpool.Pool
	testDBErr  error
)

func testDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	testDBOnce.Do(func() {
		testDBPool, testDBErr = openTestDB()
		db = testDBPool
	})
	if testDBErr != nil {
		t.Fatalf("no test cluster: %v", testDBErr)
	}
	return testDBPool
}

func openTestDB() (*pgxpool.Pool, error) {
	endpoint, err := testEndpoint()
	if err != nil {
		return nil, fmt.Errorf("resolve endpoint: %w", err)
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
	if err := migrateDsql(ctx, pool, newLogger(io.Discard)); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if err := warmDB(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("warm pool: %w", err)
	}
	return pool, nil
}

func dropTables(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx,
		"SELECT tablename FROM pg_tables WHERE schemaname = 'public'")
	if err != nil {
		return fmt.Errorf("list test tables: %w", err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return fmt.Errorf("scan test table name: %w", err)
		}
		names = append(names, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read test table rows: %w", err)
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

// warmDB acquires idle database connections. We need to acquire ahead of time
// or else queries would time out.
func warmDB(ctx context.Context, pool *pgxpool.Pool) error {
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

func testEndpoint() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	cfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion(testRegion), awsconfig.WithRetryMaxAttempts(1))
	if err != nil {
		return "", fmt.Errorf("load aws config: %w", err)
	}
	out, err := cloudformation.NewFromConfig(cfg).DescribeStacks(ctx,
		&cloudformation.DescribeStacksInput{StackName: aws.String(testStack)})
	if err != nil {
		return "", fmt.Errorf("describe stack %s: %w", testStack, err)
	}
	for _, s := range out.Stacks {
		for _, o := range s.Outputs {
			if aws.ToString(o.OutputKey) == "TestClusterEndpoint" {
				return aws.ToString(o.OutputValue), nil
			}
		}
	}
	return "", fmt.Errorf(
		"stack %s has no TestClusterEndpoint output", testStack)
}

func TestMigrateRunsTwice(t *testing.T) {
	pool := testDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), testSetup)
	defer cancel()
	if err := migrateDsql(ctx, pool, newLogger(io.Discard)); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteUser(t *testing.T) {
	t.Parallel()
	pool := testDB(t)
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
		var n int
		args := pgx.NamedArgs{"arg": c.arg}
		if err := pool.QueryRow(ctx, sql, args).Scan(&n); err != nil {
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
