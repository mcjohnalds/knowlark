package knowlark

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func callOps(
	t *testing.T, pool *pgxpool.Pool, payload string,
) (string, error) {
	t.Helper()
	return HandleOpsPayload(
		context.Background(), pool, json.RawMessage(payload))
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
		"user_id": userId.String(),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if out != "deleted the user "+userId.String() {
		t.Errorf("unexpected result %q", out)
	}
}

func TestOpsRejections(t *testing.T) {
	t.Parallel()
	pool := testDSQL(t)
	missing := uuid.NewString()
	for _, c := range []struct{ payload, want string }{
		{payload: `nope`, want: "invalid character"},
		{payload: `{}`, want: "unknown command: "},
		{payload: `{"command": "sudo"}`, want: "unknown command: sudo"},
		{payload: `{"command": "delete-user"}`, want: "not a user id"},
		{
			payload: `{"command": "delete-user", "user_id": "nope"}`,
			want:    "not a user id",
		},
		{
			payload: `{"command": "delete-user", "user_id": 7}`,
			want:    "cannot unmarshal",
		},
		{
			payload: `{"command": "delete-user", "user_id": "` +
				missing + `"}`,
			want: pgx.ErrNoRows.Error(),
		},
	} {
		_, err := callOps(t, pool, c.payload)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s = %v, want %q", c.payload, err, c.want)
		}
	}
}
