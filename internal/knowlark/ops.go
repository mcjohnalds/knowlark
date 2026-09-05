package knowlark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var protectedSchemas = []string{"public", "information_schema", "sys"}

func HandleOpsPayload(
	ctx context.Context, pool *pgxpool.Pool, payload json.RawMessage,
) (string, error) {
	var cmd struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(payload, &cmd); err != nil {
		return "", err
	}
	switch cmd.Command {
	case "delete-user":
		return handleDeleteUserOpsPayload(ctx, pool, payload)
	case "list-schemas":
		return handleListSchemasOpsPayload(ctx, pool)
	case "drop-schema":
		return handleDropSchemaOpsPayload(ctx, pool, payload)
	}
	return "", fmt.Errorf("unknown command: %s", cmd.Command)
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

func handleListSchemasOpsPayload(
	ctx context.Context, pool *pgxpool.Pool,
) (string, error) {
	names, err := listSchemas(ctx, pool)
	if err != nil {
		return "", err
	}
	return strings.Join(names, "\n"), nil
}

func listSchemas(
	ctx context.Context, pool *pgxpool.Pool,
) ([]string, error) {
	var names []string
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		var err error
		names, err = queryRows[string](ctx, tx,
			"SELECT nspname FROM pg_namespace ORDER BY nspname", nil)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list schemas: %w", err)
	}
	return names, nil
}

func handleDropSchemaOpsPayload(
	ctx context.Context, pool *pgxpool.Pool, payload json.RawMessage,
) (string, error) {
	var cmd struct {
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal(payload, &cmd); err != nil {
		return "", err
	}
	if err := dropSchema(ctx, pool, cmd.Schema); err != nil {
		return "", err
	}
	return "dropped the schema " + cmd.Schema, nil
}

func dropSchema(
	ctx context.Context, pool *pgxpool.Pool, name string,
) error {
	if name == "" {
		return errors.New("the schema name is empty")
	}
	if slices.Contains(protectedSchemas, name) {
		return fmt.Errorf("%s is a protected schema", name)
	}
	stmt := "DROP SCHEMA " + pgx.Identifier{name}.Sanitize() + " CASCADE"
	if err := executeDSQLWithRetry(ctx, pool, stmt); err != nil {
		return fmt.Errorf("drop schema %s: %w", name, err)
	}
	return nil
}
