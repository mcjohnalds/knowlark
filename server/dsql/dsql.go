package dsql

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"time"

	connector "github.com/awslabs/aurora-dsql-connectors/go/pgx/dsql"
	"github.com/awslabs/aurora-dsql-connectors/go/pgx/occretry"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	openTimeout = time.Second
	txTimeout   = 10 * time.Second
)

var (
	ErrNotFound               = errors.New("not found")
	ErrInvalidGrant           = errors.New("invalid grant")
	ErrInvalidOneTimePassword = errors.New("invalid one-time password")
)

func Open(ctx context.Context, host string) (*pgxpool.Pool, error) {
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()

	pool, err := connector.NewPool(ctx, connector.Config{Host: host})
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	return pool, nil
}

func withTx(
	ctx context.Context, pool *pgxpool.Pool,
	run func(context.Context, pgx.Tx) error,
) error {
	ctx, cancel := context.WithTimeout(ctx, txTimeout)
	defer cancel()

	return occretry.WithRetry(ctx, pool, occretry.DefaultConfig(),
		func(tx pgx.Tx) error {
			return run(ctx, tx)
		})
}

func execWithRetry(
	ctx context.Context, pool *pgxpool.Pool, sql string, args ...any,
) error {
	return occretry.ExecWithRetry(
		ctx, pool, occretry.DefaultConfig(), sql, args...)
}

type InsertAuthorizationCodeOptions struct {
	Hash      string
	UserId    uuid.UUID
	ClientId  string
	Redirect  string
	Challenge string
	ExpiresAt time.Time
}

type RedeemAuthorizationCodeOptions struct {
	Hash     string
	ClientId string
	Redirect string
	Verifier string
}

type RedeemAuthorizationCodeResult struct {
	Id       uuid.UUID
	UserId   uuid.UUID
	ClientId string
}

type RotateRefreshGrantResult struct {
	Id       uuid.UUID
	UserId   uuid.UUID
	ClientId string
	Rotation int
}

func EnsureUser(
	ctx context.Context, pool *pgxpool.Pool, emailAddress string,
) (uuid.UUID, error) {
	var userId uuid.UUID
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		userId, err = ensureUser(ctx, tx, emailAddress)
		return err
	})
	return userId, err
}

func ensureUser(
	ctx context.Context, tx pgx.Tx, emailAddress string,
) (uuid.UUID, error) {
	var userId uuid.UUID
	err := tx.QueryRow(ctx,
		"SELECT id FROM users WHERE email_address = @email_address",
		pgx.NamedArgs{"email_address": emailAddress}).Scan(&userId)
	if err == nil {
		return userId, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, err
	}
	userId = uuid.New()
	_, err = tx.Exec(ctx, `
		INSERT INTO users (id, email_address, created_at)
		VALUES (@id, @email_address, now())
	`, pgx.NamedArgs{
		"id":            userId,
		"email_address": emailAddress,
	})
	return userId, err
}

type SaveOneTimePasswordOptions struct {
	EmailAddress string
	Hash         string
	ExpiresAt    time.Time
}

func SaveOneTimePassword(
	ctx context.Context, pool *pgxpool.Pool, in SaveOneTimePasswordOptions,
) error {
	return execWithRetry(ctx, pool, `
		INSERT INTO one_time_passwords (
			id, email_address, hash, attempts, expires_at
		)
		VALUES (@id, @email_address, @hash, 0, @expires_at)
		ON CONFLICT (email_address) DO UPDATE SET
			hash = EXCLUDED.hash,
			attempts = 0,
			expires_at = EXCLUDED.expires_at
	`, pgx.NamedArgs{
		"id":            uuid.New(),
		"email_address": in.EmailAddress,
		"hash":          in.Hash,
		"expires_at":    in.ExpiresAt,
	})
}

type SpendOneTimePasswordOptions struct {
	EmailAddress string
	Hash         string
	MaxAttempts  int
	Now          time.Time
}

func SpendOneTimePassword(
	ctx context.Context, pool *pgxpool.Pool, in SpendOneTimePasswordOptions,
) error {
	var accepted bool
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		accepted = false
		var hash string
		var attempts int
		var expiresAt time.Time
		err := tx.QueryRow(ctx, `
			UPDATE one_time_passwords
			SET attempts = attempts + 1
			WHERE email_address = @email_address
			RETURNING hash, attempts, expires_at
		`, pgx.NamedArgs{"email_address": in.EmailAddress}).
			Scan(&hash, &attempts, &expiresAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		live := in.Now.Before(expiresAt) && attempts <= in.MaxAttempts
		accepted = live && subtle.ConstantTimeCompare(
			[]byte(hash), []byte(in.Hash)) == 1
		if !live || accepted || attempts >= in.MaxAttempts {
			_, err = tx.Exec(ctx, `
				DELETE FROM one_time_passwords
				WHERE email_address = @email_address
			`, pgx.NamedArgs{"email_address": in.EmailAddress})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !accepted {
		return ErrInvalidOneTimePassword
	}
	return nil
}

func DeleteUser(
	ctx context.Context, pool *pgxpool.Pool, userId uuid.UUID,
) error {
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var one int
		err := tx.QueryRow(ctx,
			"SELECT 1 FROM users WHERE id = @user_id",
			pgx.NamedArgs{"user_id": userId}).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		stmts := []string{`
			DELETE FROM attempts
			WHERE concept_id IN (
				SELECT c.id
				FROM concepts c
				JOIN topics t ON t.id = c.topic_id
				WHERE t.user_id = @user_id
			)
		`, `
			DELETE FROM concepts
			WHERE topic_id IN (
				SELECT id FROM topics WHERE user_id = @user_id
			)
		`, `
			DELETE FROM one_time_passwords
			WHERE email_address = (
				SELECT email_address FROM users WHERE id = @user_id
			)
		`, `
			DELETE FROM topics WHERE user_id = @user_id
		`, `
			DELETE FROM authorization_codes WHERE user_id = @user_id
		`, `
			DELETE FROM refresh_grants WHERE user_id = @user_id
		`, `
			DELETE FROM authorized_clients WHERE user_id = @user_id
		`, `
			DELETE FROM users WHERE id = @user_id
		`}
		args := pgx.NamedArgs{"user_id": userId}
		for _, stmt := range stmts {
			if _, err := tx.Exec(ctx, stmt, args); err != nil {
				return err
			}
		}
		return nil
	})
}

func InsertAuthorizationCode(
	ctx context.Context, pool *pgxpool.Pool, in InsertAuthorizationCodeOptions,
) error {
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return insertAuthorizationCode(ctx, tx, in)
	})
}

func insertAuthorizationCode(
	ctx context.Context, tx pgx.Tx, in InsertAuthorizationCodeOptions,
) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO authorization_codes (
			id, code_hash, grant_id, user_id, client_id,
			redirect_uri, code_challenge, used, expires_at
		)
		VALUES (
			@id, @code_hash, @grant_id, @user_id, @client_id,
			@redirect_uri, @code_challenge, false, @expires_at
		)
	`, pgx.NamedArgs{
		"id":             uuid.New(),
		"code_hash":      in.Hash,
		"grant_id":       uuid.New(),
		"user_id":        in.UserId,
		"client_id":      in.ClientId,
		"redirect_uri":   in.Redirect,
		"code_challenge": in.Challenge,
		"expires_at":     in.ExpiresAt,
	})
	return err
}

func AllowClient(
	ctx context.Context, pool *pgxpool.Pool, userId uuid.UUID, clientId string,
) error {
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return allowClient(ctx, tx, userId, clientId)
	})
}

func allowClient(
	ctx context.Context, tx pgx.Tx, userId uuid.UUID, clientId string,
) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO authorized_clients (id, user_id, client_id)
		VALUES (@id, @user_id, @client_id)
		ON CONFLICT (user_id, client_id) DO NOTHING
	`, pgx.NamedArgs{
		"id":        uuid.New(),
		"user_id":   userId,
		"client_id": clientId,
	})
	return err
}

func IsClientAllowed(
	ctx context.Context, pool *pgxpool.Pool, userId uuid.UUID, clientId string,
) (bool, error) {
	var allowed bool
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		allowed, err = isClientAllowed(ctx, tx, userId, clientId)
		return err
	})
	return allowed, err
}

func isClientAllowed(
	ctx context.Context, tx pgx.Tx, userId uuid.UUID, clientId string,
) (bool, error) {
	var one int
	err := tx.QueryRow(ctx, `
		SELECT 1
		FROM authorized_clients
		WHERE user_id = @user_id AND client_id = @client_id
	`, pgx.NamedArgs{
		"user_id":   userId,
		"client_id": clientId,
	}).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func RedeemAuthorizationCode(
	ctx context.Context, pool *pgxpool.Pool, in RedeemAuthorizationCodeOptions,
) (RedeemAuthorizationCodeResult, error) {
	var grant RedeemAuthorizationCodeResult
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		grant, err = redeemAuthorizationCode(ctx, tx, in)
		return err
	})
	return grant, err
}

func redeemAuthorizationCode(
	ctx context.Context, tx pgx.Tx, in RedeemAuthorizationCodeOptions,
) (RedeemAuthorizationCodeResult, error) {
	var grant RedeemAuthorizationCodeResult
	err := tx.QueryRow(ctx, `
		UPDATE authorization_codes
		SET used = true
		WHERE code_hash = @code_hash
			AND used = false
			AND expires_at > now()
			AND client_id = @client_id
			AND redirect_uri = @redirect_uri
			AND code_challenge = @code_challenge
		RETURNING grant_id, user_id, client_id
	`, pgx.NamedArgs{
		"code_hash":      in.Hash,
		"client_id":      in.ClientId,
		"redirect_uri":   in.Redirect,
		"code_challenge": in.Verifier,
	}).Scan(&grant.Id, &grant.UserId, &grant.ClientId)
	if errors.Is(err, pgx.ErrNoRows) {
		return RedeemAuthorizationCodeResult{}, ErrInvalidGrant
	}
	if err != nil {
		return RedeemAuthorizationCodeResult{}, err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO refresh_grants (id, user_id, client_id, rotation)
		VALUES (@id, @user_id, @client_id, 0)
	`, pgx.NamedArgs{
		"id":        grant.Id,
		"user_id":   grant.UserId,
		"client_id": grant.ClientId,
	})
	if err != nil {
		return RedeemAuthorizationCodeResult{}, err
	}
	return grant, nil
}

func RevokeGrant(
	ctx context.Context, pool *pgxpool.Pool, grantId uuid.UUID,
) error {
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return revokeGrant(ctx, tx, grantId)
	})
}

func revokeGrant(ctx context.Context, tx pgx.Tx, grantId uuid.UUID) error {
	_, err := tx.Exec(ctx,
		"DELETE FROM refresh_grants WHERE id = @id",
		pgx.NamedArgs{"id": grantId})
	return err
}

func RevokeReplayedCode(
	ctx context.Context, pool *pgxpool.Pool, hash string,
) error {
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return revokeReplayedCode(ctx, tx, hash)
	})
}

func revokeReplayedCode(ctx context.Context, tx pgx.Tx, hash string) error {
	_, err := tx.Exec(ctx, `
		DELETE FROM refresh_grants
		WHERE id = (
			SELECT grant_id
			FROM authorization_codes
			WHERE code_hash = @code_hash AND used = true
		)
	`, pgx.NamedArgs{"code_hash": hash})
	return err
}

func RotateRefreshGrant(
	ctx context.Context, pool *pgxpool.Pool,
	grantId uuid.UUID, clientId string, rotation int,
) (RotateRefreshGrantResult, error) {
	var grant RotateRefreshGrantResult
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		grant, err = rotateRefreshGrant(ctx, tx, grantId, clientId, rotation)
		return err
	})
	return grant, err
}

func rotateRefreshGrant(
	ctx context.Context, tx pgx.Tx,
	grantId uuid.UUID, clientId string, rotation int,
) (RotateRefreshGrantResult, error) {
	grant := RotateRefreshGrantResult{Id: grantId}
	err := tx.QueryRow(ctx, `
		UPDATE refresh_grants
		SET rotation = rotation + 1
		WHERE id = @id AND rotation = @rotation
		RETURNING user_id, client_id, rotation
	`, pgx.NamedArgs{
		"id":       grantId,
		"rotation": rotation,
	}).Scan(&grant.UserId, &grant.ClientId, &grant.Rotation)
	if errors.Is(err, pgx.ErrNoRows) {
		return RotateRefreshGrantResult{}, ErrInvalidGrant
	}
	if err != nil {
		return RotateRefreshGrantResult{}, err
	}
	if clientId != "" && clientId != grant.ClientId {
		return RotateRefreshGrantResult{}, ErrInvalidGrant
	}
	return grant, nil
}

type ListTopicsResult struct {
	Id      uuid.UUID
	Content string
}

type GetTopicResult struct {
	Content    string
	ConceptIds []uuid.UUID
	Attempts   map[uuid.UUID][]GetTopicResultAttempt
}

type GetTopicResultAttempt struct {
	CreatedAt time.Time
	Question  string
	Answer    string
	Score     int
}

type CreateAttemptOptions struct {
	UserId    uuid.UUID
	ConceptId uuid.UUID
	Question  string
	Answer    string
	Score     int
}

func ListTopics(
	ctx context.Context, pool *pgxpool.Pool, userId uuid.UUID,
) ([]ListTopicsResult, error) {
	var topics []ListTopicsResult
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, content FROM topics WHERE user_id = @user_id
			ORDER BY id
		`, pgx.NamedArgs{"user_id": userId})
		if err != nil {
			return err
		}
		topics, err = pgx.CollectRows(
			rows, pgx.RowToStructByPos[ListTopicsResult])
		return err
	})
	return topics, err
}

func GetTopic(
	ctx context.Context, pool *pgxpool.Pool, userId, topicId uuid.UUID,
) (GetTopicResult, error) {
	var detail GetTopicResult
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT content FROM topics
			WHERE id = @topic_id AND user_id = @user_id
		`, pgx.NamedArgs{
			"topic_id": topicId,
			"user_id":  userId,
		}).Scan(&detail.Content)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		detail.ConceptIds, err = listConceptIds(ctx, tx, topicId)
		if err != nil {
			return err
		}
		detail.Attempts, err = listAttempts(ctx, tx, topicId)
		return err
	})
	return detail, err
}

func CreateTopic(
	ctx context.Context, pool *pgxpool.Pool, userId uuid.UUID, content string,
) (uuid.UUID, error) {
	topicId := uuid.New()
	err := execWithRetry(ctx, pool, `
		INSERT INTO topics (id, user_id, content)
		VALUES (@id, @user_id, @content)
	`, pgx.NamedArgs{
		"id":      topicId,
		"user_id": userId,
		"content": content,
	})
	return topicId, err
}

func UpdateTopic(
	ctx context.Context, pool *pgxpool.Pool,
	userId, topicId uuid.UUID, content string,
) error {
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE topics SET content = @content
			WHERE id = @topic_id AND user_id = @user_id
		`, pgx.NamedArgs{
			"content":  content,
			"topic_id": topicId,
			"user_id":  userId,
		})
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func DeleteTopic(
	ctx context.Context, pool *pgxpool.Pool, userId, topicId uuid.UUID,
) error {
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var one int
		err := tx.QueryRow(ctx, `
			SELECT 1 FROM topics WHERE id = @topic_id AND user_id = @user_id
		`, pgx.NamedArgs{
			"topic_id": topicId,
			"user_id":  userId,
		}).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		args := pgx.NamedArgs{"topic_id": topicId}
		_, err = tx.Exec(ctx, `
			DELETE FROM attempts
			WHERE concept_id IN (
				SELECT id FROM concepts WHERE topic_id = @topic_id
			)
		`, args)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx,
			"DELETE FROM concepts WHERE topic_id = @topic_id", args)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx,
			"DELETE FROM topics WHERE id = @topic_id", args)
		return err
	})
}

func CreateConcept(
	ctx context.Context, pool *pgxpool.Pool, userId, topicId uuid.UUID,
) (uuid.UUID, error) {
	conceptId := uuid.New()
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO concepts (id, topic_id)
			SELECT @id, id
			FROM topics
			WHERE id = @topic_id AND user_id = @user_id
		`, pgx.NamedArgs{
			"id":       conceptId,
			"topic_id": topicId,
			"user_id":  userId,
		})
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
	return conceptId, err
}

func DeleteConcept(
	ctx context.Context, pool *pgxpool.Pool, userId, conceptId uuid.UUID,
) error {
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var one int
		err := tx.QueryRow(ctx, `
			SELECT 1
			FROM concepts c
			JOIN topics t ON t.id = c.topic_id
			WHERE c.id = @concept_id AND t.user_id = @user_id
		`, pgx.NamedArgs{
			"concept_id": conceptId,
			"user_id":    userId,
		}).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		args := pgx.NamedArgs{"concept_id": conceptId}
		_, err = tx.Exec(ctx,
			"DELETE FROM attempts WHERE concept_id = @concept_id", args)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx,
			"DELETE FROM concepts WHERE id = @concept_id", args)
		return err
	})
}

func CreateAttempt(
	ctx context.Context, pool *pgxpool.Pool,
	in CreateAttemptOptions, now time.Time,
) (uuid.UUID, error) {
	attemptId := uuid.New()
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO attempts (
				id, concept_id, created_at, question, answer, score
			)
			SELECT @id, c.id, @created_at, @question, @answer, @score
			FROM concepts c
			JOIN topics t ON t.id = c.topic_id
			WHERE c.id = @concept_id AND t.user_id = @user_id
		`, pgx.NamedArgs{
			"id":         attemptId,
			"concept_id": in.ConceptId,
			"user_id":    in.UserId,
			"created_at": now,
			"question":   in.Question,
			"answer":     in.Answer,
			"score":      in.Score,
		})
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
	return attemptId, err
}

func UpdateAttempt(
	ctx context.Context, pool *pgxpool.Pool,
	userId, attemptId uuid.UUID, score int,
) error {
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE attempts
			SET score = @score
			WHERE id = @attempt_id AND concept_id IN (
				SELECT c.id
				FROM concepts c
				JOIN topics t ON t.id = c.topic_id
				WHERE t.user_id = @user_id
			)
		`, pgx.NamedArgs{
			"score":      score,
			"attempt_id": attemptId,
			"user_id":    userId,
		})
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func listConceptIds(
	ctx context.Context, tx pgx.Tx, topicId uuid.UUID,
) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, `
		SELECT id FROM concepts WHERE topic_id = @topic_id ORDER BY id
	`, pgx.NamedArgs{"topic_id": topicId})
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

func listAttempts(
	ctx context.Context, tx pgx.Tx, topicId uuid.UUID,
) (map[uuid.UUID][]GetTopicResultAttempt, error) {
	rows, err := tx.Query(ctx, `
		SELECT a.concept_id, a.created_at, a.question, a.answer, a.score
		FROM attempts a
		JOIN concepts c ON c.id = a.concept_id
		WHERE c.topic_id = @topic_id
		ORDER BY a.created_at, a.id
	`, pgx.NamedArgs{"topic_id": topicId})
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	attempts := map[uuid.UUID][]GetTopicResultAttempt{}
	for rows.Next() {
		var conceptId uuid.UUID
		var a GetTopicResultAttempt
		if err := rows.Scan(&conceptId, &a.CreatedAt,
			&a.Question, &a.Answer, &a.Score); err != nil {
			return nil, err
		}
		attempts[conceptId] = append(attempts[conceptId], a)
	}
	return attempts, rows.Err()
}
