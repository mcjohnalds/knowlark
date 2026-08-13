package dsql

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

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
