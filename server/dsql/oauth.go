package dsql

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type AuthorizationCode struct {
	Hash      string
	UserId    string
	ClientId  string
	Redirect  string
	Challenge string
	ExpiresAt time.Time
}

type Grant struct {
	Id       string
	UserId   string
	ClientId string
	Rotation int
}

func EnsureUser(
	ctx context.Context, pool *pgxpool.Pool, cognitoSub string,
) (string, error) {
	var userId string
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		userId, err = ensureUser(ctx, tx, cognitoSub)
		return err
	})
	return userId, err
}

func ensureUser(
	ctx context.Context, tx pgx.Tx, cognitoSub string,
) (string, error) {
	var userId string
	err := tx.QueryRow(ctx,
		"SELECT id FROM users WHERE cognito_sub = $1", cognitoSub).Scan(&userId)
	if err == nil {
		return userId, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	userId = uuid.NewString()
	_, err = tx.Exec(ctx, `
		INSERT INTO users (id, cognito_sub, created_at)
		VALUES ($1, $2, now())
	`, userId, cognitoSub)
	return userId, err
}

func InsertAuthorizationCode(
	ctx context.Context, pool *pgxpool.Pool, in AuthorizationCode,
) error {
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return insertAuthorizationCode(ctx, tx, in)
	})
	if err != nil {
		return fmt.Errorf("cannot store the authorization code: %w", err)
	}
	return nil
}

func insertAuthorizationCode(
	ctx context.Context, tx pgx.Tx, in AuthorizationCode,
) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO authorization_codes (
			code_hash, grant_id, user_id, client_id,
			redirect_uri, code_challenge, used, expires_at
		) VALUES (
			@code_hash, @grant_id, @user_id, @client_id,
			@redirect_uri, @code_challenge, false, @expires_at
		)
	`, pgx.NamedArgs{
		"code_hash":      in.Hash,
		"grant_id":       uuid.NewString(),
		"user_id":        in.UserId,
		"client_id":      in.ClientId,
		"redirect_uri":   in.Redirect,
		"code_challenge": in.Challenge,
		"expires_at":     in.ExpiresAt,
	})
	return err
}

func AllowClient(
	ctx context.Context, pool *pgxpool.Pool, userId, clientId string,
) error {
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return allowClient(ctx, tx, userId, clientId)
	})
	if err != nil {
		return fmt.Errorf("cannot record the authorized client: %w", err)
	}
	return nil
}

func allowClient(
	ctx context.Context, tx pgx.Tx, userId, clientId string,
) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO authorized_clients (user_id, client_id)
		VALUES ($1, $2)
		ON CONFLICT (user_id, client_id) DO NOTHING
	`, userId, clientId)
	return err
}

func IsClientAllowed(
	ctx context.Context, pool *pgxpool.Pool, userId, clientId string,
) (bool, error) {
	var allowed bool
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		allowed, err = isClientAllowed(ctx, tx, userId, clientId)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("cannot read the authorized client: %w", err)
	}
	return allowed, nil
}

func isClientAllowed(
	ctx context.Context, tx pgx.Tx, userId, clientId string,
) (bool, error) {
	var one int
	err := tx.QueryRow(ctx, `
		SELECT 1 FROM authorized_clients
		WHERE user_id = $1 AND client_id = $2
	`, userId, clientId).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func RedeemAuthorizationCode(
	ctx context.Context, pool *pgxpool.Pool,
	hash, clientId, redirect, verifier string,
) (Grant, Denial, error) {
	var grant Grant
	var denial Denial
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		grant, denial, err = redeemAuthorizationCode(
			ctx, tx, hash, clientId, redirect, verifier)
		return err
	})
	return grant, denial, err
}

func redeemAuthorizationCode(
	ctx context.Context, tx pgx.Tx,
	hash, clientId, redirect, verifier string,
) (Grant, Denial, error) {
	var code AuthorizationCode
	var id string
	var used bool
	err := tx.QueryRow(ctx, `
		SELECT grant_id, user_id, client_id, redirect_uri,
			code_challenge, used
		FROM authorization_codes
		WHERE code_hash = $1 AND expires_at > now()
	`, hash).Scan(&id, &code.UserId, &code.ClientId,
		&code.Redirect, &code.Challenge, &used)
	if errors.Is(err, pgx.ErrNoRows) {
		return Grant{}, Denial{Reason: NoCode}, nil
	}
	if err != nil {
		return Grant{}, Denial{}, err
	}
	if used {
		_, err := tx.Exec(ctx, "DELETE FROM refresh_grants WHERE id = $1", id)
		if err != nil {
			return Grant{}, Denial{}, err
		}
		return Grant{}, Denial{Reason: UsedCode}, nil
	}
	if code.ClientId != clientId || code.Redirect != redirect {
		return Grant{}, Denial{Reason: WrongClient}, nil
	}
	if code.Challenge != verifier {
		return Grant{}, Denial{Reason: WrongVerifier}, nil
	}
	tag, err := tx.Exec(ctx, `
		UPDATE authorization_codes SET used = true
		WHERE code_hash = $1 AND used = false
	`, hash)
	if err != nil {
		return Grant{}, Denial{}, err
	}
	if tag.RowsAffected() == 0 {
		return Grant{}, Denial{Reason: UsedCode}, nil
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO refresh_grants (id, user_id, client_id, rotation)
		VALUES (@id, @user_id, @client_id, 0)
	`, pgx.NamedArgs{
		"id":        id,
		"user_id":   code.UserId,
		"client_id": code.ClientId,
	})
	if err != nil {
		return Grant{}, Denial{}, err
	}
	grant := Grant{
		Id:       id,
		UserId:   code.UserId,
		ClientId: code.ClientId,
	}
	return grant, Denial{}, nil
}

func RotateRefreshGrant(
	ctx context.Context, pool *pgxpool.Pool,
	grantId, clientId string, rotation int,
) (Grant, Denial, error) {
	var next Grant
	var denial Denial
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		next, denial, err = rotateRefreshGrant(
			ctx, tx, grantId, clientId, rotation)
		return err
	})
	return next, denial, err
}

func rotateRefreshGrant(
	ctx context.Context, tx pgx.Tx, grantId, clientId string, rotation int,
) (Grant, Denial, error) {
	grant := Grant{Id: grantId}
	err := tx.QueryRow(ctx, `
		SELECT user_id, client_id, rotation
		FROM refresh_grants
		WHERE id = $1
	`, grantId).Scan(&grant.UserId, &grant.ClientId, &grant.Rotation)
	if errors.Is(err, pgx.ErrNoRows) {
		return Grant{}, Denial{Reason: NoGrant}, nil
	}
	if err != nil {
		return Grant{}, Denial{}, err
	}
	if grant.Rotation != rotation {
		_, err := tx.Exec(ctx,
			"DELETE FROM refresh_grants WHERE id = $1", grantId)
		if err != nil {
			return Grant{}, Denial{}, err
		}
		return Grant{}, Denial{Reason: UsedGrant}, nil
	}
	if clientId != "" && clientId != grant.ClientId {
		return Grant{}, Denial{Reason: WrongClient}, nil
	}
	err = tx.QueryRow(ctx, `
		UPDATE refresh_grants SET rotation = rotation + 1
		WHERE id = $1 AND rotation = $2
		RETURNING rotation
	`, grantId, rotation).Scan(&grant.Rotation)
	if errors.Is(err, pgx.ErrNoRows) {
		return Grant{}, Denial{Reason: NoGrant}, nil
	}
	if err != nil {
		return Grant{}, Denial{}, err
	}
	return grant, Denial{}, nil
}
