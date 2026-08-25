package knowlark

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestOpsDeleteUser(t *testing.T) {
	t.Parallel()
	pool := testDSQL(t)
	ctx := context.Background()

	userId, err := ensureUser(ctx, pool, uuid.NewString()+"@example.com")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = deleteUser(ctx, pool, userId) })

	payload := marshalJSON(map[string]string{
		"command": "delete-user",
		"user_id": userId.String(),
	})
	out, err := HandleOpsPayload(ctx, pool, json.RawMessage(payload))
	if err != nil {
		t.Fatal(err)
	}
	if want := "deleted the user " + userId.String(); out != want {
		t.Errorf("result = %q, want %q", out, want)
	}
}

func TestOpsRejections(t *testing.T) {
	t.Parallel()
	pool := testDSQL(t)
	missingUserId := uuid.NewString()
	cases := []struct {
		name    string
		payload string
		want    string
	}{
		{
			name:    "a payload that is not JSON",
			payload: `nope`,
			want:    "invalid character",
		},
		{
			name:    "no command",
			payload: `{}`,
			want:    "unknown command: ",
		},
		{
			name:    "a command that does not exist",
			payload: `{"command": "sudo"}`,
			want:    "unknown command: sudo",
		},
		{
			name:    "delete-user with no user id",
			payload: `{"command": "delete-user"}`,
			want:    "not a user id",
		},
		{
			name:    "delete-user with a user id that is not a UUID",
			payload: `{"command": "delete-user", "user_id": "nope"}`,
			want:    "not a user id",
		},
		{
			name:    "delete-user with a user id that is not a string",
			payload: `{"command": "delete-user", "user_id": 7}`,
			want:    "cannot unmarshal",
		},
		{
			name: "delete-user with a user that does not exist",
			payload: `{"command": "delete-user", "user_id": "` +
				missingUserId + `"}`,
			want: pgx.ErrNoRows.Error(),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := HandleOpsPayload(
				context.Background(), pool, json.RawMessage(c.payload))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v, want it to contain %q", err, c.want)
			}
		})
	}
}
