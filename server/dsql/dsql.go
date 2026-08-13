package dsql

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
	ErrTopicNotFound       = errors.New("topic not found")
	ErrAttemptNotFound     = errors.New("attempt not found")
	ErrConceptContentEmpty = errors.New("concept content required")
	ErrTooManyConcepts     = errors.New("too many concepts")
	ErrInvalidSplit        = errors.New("invalid split")
	ErrInvalidGrant        = errors.New("invalid grant")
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
	ctx context.Context, tx pgx.Tx,
	hash, clientId, redirect, verifier string,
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

func revokeGrant(ctx context.Context, pool *pgxpool.Pool, grantId string) error {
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

const MaxAttempts = 5

const MaxConcepts = 100

const RetryWindow = time.Minute

type Topic struct {
	Id      string
	Slug    string
	Content string
}

type Concept struct {
	Id      string
	Slug    string
	Content string
}

type Attempt struct {
	Id        string
	ConceptId string
	CreatedAt time.Time
	Question  string
	Answer    string
	Score     int
}

type TopicContents struct {
	Topic    Topic
	Concepts []Concept
	Attempts map[string][]Attempt
}

type NewAttempt struct {
	UserId         string
	TopicSlug      string
	ConceptSlug    string
	ConceptContent string
	Question       string
	Answer         string
	Score          int
}

type NewTopic struct {
	Slug         string
	Content      string
	ConceptSlugs []string
}

type RecordedAttempt struct {
	Contents  TopicContents
	ConceptId string
}

func ListTopicSlugs(
	ctx context.Context, pool *pgxpool.Pool, userId string,
) ([]string, error) {
	var slugs []string
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		slugs, err = listTopicSlugs(ctx, tx, userId)
		return err
	})
	return slugs, err
}

func listTopicSlugs(
	ctx context.Context, tx pgx.Tx, userId string,
) ([]string, error) {
	rows, err := tx.Query(ctx,
		"SELECT slug FROM topics WHERE user_id = $1 ORDER BY slug", userId)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func GetTopicContent(
	ctx context.Context, pool *pgxpool.Pool, userId, topicSlug string,
) (string, error) {
	var content string
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		content, err = getTopicContent(ctx, tx, userId, topicSlug)
		return err
	})
	return content, err
}

func getTopicContent(
	ctx context.Context, tx pgx.Tx, userId, topicSlug string,
) (string, error) {
	var content string
	err := tx.QueryRow(ctx,
		"SELECT content FROM topics WHERE user_id = $1 AND slug = $2",
		userId, topicSlug).Scan(&content)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrTopicNotFound
	}
	return content, err
}

func GetTopicContents(
	ctx context.Context, pool *pgxpool.Pool, userId, topicSlug string,
) (TopicContents, error) {
	var contents TopicContents
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		contents, err = getTopicContents(ctx, tx, userId, topicSlug)
		return err
	})
	return contents, err
}

func getTopicContents(
	ctx context.Context, tx pgx.Tx, userId, topicSlug string,
) (TopicContents, error) {
	var contents TopicContents

	topic, err := getTopic(ctx, tx, userId, topicSlug)
	if errors.Is(err, pgx.ErrNoRows) {
		return contents, ErrTopicNotFound
	}
	if err != nil {
		return contents, err
	}
	contents.Topic = topic
	contents.Concepts, err = listConcepts(ctx, tx, topic.Id)
	if err != nil {
		return contents, err
	}
	contents.Attempts, err = listAttempts(ctx, tx, topic.Id)
	return contents, err
}

func UpsertTopic(
	ctx context.Context, pool *pgxpool.Pool, userId, topicSlug, content string,
) error {
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := upsertTopic(ctx, tx, userId, topicSlug, content)
		return err
	})
}

func DeleteTopic(
	ctx context.Context, pool *pgxpool.Pool, userId, topicSlug string,
) error {
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return deleteTopic(ctx, tx, userId, topicSlug)
	})
}

func deleteTopic(
	ctx context.Context, tx pgx.Tx, userId, topicSlug string,
) error {
	topicId, err := getTopicId(ctx, tx, userId, topicSlug)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrTopicNotFound
	}
	if err != nil {
		return err
	}
	return deleteTopicById(ctx, tx, topicId)
}

func RecordAttempt(
	ctx context.Context, pool *pgxpool.Pool, in NewAttempt, now time.Time,
) (RecordedAttempt, error) {
	var recorded RecordedAttempt
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		recorded, err = recordAttempt(ctx, tx, in, now)
		return err
	})
	return recorded, err
}

func recordAttempt(
	ctx context.Context, tx pgx.Tx, in NewAttempt, now time.Time,
) (RecordedAttempt, error) {
	var contents TopicContents
	topic, err := getTopic(ctx, tx, in.UserId, in.TopicSlug)
	if errors.Is(err, pgx.ErrNoRows) {
		return RecordedAttempt{}, ErrTopicNotFound
	}
	if err != nil {
		return RecordedAttempt{}, err
	}
	contents.Topic = topic
	contents.Concepts, err = listConcepts(ctx, tx, topic.Id)
	if err != nil {
		return RecordedAttempt{}, err
	}
	contents.Attempts, err = listAttempts(ctx, tx, topic.Id)
	if err != nil {
		return RecordedAttempt{}, err
	}

	at := slices.IndexFunc(contents.Concepts, func(c Concept) bool {
		return c.Slug == in.ConceptSlug
	})
	if at < 0 {
		if in.ConceptContent == "" {
			return RecordedAttempt{}, ErrConceptContentEmpty
		}
		if len(contents.Concepts) >= MaxConcepts {
			return RecordedAttempt{}, ErrTooManyConcepts
		}
		c, err := insertConcept(ctx, tx, topic.Id, Concept{
			Slug:    in.ConceptSlug,
			Content: in.ConceptContent,
		})
		if err != nil {
			return RecordedAttempt{}, err
		}
		at = len(contents.Concepts)
		contents.Concepts = append(contents.Concepts, c)
	}
	conceptId := contents.Concepts[at].Id

	if in.ConceptContent != "" &&
		in.ConceptContent != contents.Concepts[at].Content {
		err := updateConceptContent(ctx, tx, conceptId, in.ConceptContent)
		if err != nil {
			return RecordedAttempt{}, err
		}
		contents.Concepts[at].Content = in.ConceptContent
	}

	a := Attempt{
		ConceptId: conceptId,
		CreatedAt: now,
		Question:  in.Question,
		Answer:    in.Answer,
		Score:     in.Score,
	}
	if !hasRecentDuplicate(contents.Attempts[conceptId], a, now) {
		a, err = insertAttempt(ctx, tx, a)
		if err != nil {
			return RecordedAttempt{}, err
		}
		kept := append(contents.Attempts[conceptId], a)
		for len(kept) > MaxAttempts {
			if err := deleteAttempt(ctx, tx, kept[0].Id); err != nil {
				return RecordedAttempt{}, err
			}
			kept = kept[1:]
		}
		contents.Attempts[conceptId] = kept
	}
	recorded := RecordedAttempt{Contents: contents, ConceptId: conceptId}
	return recorded, nil
}

func hasRecentDuplicate(attempts []Attempt, a Attempt, now time.Time) bool {
	for _, p := range attempts {
		if p.Question == a.Question && p.Answer == a.Answer &&
			p.Score == a.Score && now.Sub(p.CreatedAt) < RetryWindow {
			return true
		}
	}
	return false
}

func UpdateLastAttemptScore(
	ctx context.Context, pool *pgxpool.Pool,
	userId, topicSlug, conceptSlug string, score int,
) error {
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return updateLastAttemptScore(
			ctx, tx, userId, topicSlug, conceptSlug, score)
	})
}

func updateLastAttemptScore(
	ctx context.Context, tx pgx.Tx,
	userId, topicSlug, conceptSlug string, score int,
) error {
	topicId, err := getTopicId(ctx, tx, userId, topicSlug)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrTopicNotFound
	}
	if err != nil {
		return err
	}

	conceptId, err := getConceptId(ctx, tx, topicId, conceptSlug)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAttemptNotFound
	}
	if err != nil {
		return err
	}

	attemptId, err := getLastAttemptId(ctx, tx, conceptId)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAttemptNotFound
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx,
		"UPDATE attempts SET score = $1 WHERE id = $2", score, attemptId)
	return err
}

func SplitTopic(
	ctx context.Context, pool *pgxpool.Pool, userId, sourceSlug string,
	into []NewTopic,
) error {
	return withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return splitTopic(ctx, tx, userId, sourceSlug, into)
	})
}

func splitTopic(
	ctx context.Context, tx pgx.Tx, userId, sourceSlug string, into []NewTopic,
) error {
	sourceId, err := getTopicId(ctx, tx, userId, sourceSlug)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrTopicNotFound
	}
	if err != nil {
		return err
	}

	if err := checkNewSlugs(ctx, tx, userId, sourceSlug, into); err != nil {
		return err
	}

	concepts, err := listConcepts(ctx, tx, sourceId)
	if err != nil {
		return err
	}
	if err := checkConceptMoves(concepts, into); err != nil {
		return err
	}

	kept, err := moveConcepts(ctx, tx, userId, sourceId, into, concepts)
	if err != nil || kept {
		return err
	}
	return deleteTopicById(ctx, tx, sourceId)
}

func checkNewSlugs(
	ctx context.Context, tx pgx.Tx, userId, sourceSlug string, into []NewTopic,
) error {
	for _, nt := range into {
		if nt.Slug == sourceSlug {
			continue
		}
		taken, err := isTopicSlugTaken(ctx, tx, userId, nt.Slug)
		if err != nil {
			return err
		}
		if taken {
			return fmt.Errorf(
				"%w: topic %q already exists", ErrInvalidSplit, nt.Slug)
		}
	}
	return nil
}

func checkConceptMoves(concepts []Concept, into []NewTopic) error {
	moved := map[string]bool{}
	for _, nt := range into {
		for _, slug := range nt.ConceptSlugs {
			at := slices.IndexFunc(concepts, func(c Concept) bool {
				return c.Slug == slug
			})
			if at < 0 {
				return fmt.Errorf("%w: the topic has no concept %q",
					ErrInvalidSplit, slug)
			}
			moved[slug] = true
		}
	}
	for _, c := range concepts {
		if !moved[c.Slug] {
			return fmt.Errorf("%w: concept %q is not assigned to a new topic",
				ErrInvalidSplit, c.Slug)
		}
	}
	return nil
}

func moveConcepts(
	ctx context.Context, tx pgx.Tx, userId, sourceId string,
	into []NewTopic, concepts []Concept,
) (bool, error) {
	ids := map[string]string{}
	for _, c := range concepts {
		ids[c.Slug] = c.Id
	}
	kept := false
	for _, nt := range into {
		topicId, err := upsertTopic(ctx, tx, userId, nt.Slug, nt.Content)
		if err != nil {
			return false, err
		}
		kept = kept || topicId == sourceId
		for _, slug := range nt.ConceptSlugs {
			if err := updateConceptTopic(ctx, tx, ids[slug], topicId); err != nil {
				return false, err
			}
		}
	}
	return kept, nil
}

func getTopic(
	ctx context.Context, tx pgx.Tx, userId, topicSlug string,
) (Topic, error) {
	t := Topic{Slug: topicSlug}
	err := tx.QueryRow(ctx,
		"SELECT id, content FROM topics WHERE user_id = $1 AND slug = $2",
		userId, topicSlug).Scan(&t.Id, &t.Content)
	return t, err
}

func getTopicId(
	ctx context.Context, tx pgx.Tx, userId, topicSlug string,
) (string, error) {
	var id string
	err := tx.QueryRow(ctx,
		"SELECT id FROM topics WHERE user_id = $1 AND slug = $2",
		userId, topicSlug).Scan(&id)
	return id, err
}

func isTopicSlugTaken(
	ctx context.Context, tx pgx.Tx, userId, topicSlug string,
) (bool, error) {
	_, err := getTopicId(ctx, tx, userId, topicSlug)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func upsertTopic(
	ctx context.Context, tx pgx.Tx, userId, topicSlug, content string,
) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `
		INSERT INTO topics (id, user_id, slug, content)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (user_id, slug) DO UPDATE SET content = EXCLUDED.content
		RETURNING id
	`, uuid.NewString(), userId, topicSlug, content).Scan(&id)
	return id, err
}

func deleteTopicById(ctx context.Context, tx pgx.Tx, topicId string) error {
	_, err := tx.Exec(ctx, `
		DELETE FROM attempts
		WHERE concept_id IN (SELECT id FROM concepts WHERE topic_id = $1)
	`, topicId)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "DELETE FROM concepts WHERE topic_id = $1", topicId)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "DELETE FROM topics WHERE id = $1", topicId)
	return err
}

func listConcepts(
	ctx context.Context, tx pgx.Tx, topicId string,
) ([]Concept, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, slug, content FROM concepts
		WHERE topic_id = $1
		ORDER BY slug
	`, topicId)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var concepts []Concept
	for rows.Next() {
		var c Concept
		if err := rows.Scan(&c.Id, &c.Slug, &c.Content); err != nil {
			return nil, err
		}
		concepts = append(concepts, c)
	}
	return concepts, rows.Err()
}

func getConceptId(
	ctx context.Context, tx pgx.Tx, topicId, conceptSlug string,
) (string, error) {
	var id string
	err := tx.QueryRow(ctx,
		"SELECT id FROM concepts WHERE topic_id = $1 AND slug = $2",
		topicId, conceptSlug).Scan(&id)
	return id, err
}

func insertConcept(
	ctx context.Context, tx pgx.Tx, topicId string, c Concept,
) (Concept, error) {
	c.Id = uuid.NewString()
	_, err := tx.Exec(ctx, `
		INSERT INTO concepts (id, topic_id, slug, content)
		VALUES ($1, $2, $3, $4)
	`, c.Id, topicId, c.Slug, c.Content)
	return c, err
}

func updateConceptContent(
	ctx context.Context, tx pgx.Tx, conceptId, content string,
) error {
	_, err := tx.Exec(ctx,
		"UPDATE concepts SET content = $1 WHERE id = $2", content, conceptId)
	return err
}

func updateConceptTopic(
	ctx context.Context, tx pgx.Tx, conceptId, topicId string,
) error {
	_, err := tx.Exec(ctx,
		"UPDATE concepts SET topic_id = $1 WHERE id = $2", topicId, conceptId)
	return err
}

func listAttempts(
	ctx context.Context, tx pgx.Tx, topicId string,
) (map[string][]Attempt, error) {
	rows, err := tx.Query(ctx, `
		SELECT a.id, a.concept_id, a.created_at, a.question, a.answer, a.score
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
		var a Attempt
		if err := rows.Scan(&a.Id, &a.ConceptId, &a.CreatedAt,
			&a.Question, &a.Answer, &a.Score); err != nil {
			return nil, err
		}
		attempts[a.ConceptId] = append(attempts[a.ConceptId], a)
	}
	return attempts, rows.Err()
}

func getLastAttemptId(
	ctx context.Context, tx pgx.Tx, conceptId string,
) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `
		SELECT id FROM attempts
		WHERE concept_id = $1
		ORDER BY created_at DESC, id DESC
		LIMIT 1
	`, conceptId).Scan(&id)
	return id, err
}

func insertAttempt(
	ctx context.Context, tx pgx.Tx, a Attempt,
) (Attempt, error) {
	a.Id = uuid.NewString()
	_, err := tx.Exec(ctx, `
		INSERT INTO attempts
			(id, concept_id, created_at, question, answer, score)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, a.Id, a.ConceptId, a.CreatedAt, a.Question, a.Answer, a.Score)
	return a, err
}

func deleteAttempt(ctx context.Context, tx pgx.Tx, attemptId string) error {
	_, err := tx.Exec(ctx, "DELETE FROM attempts WHERE id = $1", attemptId)
	return err
}
