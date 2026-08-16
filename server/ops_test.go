package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mcjohnalds/cram-mcp/server/dsql"
)

func ops(
	t *testing.T, pool *pgxpool.Pool, payload map[string]string,
) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testSetup)
	defer cancel()
	return handleOpsPayload(ctx, pool, newLogger(io.Discard),
		json.RawMessage(marshal(payload)))
}

func TestOpsMigrate(t *testing.T) {
	t.Parallel()
	pool := testDB(t)
	out, err := ops(t, pool, map[string]string{"command": "migrate"})
	if err != nil {
		t.Fatal(err)
	}
	if out != "migrated" {
		t.Errorf("want migrated, got %q", out)
	}
}

func TestOpsDeleteUser(t *testing.T) {
	t.Parallel()
	pool := testDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), testSetup)
	defer cancel()

	userId, err := dsql.EnsureUser(ctx, pool, uuid.NewString()+"@example.com")
	if err != nil {
		t.Fatal(err)
	}
	out, err := ops(t, pool, map[string]string{
		"command": "delete-user",
		"userId":  userId.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if out != "deleted the user "+userId.String() {
		t.Errorf("unexpected result %q", out)
	}

	err = dsql.DeleteUser(ctx, pool, userId)
	if !errors.Is(err, dsql.ErrNotFound) {
		t.Errorf("want not found, got %v", err)
	}
}

func TestOpsRejections(t *testing.T) {
	t.Parallel()
	pool := testDB(t)
	payloads := []map[string]string{
		{"command": "delete-user", "userId": "not-a-uuid"},
		{"command": "delete-user", "userId": uuid.NewString()},
		{"command": "delete-user"},
		{"command": "sudo"},
		{},
	}
	for _, payload := range payloads {
		if _, err := ops(t, pool, payload); err == nil {
			t.Errorf("%v was accepted", payload)
		}
	}
}
