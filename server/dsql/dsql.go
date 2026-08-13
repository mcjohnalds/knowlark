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

type Reason string

const (
	NoTopic           Reason = "no topic"
	NoConcept         Reason = "no concept"
	NoAttempt         Reason = "no attempt"
	TopicTaken        Reason = "topic taken"
	NoConceptContent  Reason = "no concept content"
	ConceptLimit      Reason = "concept limit"
	ConceptNotInTopic Reason = "concept not in topic"
	ConceptUnassigned Reason = "concept unassigned"
	NoCode            Reason = "no code"
	UsedCode          Reason = "used code"
	WrongClient       Reason = "wrong client"
	WrongVerifier     Reason = "wrong verifier"
	NoGrant           Reason = "no grant"
	UsedGrant         Reason = "used grant"
)

type Denial struct {
	Reason Reason
	Slug   string
}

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
) (string, Denial, error) {
	var content string
	var denial Denial
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		content, denial, err = getTopicContent(ctx, tx, userId, topicSlug)
		return err
	})
	return content, denial, err
}

func getTopicContent(
	ctx context.Context, tx pgx.Tx, userId, topicSlug string,
) (string, Denial, error) {
	var content string
	err := tx.QueryRow(ctx,
		"SELECT content FROM topics WHERE user_id = $1 AND slug = $2",
		userId, topicSlug).Scan(&content)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", Denial{NoTopic, topicSlug}, nil
	}
	return content, Denial{}, err
}

func GetTopicContents(
	ctx context.Context, pool *pgxpool.Pool, userId, topicSlug string,
) (TopicContents, Denial, error) {
	var contents TopicContents
	var denial Denial
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		contents, denial, err = getTopicContents(ctx, tx, userId, topicSlug)
		return err
	})
	return contents, denial, err
}

func getTopicContents(
	ctx context.Context, tx pgx.Tx, userId, topicSlug string,
) (TopicContents, Denial, error) {
	var contents TopicContents

	topic, err := getTopic(ctx, tx, userId, topicSlug)
	if errors.Is(err, pgx.ErrNoRows) {
		return contents, Denial{NoTopic, topicSlug}, nil
	}
	if err != nil {
		return contents, Denial{}, err
	}
	contents.Topic = topic
	contents.Concepts, err = listConcepts(ctx, tx, topic.Id)
	if err != nil {
		return contents, Denial{}, err
	}
	contents.Attempts, err = listAttempts(ctx, tx, topic.Id)
	return contents, Denial{}, err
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
) (Denial, error) {
	var denial Denial
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		denial, err = deleteTopic(ctx, tx, userId, topicSlug)
		return err
	})
	return denial, err
}

func deleteTopic(
	ctx context.Context, tx pgx.Tx, userId, topicSlug string,
) (Denial, error) {
	topicId, err := getTopicId(ctx, tx, userId, topicSlug)
	if errors.Is(err, pgx.ErrNoRows) {
		return Denial{NoTopic, topicSlug}, nil
	}
	if err != nil {
		return Denial{}, err
	}
	return Denial{}, deleteTopicById(ctx, tx, topicId)
}

func RecordAttempt(
	ctx context.Context, pool *pgxpool.Pool, in NewAttempt, now time.Time,
) (RecordedAttempt, Denial, error) {
	var recorded RecordedAttempt
	var denial Denial
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		recorded, denial, err = recordAttempt(ctx, tx, in, now)
		return err
	})
	return recorded, denial, err
}

func recordAttempt(
	ctx context.Context, tx pgx.Tx, in NewAttempt, now time.Time,
) (RecordedAttempt, Denial, error) {
	var contents TopicContents
	topic, err := getTopic(ctx, tx, in.UserId, in.TopicSlug)
	if errors.Is(err, pgx.ErrNoRows) {
		return RecordedAttempt{}, Denial{NoTopic, in.TopicSlug}, nil
	}
	if err != nil {
		return RecordedAttempt{}, Denial{}, err
	}
	contents.Topic = topic
	contents.Concepts, err = listConcepts(ctx, tx, topic.Id)
	if err != nil {
		return RecordedAttempt{}, Denial{}, err
	}
	contents.Attempts, err = listAttempts(ctx, tx, topic.Id)
	if err != nil {
		return RecordedAttempt{}, Denial{}, err
	}

	at := slices.IndexFunc(contents.Concepts, func(c Concept) bool {
		return c.Slug == in.ConceptSlug
	})
	if at < 0 {
		if in.ConceptContent == "" {
			return RecordedAttempt{},
				Denial{NoConceptContent, in.ConceptSlug}, nil
		}
		if len(contents.Concepts) >= MaxConcepts {
			return RecordedAttempt{}, Denial{ConceptLimit, in.TopicSlug}, nil
		}
		c, err := insertConcept(ctx, tx, topic.Id, Concept{
			Slug:    in.ConceptSlug,
			Content: in.ConceptContent,
		})
		if err != nil {
			return RecordedAttempt{}, Denial{}, err
		}
		at = len(contents.Concepts)
		contents.Concepts = append(contents.Concepts, c)
	}
	conceptId := contents.Concepts[at].Id

	if in.ConceptContent != "" &&
		in.ConceptContent != contents.Concepts[at].Content {
		err := updateConceptContent(ctx, tx, conceptId, in.ConceptContent)
		if err != nil {
			return RecordedAttempt{}, Denial{}, err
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
			return RecordedAttempt{}, Denial{}, err
		}
		kept := append(contents.Attempts[conceptId], a)
		for len(kept) > MaxAttempts {
			if err := deleteAttempt(ctx, tx, kept[0].Id); err != nil {
				return RecordedAttempt{}, Denial{}, err
			}
			kept = kept[1:]
		}
		contents.Attempts[conceptId] = kept
	}
	recorded := RecordedAttempt{Contents: contents, ConceptId: conceptId}
	return recorded, Denial{}, nil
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
) (Denial, error) {
	var denial Denial
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		denial, err = updateLastAttemptScore(
			ctx, tx, userId, topicSlug, conceptSlug, score)
		return err
	})
	return denial, err
}

func updateLastAttemptScore(
	ctx context.Context, tx pgx.Tx,
	userId, topicSlug, conceptSlug string, score int,
) (Denial, error) {
	topicId, err := getTopicId(ctx, tx, userId, topicSlug)
	if errors.Is(err, pgx.ErrNoRows) {
		return Denial{NoTopic, topicSlug}, nil
	}
	if err != nil {
		return Denial{}, err
	}

	conceptId, err := getConceptId(ctx, tx, topicId, conceptSlug)
	if errors.Is(err, pgx.ErrNoRows) {
		return Denial{NoConcept, conceptSlug}, nil
	}
	if err != nil {
		return Denial{}, err
	}

	attemptId, err := getLastAttemptId(ctx, tx, conceptId)
	if errors.Is(err, pgx.ErrNoRows) {
		return Denial{NoAttempt, conceptSlug}, nil
	}
	if err != nil {
		return Denial{}, err
	}
	_, err = tx.Exec(ctx,
		"UPDATE attempts SET score = $1 WHERE id = $2", score, attemptId)
	return Denial{}, err
}

func SplitTopic(
	ctx context.Context, pool *pgxpool.Pool, userId, sourceSlug string,
	into []NewTopic,
) (Denial, error) {
	var denial Denial
	err := withTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		denial, err = splitTopic(ctx, tx, userId, sourceSlug, into)
		return err
	})
	return denial, err
}

func splitTopic(
	ctx context.Context, tx pgx.Tx, userId, sourceSlug string, into []NewTopic,
) (Denial, error) {
	sourceId, err := getTopicId(ctx, tx, userId, sourceSlug)
	if errors.Is(err, pgx.ErrNoRows) {
		return Denial{NoTopic, sourceSlug}, nil
	}
	if err != nil {
		return Denial{}, err
	}

	denial, err := checkNewSlugs(ctx, tx, userId, sourceSlug, into)
	if err != nil || denial.Reason != "" {
		return denial, err
	}

	concepts, err := listConcepts(ctx, tx, sourceId)
	if err != nil {
		return Denial{}, err
	}
	if denial := checkConceptMoves(concepts, into); denial.Reason != "" {
		return denial, nil
	}

	kept, err := moveConcepts(ctx, tx, userId, sourceId, into, concepts)
	if err != nil || kept {
		return Denial{}, err
	}
	return Denial{}, deleteTopicById(ctx, tx, sourceId)
}

func checkNewSlugs(
	ctx context.Context, tx pgx.Tx, userId, sourceSlug string, into []NewTopic,
) (Denial, error) {
	for _, nt := range into {
		if nt.Slug == sourceSlug {
			continue
		}
		taken, err := isTopicSlugTaken(ctx, tx, userId, nt.Slug)
		if err != nil {
			return Denial{}, err
		}
		if taken {
			return Denial{TopicTaken, nt.Slug}, nil
		}
	}
	return Denial{}, nil
}

func checkConceptMoves(concepts []Concept, into []NewTopic) Denial {
	moved := map[string]bool{}
	for _, nt := range into {
		for _, slug := range nt.ConceptSlugs {
			at := slices.IndexFunc(concepts, func(c Concept) bool {
				return c.Slug == slug
			})
			if at < 0 {
				return Denial{ConceptNotInTopic, slug}
			}
			moved[slug] = true
		}
	}
	for _, c := range concepts {
		if !moved[c.Slug] {
			return Denial{ConceptUnassigned, c.Slug}
		}
	}
	return Denial{}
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
