package knowlark

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func HandleOpsPayload(
	ctx context.Context, pool *pgxpool.Pool, log *slog.Logger,
	payload json.RawMessage,
) (string, error) {
	var cmd struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(payload, &cmd); err != nil {
		return "", err
	}
	switch cmd.Command {
	case "migrate":
		return handleMigrateOpsPayload(ctx, pool, log)
	case "delete-user":
		return handleDeleteUserOpsPayload(ctx, pool, payload)
	}
	return "", fmt.Errorf("unknown command: %s", cmd.Command)
}

func handleMigrateOpsPayload(
	ctx context.Context, pool *pgxpool.Pool, log *slog.Logger,
) (string, error) {
	if err := migrateDSQL(ctx, pool, log, migrateDSQLOptions{}); err != nil {
		return "", err
	}
	return "migrated", nil
}

func handleDeleteUserOpsPayload(
	ctx context.Context, pool *pgxpool.Pool, payload json.RawMessage,
) (string, error) {
	var cmd struct {
		UserId string `json:"user_id"`
	}
	if err := json.Unmarshal(payload, &cmd); err != nil {
		return "", err
	}
	userId, err := uuid.Parse(cmd.UserId)
	if err != nil {
		return "", fmt.Errorf("not a user id: %s", cmd.UserId)
	}
	if err := deleteUser(ctx, pool, userId); err != nil {
		return "", err
	}
	return "deleted the user " + userId.String(), nil
}
