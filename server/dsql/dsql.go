package dsql

import (
	"context"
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
	ErrTopicNotFound   = errors.New("topic not found")
	ErrConceptNotFound = errors.New("concept not found")
	ErrAttemptNotFound = errors.New("attempt not found")
	ErrInvalidGrant    = errors.New("invalid grant")
)

func Open(ctx context.Context, host string) (*pgxpool.Pool, error) {
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()

	pool, err := connector.NewPool(ctx, connector.Config{Host: host})
	if err != nil {
		return nil, fmt.Errorf("cannot open the database: %w", err)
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
			id, code_hash, grant_id, user_id, client_id,
			redirect_uri, code_challenge, used, expires_at
		) VALUES (
			@id, @code_hash, @grant_id, @user_id, @client_id,
			@redirect_uri, @code_challenge, false, @expires_at
		)
	`, pgx.NamedArgs{
		"id":             uuid.NewString(),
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
		INSERT INTO authorized_clients (id, user_id, client_id)
		VALUES ($1, $2, $3)
		ON CONFLICT (user_id, client_id) DO NOTHING
	`, uuid.NewString(), userId, clientId)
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
) (Grant, error) {
	var grant Grant
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		grant, err = redeemAuthorizationCode(
			ctx, tx, hash, clientId, redirect, verifier)
		return err
	})
	if errors.Is(err, ErrInvalidGrant) {
		if err := revokeGrantForCode(ctx, pool, hash); err != nil {
			return Grant{}, err
		}
	}
	return grant, err
}

func redeemAuthorizationCode(
	ctx context.Context, tx pgx.Tx, hash, clientId, redirect, verifier string,
) (Grant, error) {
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
		return Grant{}, fmt.Errorf("%w: unknown code", ErrInvalidGrant)
	}
	if err != nil {
		return Grant{}, err
	}
	if used {
		return Grant{}, fmt.Errorf("%w: replayed code", ErrInvalidGrant)
	}
	if code.ClientId != clientId || code.Redirect != redirect {
		return Grant{}, fmt.Errorf("%w: wrong client", ErrInvalidGrant)
	}
	if code.Challenge != verifier {
		return Grant{}, fmt.Errorf("%w: wrong verifier", ErrInvalidGrant)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE authorization_codes SET used = true
		WHERE code_hash = $1 AND used = false
	`, hash)
	if err != nil {
		return Grant{}, err
	}
	if tag.RowsAffected() == 0 {
		return Grant{}, fmt.Errorf("%w: replayed code", ErrInvalidGrant)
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
		return Grant{}, err
	}
	grant := Grant{
		Id:       id,
		UserId:   code.UserId,
		ClientId: code.ClientId,
	}
	return grant, nil
}

func revokeGrant(
	ctx context.Context, pool *pgxpool.Pool, grantId string,
) error {
	return execWithRetry(
		ctx, pool, "DELETE FROM refresh_grants WHERE id = $1", grantId)
}

func revokeGrantForCode(
	ctx context.Context, pool *pgxpool.Pool, hash string,
) error {
	return execWithRetry(ctx, pool, `
		DELETE FROM refresh_grants
		WHERE id = (
			SELECT grant_id FROM authorization_codes WHERE code_hash = $1
		)
	`, hash)
}

func RotateRefreshGrant(
	ctx context.Context, pool *pgxpool.Pool,
	grantId, clientId string, rotation int,
) (Grant, error) {
	var grant Grant
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		grant, err = rotateRefreshGrant(ctx, tx, grantId, clientId, rotation)
		return err
	})
	if errors.Is(err, ErrInvalidGrant) {
		if err := revokeGrant(ctx, pool, grantId); err != nil {
			return Grant{}, err
		}
	}
	return grant, err
}

func rotateRefreshGrant(
	ctx context.Context, tx pgx.Tx, grantId, clientId string, rotation int,
) (Grant, error) {
	grant := Grant{Id: grantId}
	err := tx.QueryRow(ctx, `
		UPDATE refresh_grants SET rotation = rotation + 1
		WHERE id = $1 AND rotation = $2
		RETURNING user_id, client_id, rotation
	`, grantId, rotation).Scan(&grant.UserId, &grant.ClientId, &grant.Rotation)
	if errors.Is(err, pgx.ErrNoRows) {
		return Grant{}, fmt.Errorf("%w: unknown or replayed grant",
			ErrInvalidGrant)
	}
	if err != nil {
		return Grant{}, err
	}
	if clientId != "" && clientId != grant.ClientId {
		return Grant{}, fmt.Errorf("%w: wrong client", ErrInvalidGrant)
	}
	return grant, nil
}

type Topic struct {
	Id      string
	Content string
}

type Attempt struct {
	CreatedAt time.Time
	Question  string
	Answer    string
	Score     int
}

type TopicDetail struct {
	Content    string
	ConceptIds []string
	Attempts   map[string][]Attempt
}

type NewAttempt struct {
	UserId    string
	ConceptId string
	Question  string
	Answer    string
	Score     int
}

func isId(s string) bool {
	return uuid.Validate(s) == nil
}

func ListTopics(
	ctx context.Context, pool *pgxpool.Pool, userId string,
) ([]Topic, error) {
	var topics []Topic
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			"SELECT id, content FROM topics WHERE user_id = $1 ORDER BY id",
			userId)
		if err != nil {
			return err
		}
		topics, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Topic])
		return err
	})
	return topics, err
}

func GetTopic(
	ctx context.Context, pool *pgxpool.Pool, userId, topicId string,
) (TopicDetail, error) {
	var detail TopicDetail
	if !isId(topicId) {
		return detail, ErrTopicNotFound
	}
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			"SELECT content FROM topics WHERE id = $1 AND user_id = $2",
			topicId, userId).Scan(&detail.Content)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTopicNotFound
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
	ctx context.Context, pool *pgxpool.Pool, userId, content string,
) (string, error) {
	topicId := uuid.NewString()
	err := execWithRetry(ctx, pool,
		"INSERT INTO topics (id, user_id, content) VALUES ($1, $2, $3)",
		topicId, userId, content)
	return topicId, err
}

func UpdateTopic(
	ctx context.Context, pool *pgxpool.Pool, userId, topicId, content string,
) error {
	if !isId(topicId) {
		return ErrTopicNotFound
	}
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			"UPDATE topics SET content = $1 WHERE id = $2 AND user_id = $3",
			content, topicId, userId)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrTopicNotFound
		}
		return nil
	})
}

func DeleteTopic(
	ctx context.Context, pool *pgxpool.Pool, userId, topicId string,
) error {
	if !isId(topicId) {
		return ErrTopicNotFound
	}
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var one int
		err := tx.QueryRow(ctx,
			"SELECT 1 FROM topics WHERE id = $1 AND user_id = $2",
			topicId, userId).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTopicNotFound
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			DELETE FROM attempts
			WHERE concept_id IN (SELECT id FROM concepts WHERE topic_id = $1)
		`, topicId)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx,
			"DELETE FROM concepts WHERE topic_id = $1", topicId)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "DELETE FROM topics WHERE id = $1", topicId)
		return err
	})
}

func CreateConcept(
	ctx context.Context, pool *pgxpool.Pool, userId, topicId string,
) (string, error) {
	if !isId(topicId) {
		return "", ErrTopicNotFound
	}
	conceptId := uuid.NewString()
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO concepts (id, topic_id)
			SELECT $1, id FROM topics WHERE id = $2 AND user_id = $3
		`, conceptId, topicId, userId)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrTopicNotFound
		}
		return nil
	})
	return conceptId, err
}

func DeleteConcept(
	ctx context.Context, pool *pgxpool.Pool, userId, conceptId string,
) error {
	if !isId(conceptId) {
		return ErrConceptNotFound
	}
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var one int
		err := tx.QueryRow(ctx, `
			SELECT 1 FROM concepts c JOIN topics t ON t.id = c.topic_id
			WHERE c.id = $1 AND t.user_id = $2
		`, conceptId, userId).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConceptNotFound
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx,
			"DELETE FROM attempts WHERE concept_id = $1", conceptId)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "DELETE FROM concepts WHERE id = $1", conceptId)
		return err
	})
}

func CreateAttempt(
	ctx context.Context, pool *pgxpool.Pool, in NewAttempt, now time.Time,
) (string, error) {
	if !isId(in.ConceptId) {
		return "", ErrConceptNotFound
	}
	attemptId := uuid.NewString()
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO attempts
				(id, concept_id, created_at, question, answer, score)
			SELECT @id, c.id, @created_at, @question, @answer, @score
			FROM concepts c JOIN topics t ON t.id = c.topic_id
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
			return ErrConceptNotFound
		}
		return nil
	})
	return attemptId, err
}

func UpdateAttempt(
	ctx context.Context, pool *pgxpool.Pool, userId, attemptId string, score int,
) error {
	if !isId(attemptId) {
		return ErrAttemptNotFound
	}
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE attempts SET score = $1
			WHERE id = $2 AND concept_id IN (
				SELECT c.id FROM concepts c JOIN topics t ON t.id = c.topic_id
				WHERE t.user_id = $3
			)
		`, score, attemptId, userId)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrAttemptNotFound
		}
		return nil
	})
}

func listConceptIds(
	ctx context.Context, tx pgx.Tx, topicId string,
) ([]string, error) {
	rows, err := tx.Query(ctx,
		"SELECT id FROM concepts WHERE topic_id = $1 ORDER BY id", topicId)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func listAttempts(
	ctx context.Context, tx pgx.Tx, topicId string,
) (map[string][]Attempt, error) {
	rows, err := tx.Query(ctx, `
		SELECT a.concept_id, a.created_at, a.question, a.answer, a.score
		FROM attempts a JOIN concepts c ON c.id = a.concept_id
		WHERE c.topic_id = $1
		ORDER BY a.created_at, a.id
	`, topicId)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	attempts := map[string][]Attempt{}
	for rows.Next() {
		var conceptId string
		var a Attempt
		if err := rows.Scan(&conceptId, &a.CreatedAt,
			&a.Question, &a.Answer, &a.Score); err != nil {
			return nil, err
		}
		attempts[conceptId] = append(attempts[conceptId], a)
	}
	return attempts, rows.Err()
}
