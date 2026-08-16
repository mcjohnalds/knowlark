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
	"github.com/mcjohnalds/cram-mcp/server/dsql"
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
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), testSetup)
	defer cancel()

	poolConfig, err := pgxpool.ParseConfig("")
	if err != nil {
		return nil, err
	}
	poolConfig.MaxConns = testConns
	pool, err := connector.NewPool(
		ctx, connector.Config{Host: endpoint}, poolConfig)
	if err != nil {
		return nil, err
	}
	if err := dropTables(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	if err := dsql.Migrate(ctx, pool, newLogger(io.Discard)); err != nil {
		pool.Close()
		return nil, err
	}
	if err := warmDB(ctx, pool); err != nil {
		pool.Close()
		return nil, err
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
			return err
		}
		names = append(names, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	var drops []string
	for _, name := range names {
		drops = append(drops,
			"DROP TABLE IF EXISTS "+pgx.Identifier{name}.Sanitize())
	}
	if err := dsql.ExecDDL(ctx, pool, drops); err != nil {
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
		return "", err
	}
	out, err := cloudformation.NewFromConfig(cfg).DescribeStacks(ctx,
		&cloudformation.DescribeStacksInput{StackName: aws.String(testStack)})
	if err != nil {
		return "", err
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
	if err := dsql.Migrate(ctx, pool, newLogger(io.Discard)); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteUser(t *testing.T) {
	t.Parallel()
	pool := testDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), testSetup)
	defer cancel()

	emailAddress := uuid.NewString() + "@example.com"
	userId, err := dsql.EnsureUser(ctx, pool, emailAddress)
	if err != nil {
		t.Fatal(err)
	}
	if err := dsql.AllowClient(ctx, pool, userId, "client"); err != nil {
		t.Fatal(err)
	}
	err = dsql.InsertAuthorizationCode(ctx, pool,
		dsql.InsertAuthorizationCodeOptions{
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
	_, err = dsql.RedeemAuthorizationCode(ctx, pool,
		dsql.RedeemAuthorizationCodeOptions{
			Hash:     emailAddress,
			ClientId: "client",
			Redirect: "http://127.0.0.1:1/",
			Verifier: "challenge",
		})
	if err != nil {
		t.Fatal(err)
	}
	topicId, err := dsql.CreateTopic(ctx, pool, userId, "content")
	if err != nil {
		t.Fatal(err)
	}
	conceptId, err := dsql.CreateConcept(ctx, pool, userId, topicId)
	if err != nil {
		t.Fatal(err)
	}
	_, err = dsql.CreateAttempt(ctx, pool, dsql.CreateAttemptOptions{
		UserId:    userId,
		ConceptId: conceptId,
		Question:  "q",
		Answer:    "a",
		Score:     100,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	if err := dsql.DeleteUser(ctx, pool, userId); err != nil {
		t.Fatal(err)
	}

	counts := []struct {
		table string
		sql   string
		arg   any
	}{
		{"users", "SELECT count(*) FROM users WHERE id = $1", userId},
		{"authorized_clients",
			"SELECT count(*) FROM authorized_clients WHERE user_id = $1", userId},
		{"authorization_codes",
			"SELECT count(*) FROM authorization_codes WHERE user_id = $1", userId},
		{"refresh_grants",
			"SELECT count(*) FROM refresh_grants WHERE user_id = $1", userId},
		{"topics", "SELECT count(*) FROM topics WHERE user_id = $1", userId},
		{"concepts",
			"SELECT count(*) FROM concepts WHERE topic_id = $1", topicId},
		{"attempts",
			"SELECT count(*) FROM attempts WHERE concept_id = $1", conceptId},
	}
	for _, c := range counts {
		var n int
		if err := pool.QueryRow(ctx, c.sql, c.arg).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("%s still has %d rows", c.table, n)
		}
	}

	err = dsql.DeleteUser(ctx, pool, userId)
	if !errors.Is(err, dsql.ErrNotFound) {
		t.Errorf("want not found, got %v", err)
	}
}
