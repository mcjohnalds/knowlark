package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	idptypes "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mcjohnalds/cram-mcp/server/dsql"
)

const cognitoDeleteTimeout = 10 * time.Second

type userPool interface {
	AdminDeleteUser(
		ctx context.Context,
		in *cognitoidentityprovider.AdminDeleteUserInput,
		opts ...func(*cognitoidentityprovider.Options),
	) (*cognitoidentityprovider.AdminDeleteUserOutput, error)
}

func deleteCognitoUser(
	ctx context.Context, cognito userPool, userPoolId, cognitoSub string,
) error {
	ctx, cancel := context.WithTimeout(ctx, cognitoDeleteTimeout)
	defer cancel()

	_, err := cognito.AdminDeleteUser(
		ctx, &cognitoidentityprovider.AdminDeleteUserInput{
			UserPoolId: aws.String(userPoolId),
			Username:   aws.String(cognitoSub),
		})
	var missing *idptypes.UserNotFoundException
	if errors.As(err, &missing) {
		return nil
	}
	return err
}

func handleOpsPayload(
	ctx context.Context, pool *pgxpool.Pool, log *slog.Logger,
	cognito userPool, userPoolId string, payload json.RawMessage,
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
		return deleteUser(ctx, pool, cognito, userPoolId, payload)
	}
	return "", fmt.Errorf("unknown command: %s", cmd.Command)
}

func deleteUser(
	ctx context.Context, pool *pgxpool.Pool,
	cognito userPool, userPoolId string, payload json.RawMessage,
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
	cognitoSub, err := dsql.GetCognitoSub(ctx, pool, userId)
	if err != nil {
		return "", err
	}
	err = deleteCognitoUser(ctx, cognito, userPoolId, cognitoSub)
	if err != nil {
		return "", fmt.Errorf("delete the cognito user: %w", err)
	}
	if err := dsql.DeleteUser(ctx, pool, userId); err != nil {
		return "", err
	}
	return "deleted the user " + userId.String(), nil
}
