package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
	testStack   = "cram-db-test"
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
	testDBOnce.Do(func() { testDBPool, testDBErr = openTestDB() })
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
		return fmt.Errorf("cannot list the test tables: %w", err)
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

	for _, name := range names {
		if err := dropTable(ctx, pool, name); err != nil {
			return fmt.Errorf("cannot drop %s: %w", name, err)
		}
	}
	return nil
}

func dropTable(ctx context.Context, pool *pgxpool.Pool, name string) error {
	drop := "DROP TABLE " + pgx.Identifier{name}.Sanitize()
	var err error
	for range 3 {
		if _, err = pool.Exec(ctx, drop); err == nil {
			return nil
		}
	}
	return err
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
			if aws.ToString(o.OutputKey) == "Endpoint" {
				return aws.ToString(o.OutputValue), nil
			}
		}
	}
	return "", errors.New("the " + testStack + " stack has no Endpoint output")
}

func TestFoos(t *testing.T) {
	t.Parallel()
	pool := testDB(t)
	server := httptest.NewServer(newMux(nil, pool, newLogger(io.Discard)))
	defer server.Close()

	res, err := http.Post(server.URL+"/foos", "application/json",
		strings.NewReader(`{"bar":"interchange"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("post status = %d", res.StatusCode)
	}

	var created fooOut
	if err := json.NewDecoder(res.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), "DELETE FROM foos WHERE id = $1", [16]byte(created.Id))
	})
	if created.Bar != "interchange" {
		t.Errorf("post bar = %q", created.Bar)
	}
	if created.Id == uuid.Nil {
		t.Error("post returned an empty id")
	}

	got, err := http.Get(server.URL + "/foos")
	if err != nil {
		t.Fatal(err)
	}
	defer got.Body.Close()
	if got.StatusCode != http.StatusOK {
		t.Fatalf("get status = %d", got.StatusCode)
	}

	var foos []fooOut
	if err := json.NewDecoder(got.Body).Decode(&foos); err != nil {
		t.Fatal(err)
	}
	for _, f := range foos {
		if f.Id == created.Id {
			if f.Bar != created.Bar {
				t.Errorf("get bar = %q, want %q", f.Bar, created.Bar)
			}
			return
		}
	}
	t.Errorf("get did not return %s", created.Id)
}

func TestPostFooRejectsBadJSON(t *testing.T) {
	t.Parallel()
	pool := testDB(t)
	server := httptest.NewServer(newMux(nil, pool, newLogger(io.Discard)))
	defer server.Close()

	res, err := http.Post(server.URL+"/foos", "application/json", strings.NewReader("nope"))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("post status = %d, want 400", res.StatusCode)
	}
}

func TestMigrateRunsTwice(t *testing.T) {
	pool := testDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), testSetup)
	defer cancel()
	if err := dsql.Migrate(ctx, pool, newLogger(io.Discard)); err != nil {
		t.Fatal(err)
	}
}
