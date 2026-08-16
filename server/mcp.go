package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const passScore = 90

const headChars = 100

var intervals = []time.Duration{
	0,
	// SuperMemo's method.
	24 * time.Hour,
	6 * 24 * time.Hour,
	15 * 24 * time.Hour,
	37 * 24 * time.Hour,
	92 * 24 * time.Hour,
}

var mcpInstructions = formatMarkdownConst(`
Cram MCP is a service that lets people cram knowledge into their human brain as
fast as possible via MCP, mastery learning, and spaced repetition.

You can add learning material to Cram MCP or ask quiz questions.

# Key concepts

- Topic: Learning material.
- Concept: An idea that you derive from a topic. Cram will mark a concept as
  due when it's ready for use in a quiz.
- Attempt: The user's attempt at answering a question you asked, scored between
  0 and 100.
- Content: markdown text of a resource.

# How to quiz the user

- Call ~topic_list~.
- Pick a topic.
- Call ~topic_get~.
- Choose at random between:
  - Using an existing due concept.
  - Thinking of a new concept, not already covered by any existing concept.
    Call ~concept_create~.
- Ask the user a question that tests their understanding of the concept.
- After the user answers, decide on a score between 0 and 100, depending on how
  correct the answer was.
- Tell the user their score and explain what they got wrong.
- Call ~attempt_create~.
- Ask the user if they would like another quiz question.
- If the user disputes the score and they are wrong, push back. If they are
  right, or if they persist, call ~attempt_update~.

# Topics

When the user wants to add learning material to Cram, use ~topic_list~,
~topic_get~, ~topic_create~, and ~topic_update~.
`)

func formatMarkdownConst(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "~", "`"))
}

func createTextResult(texts ...string) *mcp.CallToolResult {
	res := &mcp.CallToolResult{}
	for _, t := range texts {
		res.Content = append(res.Content, &mcp.TextContent{Text: t})
	}
	return res
}

func createErrorResult(format string, a ...any) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{
			&mcp.TextContent{Text: fmt.Sprintf(format, a...)},
		},
	}
}

func getPassStreak(attempts []listAttemptsResultAttempt) int {
	n := 0
	for i := len(attempts) - 1; i >= 0; i-- {
		if attempts[i].Score < passScore {
			break
		}
		n++
	}
	return n
}

func isConceptDue(attempts []listAttemptsResultAttempt, now time.Time) bool {
	if len(attempts) == 0 {
		return true
	}
	i := min(getPassStreak(attempts), len(intervals)-1)
	dueAt := attempts[len(attempts)-1].CreatedAt.Add(intervals[i])
	return !now.Before(dueAt)
}

func getHead(s string) string {
	r := []rune(s)
	if len(r) <= headChars {
		return s
	}
	return string(r[:headChars])
}

func getToolUserId(req *mcp.CallToolRequest) (uuid.UUID, error) {
	userId, err := uuid.Parse(req.Extra.TokenInfo.UserID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("parse user id: %w", err)
	}
	return userId, nil
}

type topicListIn struct{}

type topicHeadOut struct {
	TopicId string `json:"topic_id"`
	Head    string `json:"head"`
}

func handleTopicListToolCall(
	ctx context.Context, req *mcp.CallToolRequest, _ topicListIn,
) (*mcp.CallToolResult, any, error) {
	userId, err := getToolUserId(req)
	if err != nil {
		return nil, nil, err
	}
	topics, err := listTopics(ctx, db, userId)
	if err != nil {
		return nil, nil, fmt.Errorf("list topics: %w", err)
	}
	out := []topicHeadOut{}
	for _, t := range topics {
		out = append(out, topicHeadOut{t.Id.String(), getHead(t.Content)})
	}
	return createTextResult(marshal(struct {
		Topics []topicHeadOut `json:"topics"`
	}{out})), nil, nil
}

type topicGetIn struct {
	TopicId string `json:"topic_id"`
}

type attemptOut struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Score    int    `json:"score"`
}

type conceptOut struct {
	ConceptId string       `json:"concept_id"`
	Due       bool         `json:"due"`
	Attempts  []attemptOut `json:"attempts"`
}

func handleTopicGetToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in topicGetIn,
) (*mcp.CallToolResult, any, error) {
	userId, err := getToolUserId(req)
	if err != nil {
		return nil, nil, err
	}
	topicId, err := uuid.Parse(in.TopicId)
	if err != nil {
		return createErrorResult("unknown topic %s", in.TopicId), nil, nil
	}
	detail, err := getTopic(ctx, db, userId, topicId)
	if errors.Is(err, errNotFound) {
		return createErrorResult("unknown topic %s", in.TopicId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get topic: %w", err)
	}

	now := time.Now()
	concepts := []conceptOut{}
	for _, conceptId := range detail.ConceptIds {
		attempts := detail.Attempts[conceptId]
		out := []attemptOut{}
		for _, a := range attempts {
			out = append(out, attemptOut{a.Question, a.Answer, a.Score})
		}
		concepts = append(concepts,
			conceptOut{conceptId.String(), isConceptDue(attempts, now), out})
	}
	return createTextResult(marshal(struct {
		Content  string       `json:"content"`
		Concepts []conceptOut `json:"concepts"`
	}{detail.Content, concepts})), nil, nil
}

type topicCreateIn struct {
	Content string `json:"content"`
}

func handleTopicCreateToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in topicCreateIn,
) (*mcp.CallToolResult, any, error) {
	userId, err := getToolUserId(req)
	if err != nil {
		return nil, nil, err
	}
	topicId, err := createTopic(ctx, db, userId, in.Content)
	if err != nil {
		return nil, nil, fmt.Errorf("create topic: %w", err)
	}
	return createTextResult(marshal(struct {
		TopicId string `json:"topic_id"`
	}{topicId.String()})), nil, nil
}

type topicUpdateIn struct {
	TopicId string `json:"topic_id"`
	Content string `json:"content"`
}

func handleTopicUpdateToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in topicUpdateIn,
) (*mcp.CallToolResult, any, error) {
	userId, err := getToolUserId(req)
	if err != nil {
		return nil, nil, err
	}
	topicId, err := uuid.Parse(in.TopicId)
	if err != nil {
		return createErrorResult("unknown topic %s", in.TopicId), nil, nil
	}
	err = updateTopic(ctx, db, userId, topicId, in.Content)
	if errors.Is(err, errNotFound) {
		return createErrorResult("unknown topic %s", in.TopicId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("update topic: %w", err)
	}
	return createTextResult("Updated."), nil, nil
}

type topicDeleteIn struct {
	TopicId string `json:"topic_id"`
}

func handleTopicDeleteToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in topicDeleteIn,
) (*mcp.CallToolResult, any, error) {
	userId, err := getToolUserId(req)
	if err != nil {
		return nil, nil, err
	}
	topicId, err := uuid.Parse(in.TopicId)
	if err != nil {
		return createErrorResult("unknown topic %s", in.TopicId), nil, nil
	}
	err = deleteTopic(ctx, db, userId, topicId)
	if errors.Is(err, errNotFound) {
		return createErrorResult("unknown topic %s", in.TopicId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("delete topic: %w", err)
	}
	return createTextResult("Deleted."), nil, nil
}

type conceptCreateIn struct {
	TopicId string `json:"topic_id"`
}

func handleConceptCreateToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in conceptCreateIn,
) (*mcp.CallToolResult, any, error) {
	userId, err := getToolUserId(req)
	if err != nil {
		return nil, nil, err
	}
	topicId, err := uuid.Parse(in.TopicId)
	if err != nil {
		return createErrorResult("unknown topic %s", in.TopicId), nil, nil
	}
	conceptId, err := createConcept(ctx, db, userId, topicId)
	if errors.Is(err, errNotFound) {
		return createErrorResult("unknown topic %s", in.TopicId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("create concept: %w", err)
	}
	return createTextResult(marshal(struct {
		ConceptId string `json:"concept_id"`
	}{conceptId.String()})), nil, nil
}

type conceptDeleteIn struct {
	ConceptId string `json:"concept_id"`
}

func handleConceptDeleteToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in conceptDeleteIn,
) (*mcp.CallToolResult, any, error) {
	userId, err := getToolUserId(req)
	if err != nil {
		return nil, nil, err
	}
	conceptId, err := uuid.Parse(in.ConceptId)
	if err != nil {
		return createErrorResult("unknown concept %s", in.ConceptId), nil, nil
	}
	err = deleteConcept(ctx, db, userId, conceptId)
	if errors.Is(err, errNotFound) {
		return createErrorResult("unknown concept %s", in.ConceptId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("delete concept: %w", err)
	}
	return createTextResult("Deleted."), nil, nil
}

type attemptCreateIn struct {
	ConceptId string `json:"concept_id"`
	Question  string `json:"question"`
	Answer    string `json:"answer"`
	Score     int    `json:"score"`
}

func handleAttemptCreateToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in attemptCreateIn,
) (*mcp.CallToolResult, any, error) {
	userId, err := getToolUserId(req)
	if err != nil {
		return nil, nil, err
	}
	conceptId, err := uuid.Parse(in.ConceptId)
	if err != nil {
		return createErrorResult("unknown concept %s", in.ConceptId), nil, nil
	}
	attemptId, err := createAttempt(ctx, db, createAttemptOptions{
		UserId:    userId,
		ConceptId: conceptId,
		Question:  in.Question,
		Answer:    in.Answer,
		Score:     in.Score,
	}, time.Now())
	if errors.Is(err, errNotFound) {
		return createErrorResult("unknown concept %s", in.ConceptId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("create attempt: %w", err)
	}
	return createTextResult(marshal(struct {
		AttemptId string `json:"attempt_id"`
	}{attemptId.String()})), nil, nil
}

type attemptUpdateIn struct {
	AttemptId string `json:"attempt_id"`
	Score     int    `json:"score"`
}

func handleAttemptUpdateToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in attemptUpdateIn,
) (*mcp.CallToolResult, any, error) {
	userId, err := getToolUserId(req)
	if err != nil {
		return nil, nil, err
	}
	attemptId, err := uuid.Parse(in.AttemptId)
	if err != nil {
		return createErrorResult("unknown attempt %s", in.AttemptId), nil, nil
	}
	err = updateAttempt(ctx, db, userId, attemptId, in.Score)
	if errors.Is(err, errNotFound) {
		return createErrorResult("unknown attempt %s", in.AttemptId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("update attempt: %w", err)
	}
	return createTextResult("Updated."), nil, nil
}

func newServer(log *slog.Logger) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "cram",
		Title:   "Cram MCP",
		Version: "0.1.0",
	}, &mcp.ServerOptions{Instructions: mcpInstructions})

	server.AddReceivingMiddleware(logMiddleware(log))

	mcp.AddTool(server, &mcp.Tool{
		Name:        "topic_list",
		InputSchema: &jsonschema.Schema{Type: "object"},
	}, handleTopicListToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "topic_get",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id": {Type: "string"},
			},
			Required: []string{"topic_id"},
		},
	}, handleTopicGetToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "topic_create",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"content": {Type: "string"},
			},
			Required: []string{"content"},
		},
	}, handleTopicCreateToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "topic_update",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id": {Type: "string"},
				"content":  {Type: "string"},
			},
			Required: []string{"topic_id", "content"},
		},
	}, handleTopicUpdateToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "topic_delete",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id": {Type: "string"},
			},
			Required: []string{"topic_id"},
		},
	}, handleTopicDeleteToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "concept_create",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id": {Type: "string"},
			},
			Required: []string{"topic_id"},
		},
	}, handleConceptCreateToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "concept_delete",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"concept_id": {Type: "string"},
			},
			Required: []string{"concept_id"},
		},
	}, handleConceptDeleteToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "attempt_create",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"concept_id": {Type: "string"},
				"question":   {Type: "string"},
				"answer":     {Type: "string"},
				"score": {
					Type:    "integer",
					Minimum: jsonschema.Ptr(0.0),
					Maximum: jsonschema.Ptr(100.0),
				},
			},
			Required: []string{"concept_id", "question", "answer", "score"},
		},
	}, handleAttemptCreateToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "attempt_update",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"attempt_id": {Type: "string"},
				"score": {
					Type:    "integer",
					Minimum: jsonschema.Ptr(0.0),
					Maximum: jsonschema.Ptr(100.0),
				},
			},
			Required: []string{"attempt_id", "score"},
		},
	}, handleAttemptUpdateToolCall)

	return server
}

func logMiddleware(log *slog.Logger) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(
			ctx context.Context, method string, req mcp.Request,
		) (mcp.Result, error) {
			p, ok := req.GetParams().(*mcp.CallToolParamsRaw)
			if !ok {
				return next(ctx, method, req)
			}
			log.InfoContext(ctx, "tool call start", "tool", p.Name)
			res, err := next(ctx, method, req)
			if text := describeError(res, err); text != "" {
				log.ErrorContext(ctx, "error", "err", text)
			}
			log.InfoContext(ctx, "tool call end")
			return res, err
		}
	}
}

func describeError(res mcp.Result, err error) string {
	if err != nil {
		return err.Error()
	}
	ctr, ok := res.(*mcp.CallToolResult)
	if !ok || !ctr.IsError {
		return ""
	}
	for _, c := range ctr.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			return t.Text
		}
	}
	return "tool failed"
}

func mcpHandler(log *slog.Logger) http.Handler {
	server := newServer(log)
	return mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true},
	)
}

type listTopicsResult struct {
	Id      uuid.UUID
	Content string
}

func listTopics(
	ctx context.Context, pool *pgxpool.Pool, userId uuid.UUID,
) ([]listTopicsResult, error) {
	var topics []listTopicsResult
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		rows, err := tx.Query(ctx, `
			SELECT id, content FROM topics WHERE user_id = @user_id
			ORDER BY id
		`, pgx.NamedArgs{"user_id": userId})
		if err != nil {
			return err
		}
		topics, err = pgx.CollectRows(
			rows, pgx.RowToStructByPos[listTopicsResult])
		return err
	})
	return topics, err
}

type getTopicResult struct {
	Content    string
	ConceptIds []uuid.UUID
	Attempts   map[uuid.UUID][]listAttemptsResultAttempt
}

type listAttemptsResultAttempt struct {
	CreatedAt time.Time
	Question  string
	Answer    string
	Score     int
}

func getTopic(
	ctx context.Context, pool *pgxpool.Pool, userId, topicId uuid.UUID,
) (getTopicResult, error) {
	var detail getTopicResult
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		err := tx.QueryRow(ctx, `
			SELECT content FROM topics
			WHERE id = @topic_id AND user_id = @user_id
		`, pgx.NamedArgs{
			"topic_id": topicId,
			"user_id":  userId,
		}).Scan(&detail.Content)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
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

func createTopic(
	ctx context.Context, pool *pgxpool.Pool, userId uuid.UUID, content string,
) (uuid.UUID, error) {
	topicId := uuid.New()
	err := executeDSQLWithRetry(ctx, pool, `
		INSERT INTO topics (id, user_id, content)
		VALUES (@id, @user_id, @content)
	`, pgx.NamedArgs{
		"id":      topicId,
		"user_id": userId,
		"content": content,
	})
	return topicId, err
}

func updateTopic(
	ctx context.Context, pool *pgxpool.Pool,
	userId, topicId uuid.UUID, content string,
) error {
	return withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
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
			return errNotFound
		}
		return nil
	})
}

func deleteTopic(
	ctx context.Context, pool *pgxpool.Pool, userId, topicId uuid.UUID,
) error {
	return withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		var one int
		err := tx.QueryRow(ctx, `
			SELECT 1 FROM topics WHERE id = @topic_id AND user_id = @user_id
		`, pgx.NamedArgs{
			"topic_id": topicId,
			"user_id":  userId,
		}).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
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

func createConcept(
	ctx context.Context, pool *pgxpool.Pool, userId, topicId uuid.UUID,
) (uuid.UUID, error) {
	conceptId := uuid.New()
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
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
			return errNotFound
		}
		return nil
	})
	return conceptId, err
}

func deleteConcept(
	ctx context.Context, pool *pgxpool.Pool, userId, conceptId uuid.UUID,
) error {
	return withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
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
			return errNotFound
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

type createAttemptOptions struct {
	UserId    uuid.UUID
	ConceptId uuid.UUID
	Question  string
	Answer    string
	Score     int
}

func createAttempt(
	ctx context.Context, pool *pgxpool.Pool,
	in createAttemptOptions, now time.Time,
) (uuid.UUID, error) {
	attemptId := uuid.New()
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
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
			return errNotFound
		}
		return nil
	})
	return attemptId, err
}

func updateAttempt(
	ctx context.Context, pool *pgxpool.Pool,
	userId, attemptId uuid.UUID, score int,
) error {
	return withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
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
			return errNotFound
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
) (map[uuid.UUID][]listAttemptsResultAttempt, error) {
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

	attempts := map[uuid.UUID][]listAttemptsResultAttempt{}
	for rows.Next() {
		var conceptId uuid.UUID
		var a listAttemptsResultAttempt
		if err := rows.Scan(&conceptId, &a.CreatedAt,
			&a.Question, &a.Answer, &a.Score); err != nil {
			return nil, err
		}
		attempts[conceptId] = append(attempts[conceptId], a)
	}
	return attempts, rows.Err()
}
