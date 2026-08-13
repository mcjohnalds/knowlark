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

func InsertAuthorizationCode(
	ctx context.Context, pool *pgxpool.Pool, in AuthorizationCode,
) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	err := execWithRetry(ctx, pool, `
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
	if err != nil {
		return fmt.Errorf("cannot store the authorization code: %w", err)
	}
	return nil
}

func AllowClient(
	ctx context.Context, pool *pgxpool.Pool, userId, clientId string,
) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	err := execWithRetry(ctx, pool, `
		INSERT INTO authorized_clients (user_id, client_id)
		VALUES ($1, $2)
		ON CONFLICT (user_id, client_id) DO NOTHING
	`, userId, clientId)
	if err != nil {
		return fmt.Errorf("cannot record the authorized client: %w", err)
	}
	return nil
}

func IsClientAllowed(
	ctx context.Context, pool *pgxpool.Pool, userId, clientId string,
) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	var one int
	err := pool.QueryRow(ctx, `
		SELECT 1 FROM authorized_clients
		WHERE user_id = $1 AND client_id = $2
	`, userId, clientId).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot read the authorized client: %w", err)
	}
	return true, nil
}

func RedeemAuthorizationCode(
	ctx context.Context, pool *pgxpool.Pool,
	hash, clientId, redirect, verifier string,
) (Grant, Denial, error) {
	ctx, cancel := context.WithTimeout(ctx, txTimeout)
	defer cancel()

	var grant Grant
	var denial Denial
	err := withRetry(ctx, pool, func(tx pgx.Tx) error {
		grant, denial = Grant{}, Denial{}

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
			denial = Denial{Reason: NoCode}
			return nil
		}
		if err != nil {
			return err
		}
		if used {
			_, err := tx.Exec(ctx,
				"DELETE FROM refresh_grants WHERE id = $1", id)
			if err != nil {
				return err
			}
			denial = Denial{Reason: UsedCode}
			return nil
		}
		if code.ClientId != clientId || code.Redirect != redirect {
			denial = Denial{Reason: WrongClient}
			return nil
		}
		if code.Challenge != verifier {
			denial = Denial{Reason: WrongVerifier}
			return nil
		}
		tag, err := tx.Exec(ctx, `
			UPDATE authorization_codes SET used = true
			WHERE code_hash = $1 AND used = false
		`, hash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			denial = Denial{Reason: UsedCode}
			return nil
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
			return err
		}
		grant = Grant{
			Id:       id,
			UserId:   code.UserId,
			ClientId: code.ClientId,
		}
		return nil
	})
	return grant, denial, err
}

func RotateRefreshGrant(
	ctx context.Context, pool *pgxpool.Pool,
	grantId, clientId string, rotation int,
) (Grant, Denial, error) {
	ctx, cancel := context.WithTimeout(ctx, txTimeout)
	defer cancel()

	var next Grant
	var denial Denial
	err := withRetry(ctx, pool, func(tx pgx.Tx) error {
		next, denial = Grant{}, Denial{}

		grant := Grant{Id: grantId}
		err := tx.QueryRow(ctx, `
			SELECT user_id, client_id, rotation
			FROM refresh_grants
			WHERE id = $1
		`, grantId).Scan(&grant.UserId, &grant.ClientId, &grant.Rotation)
		if errors.Is(err, pgx.ErrNoRows) {
			denial = Denial{Reason: NoGrant}
			return nil
		}
		if err != nil {
			return err
		}
		if grant.Rotation != rotation {
			_, err := tx.Exec(ctx,
				"DELETE FROM refresh_grants WHERE id = $1", grantId)
			if err != nil {
				return err
			}
			denial = Denial{Reason: UsedGrant}
			return nil
		}
		if clientId != "" && clientId != grant.ClientId {
			denial = Denial{Reason: WrongClient}
			return nil
		}
		err = tx.QueryRow(ctx, `
			UPDATE refresh_grants SET rotation = rotation + 1
			WHERE id = $1 AND rotation = $2
			RETURNING rotation
		`, grantId, rotation).Scan(&grant.Rotation)
		if errors.Is(err, pgx.ErrNoRows) {
			denial = Denial{Reason: NoGrant}
			return nil
		}
		if err != nil {
			return err
		}
		next = grant
		return nil
	})
	return next, denial, err
}
