package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func callOps(
	t *testing.T, pool *pgxpool.Pool, payload string,
) (string, error) {
	t.Helper()
	return handleOpsPayload(context.Background(), pool, newLogger(io.Discard),
		json.RawMessage(payload))
}

func TestOpsRoutesMigrate(t *testing.T) {
	t.Parallel()
	out, err := callOps(t, testDSQL(t), `{"command": "migrate"}`)
	if err != nil {
		t.Fatal(err)
	}
	if out != "migrated" {
		t.Errorf("want migrated, got %q", out)
	}
}

func TestOpsDeleteUser(t *testing.T) {
	t.Parallel()
	pool := testDSQL(t)
	ctx := context.Background()

	userId, err := ensureUser(ctx, pool, uuid.NewString()+"@example.com")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = deleteUser(ctx, pool, userId) })

	out, err := callOps(t, pool, marshalJSON(map[string]string{
		"command": "delete-user",
		"userId":  userId.String(),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if out != "deleted the user "+userId.String() {
		t.Errorf("unexpected result %q", out)
	}

	err = deleteUser(ctx, pool, userId)
	if !errors.Is(err, errNotFound) {
		t.Errorf("want not found, got %v", err)
	}
}

func TestOpsRejections(t *testing.T) {
	t.Parallel()
	pool := testDSQL(t)
	missing := uuid.NewString()
	for _, c := range []struct{ payload, want string }{
		{`nope`, "invalid character"},
		{`{}`, "unknown command: "},
		{`{"command": "sudo"}`, "unknown command: sudo"},
		{`{"command": "delete-user"}`, "not a user id"},
		{`{"command": "delete-user", "userId": "nope"}`, "not a user id"},
		{`{"command": "delete-user", "userId": 7}`, "cannot unmarshal"},
		{
			`{"command": "delete-user", "userId": "` + missing + `"}`,
			errNotFound.Error(),
		},
	} {
		_, err := callOps(t, pool, c.payload)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s = %v, want %q", c.payload, err, c.want)
		}
	}
}
