package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mcjohnalds/cram-mcp/server/dsql"
)

const testUserPoolId = "us-west-2_test"

type fakeUserPool struct {
	deleted []string
	err     error
}

func (f *fakeUserPool) AdminDeleteUser(
	ctx context.Context,
	in *cognitoidentityprovider.AdminDeleteUserInput,
	opts ...func(*cognitoidentityprovider.Options),
) (*cognitoidentityprovider.AdminDeleteUserOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	if *in.UserPoolId != testUserPoolId {
		return nil, errors.New("wrong user pool: " + *in.UserPoolId)
	}
	f.deleted = append(f.deleted, *in.Username)
	return &cognitoidentityprovider.AdminDeleteUserOutput{}, nil
}

func ops(
	t *testing.T, pool *pgxpool.Pool, payload map[string]string,
) (string, error) {
	t.Helper()
	return opsWithCognito(t, pool, &fakeUserPool{}, payload)
}

func opsWithCognito(
	t *testing.T, pool *pgxpool.Pool, cognito userPool,
	payload map[string]string,
) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testSetup)
	defer cancel()
	return handleOpsPayload(ctx, pool, newLogger(io.Discard), cognito,
		testUserPoolId, json.RawMessage(marshal(payload)))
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

	cognitoSub := uuid.NewString()
	userId, err := dsql.EnsureUser(ctx, pool, cognitoSub)
	if err != nil {
		t.Fatal(err)
	}
	cognito := &fakeUserPool{}
	out, err := opsWithCognito(t, pool, cognito, map[string]string{
		"command": "delete-user",
		"userId":  userId.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if out != "deleted the user "+userId.String() {
		t.Errorf("unexpected result %q", out)
	}
	if len(cognito.deleted) != 1 || cognito.deleted[0] != cognitoSub {
		t.Errorf("want the cognito user %s deleted, got %v",
			cognitoSub, cognito.deleted)
	}

	err = dsql.DeleteUser(ctx, pool, userId)
	if !errors.Is(err, dsql.ErrNotFound) {
		t.Errorf("want not found, got %v", err)
	}
}

func TestOpsDeleteUserKeepsRowsWhenCognitoFails(t *testing.T) {
	t.Parallel()
	pool := testDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), testSetup)
	defer cancel()

	userId, err := dsql.EnsureUser(ctx, pool, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	cognito := &fakeUserPool{err: errors.New("cognito is down")}
	_, err = opsWithCognito(t, pool, cognito, map[string]string{
		"command": "delete-user",
		"userId":  userId.String(),
	})
	if err == nil {
		t.Fatal("the cognito failure was ignored")
	}
	if err := dsql.DeleteUser(ctx, pool, userId); err != nil {
		t.Errorf("the rows are gone: %v", err)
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
