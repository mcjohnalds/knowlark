package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mcjohnalds/cram-mcp/server/dsql"
)

func handleOpsPayload(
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
		if err := dsql.Migrate(ctx, pool, log); err != nil {
			return "", err
		}
		return "migrated", nil
	case "delete-user":
		return deleteUser(ctx, pool, payload)
	}
	return "", fmt.Errorf("unknown command: %s", cmd.Command)
}

func deleteUser(
	ctx context.Context, pool *pgxpool.Pool, payload json.RawMessage,
) (string, error) {
	var cmd struct {
		UserId string `json:"userId"`
	}
	if err := json.Unmarshal(payload, &cmd); err != nil {
		return "", err
	}
	userId, err := uuid.Parse(cmd.UserId)
	if err != nil {
		return "", fmt.Errorf("not a user id: %s", cmd.UserId)
	}
	if err := dsql.DeleteUser(ctx, pool, userId); err != nil {
		return "", err
	}
	return "deleted the user " + userId.String(), nil
}
