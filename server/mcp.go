package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const passScore = 90

var reviewIntervals = []time.Duration{
	0,
	time.Minute,
	10 * time.Minute,
	24 * time.Hour,
	6 * 24 * time.Hour,
	15 * 24 * time.Hour,
	37 * 24 * time.Hour,
	92 * 24 * time.Hour,
}

const initializeInstructions = `
Cram MCP is a service that lets people cram knowledge into their human brain as
fast as possible via MCP, mastery learning, and spaced repetition.

You can add learning material to Cram MCP or ask quiz questions.

# Key concepts

- Topic: Learning material. A topic is exhausted when its content holds no idea
  that a concept does not already cover.
- Concept: One thing the user learns, derived from a topic. Cram will mark a
  concept as due when it's ready for use in a quiz. Either atomic or
  integrative.
- Atomic concept: The smallest piece of knowledge that is worth learning on its
  own.
- Integrative concept: Relates two or more concepts that the user mastered.
- Attempt: The user's attempt at answering a question you asked, scored between
  0 and 100.
- Quiz: a process you follow where you ask the user a question and score their
  answer.

# How to quiz the user

- Call ~quiz_next~. Follow the instructions.
- After the user answers, decide on a score between 0 and 100, depending on how
  correct the answer was.
- Tell the user their score and explain what they got wrong.
- Call ~attempt_create~.
- If the user disputes the score and they are wrong, push back. If they are
  right, or if they persist, call ~attempt_update~.
- Ask the user if they would like another quiz question. If they do, call
  ~quiz_next~ again.

# Topics

When the user wants to add learning material to Cram, use ~topic_list~,
~topic_get~, ~topic_create~, and ~topic_update~.

Whenever you add content to a topic, clear its exhausted flag.
`

const instructionDueConcept = `
A concept is due. Call ~concept_get({"concept_id": "$concept_id"})~,
~topic_get({"topic_id": "$topic_id"})~, and
~attempt_list({"concept_id": "$concept_id"})~. Ask the user a question that
tests the concept from a different angle than the questions you already asked.
`

const instructionNewConcept = `
Nothing is due. Call ~topic_get({"topic_id": "$topic_id"})~ and
~concept_list({"topic_id": "$topic_id"})~.

If two or more mastered concepts relate to each other, and no concept covers
that relation, write it as an integrative concept.

Otherwise, if the content holds a knowledge component that no concept covers,
write it as an atomic concept.

Otherwise, call ~topic_update~ for the topic with the exhausted flag set, call
~quiz_next~ again, and stop here.

Call ~concept_create~ with the concept you wrote, then ask the user a question
about it.
`

const instructionResting = `
Nothing is due and every topic is exhausted. Tell the user to take a break or
add new learning material.
`

const instructionNoTopics = `
The user has no learning material. Ask the user to add some.
`

type mcpServer struct {
	pool *pgxpool.Pool
}

func newMCPServer(pool *pgxpool.Pool) *mcp.Server {
	m := &mcpServer{pool: pool}
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "cram",
		Title:   "Cram MCP",
		Version: "0.1.0",
	}, &mcp.ServerOptions{
		Instructions: formatInstruction(initializeInstructions),
	})

	server.AddReceivingMiddleware(withLogMcpMiddleware())

	mcp.AddTool(server, &mcp.Tool{
		Name:        "quiz_next",
		InputSchema: &jsonschema.Schema{Type: "object"},
	}, m.handleQuizNextToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "topic_list",
		InputSchema: &jsonschema.Schema{Type: "object"},
	}, m.handleTopicListToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "topic_get",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id": {Type: "string"},
			},
			Required: []string{"topic_id"},
		},
	}, m.handleTopicGetToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "topic_create",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"name":    {Type: "string"},
				"content": {Type: "string"},
			},
			Required: []string{"name", "content"},
		},
	}, m.handleTopicCreateToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "topic_update",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id":  {Type: "string"},
				"name":      {Type: "string"},
				"content":   {Type: "string"},
				"exhausted": {Type: "boolean"},
			},
			Required: []string{"topic_id", "name", "content", "exhausted"},
		},
	}, m.handleTopicUpdateToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "topic_delete",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id": {Type: "string"},
			},
			Required: []string{"topic_id"},
		},
	}, m.handleTopicDeleteToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "concept_create",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id": {Type: "string"},
				"name":     {Type: "string"},
			},
			Required: []string{"topic_id", "name"},
		},
	}, m.handleConceptCreateToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "concept_get",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"concept_id": {Type: "string"},
			},
			Required: []string{"concept_id"},
		},
	}, m.handleConceptGetToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "concept_list",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id": {Type: "string"},
			},
			Required: []string{"topic_id"},
		},
	}, m.handleConceptListToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "concept_update",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"concept_id": {Type: "string"},
				"name":       {Type: "string"},
			},
			Required: []string{"concept_id", "name"},
		},
	}, m.handleConceptUpdateToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "concept_delete",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"concept_id": {Type: "string"},
			},
			Required: []string{"concept_id"},
		},
	}, m.handleConceptDeleteToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "attempt_create",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"concept_id": {Type: "string"},
				"question":   {Type: "string"},
				"score": {
					Type:    "integer",
					Minimum: jsonschema.Ptr(0.0),
					Maximum: jsonschema.Ptr(100.0),
				},
			},
			Required: []string{"concept_id", "question", "score"},
		},
	}, m.handleAttemptCreateToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "attempt_list",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"concept_id": {Type: "string"},
			},
			Required: []string{"concept_id"},
		},
	}, m.handleAttemptListToolCall)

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
	}, m.handleAttemptUpdateToolCall)

	return server
}

func mcpHandler(pool *pgxpool.Pool) http.Handler {
	server := newMCPServer(pool)
	return mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true},
	)
}

func withLogMcpMiddleware() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(
			ctx context.Context, method string, req mcp.Request,
		) (mcp.Result, error) {
			addLog(ctx, "mcpMethod", method)
			if p, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok {
				addLog(ctx, "mcpTool", p.Name)
			}
			res, err := next(ctx, method, req)
			if failure := findToolError(res, err); failure != nil {
				addLog(ctx, "error", failure.Error())
			}
			return res, err
		}
	}
}

func findToolError(res mcp.Result, err error) error {
	if err != nil {
		return err
	}
	ctr, ok := res.(*mcp.CallToolResult)
	if !ok || !ctr.IsError {
		return nil
	}
	for _, c := range ctr.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			return errors.New(t.Text)
		}
	}
	return errors.New("tool failed")
}

type quizNextIn struct{}

func (m *mcpServer) handleQuizNextToolCall(
	ctx context.Context, req *mcp.CallToolRequest, _ quizNextIn,
) (*mcp.CallToolResult, any, error) {
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	type quizState struct {
		Topics   []topicRow
		Concepts []quizConcept
		Attempts []quizAttempt
	}

	state, err := withDSQLTransactionResult(ctx, m.pool, func(
		ctx context.Context, tx pgx.Tx,
	) (quizState, error) {
		var state quizState
		var err error
		state.Topics, err = selectTopics(ctx, tx, userId)
		if err != nil {
			return quizState{}, fmt.Errorf("select topics: %w", err)
		}
		state.Concepts, err = selectQuizConcepts(ctx, tx, userId)
		if err != nil {
			return quizState{}, fmt.Errorf("select concepts: %w", err)
		}
		state.Attempts, err = selectQuizAttempts(ctx, tx, userId)
		if err != nil {
			return quizState{}, fmt.Errorf("select attempts: %w", err)
		}
		return state, nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("get quiz state: %w", err)
	}
	next := getNextDueConcept(state.Concepts, state.Attempts, time.Now())
	if next != nil {
		addLog(ctx, "quizInstructions", "dueConcept")
		addLog(ctx, "topicId", next.TopicId.String())
		addLog(ctx, "conceptId", next.Id.String())
		return createTextResult(formatInstruction(instructionDueConcept,
			"$topic_id", next.TopicId.String(),
			"$concept_id", next.Id.String())), nil, nil
	}
	if len(state.Topics) == 0 {
		addLog(ctx, "quizInstructions", "noTopics")
		return createTextResult(
			formatInstruction(instructionNoTopics)), nil, nil
	}
	for _, t := range state.Topics {
		if !t.Exhausted {
			addLog(ctx, "quizInstructions", "newConcept")
			addLog(ctx, "topicId", t.Id.String())
			return createTextResult(formatInstruction(
				instructionNewConcept, "$topic_id", t.Id.String(),
			)), nil, nil
		}
	}
	addLog(ctx, "quizInstructions", "resting")
	return createTextResult(formatInstruction(instructionResting)), nil, nil
}

type topicListIn struct{}

type topicHeadOut struct {
	TopicId string `json:"topic_id"`
	Name    string `json:"name"`
}

func (m *mcpServer) handleTopicListToolCall(
	ctx context.Context, req *mcp.CallToolRequest, _ topicListIn,
) (*mcp.CallToolResult, any, error) {
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	topics, err := listTopics(ctx, m.pool, userId)
	if err != nil {
		return nil, nil, fmt.Errorf("list topics: %w", err)
	}
	out := []topicHeadOut{}
	for _, t := range topics {
		out = append(out, topicHeadOut{t.Id.String(), t.Name})
	}
	return createTextResult(marshalJSON(struct {
		Topics []topicHeadOut `json:"topics"`
	}{out})), nil, nil
}

type topicGetIn struct {
	TopicId string `json:"topic_id"`
}

func (m *mcpServer) handleTopicGetToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in topicGetIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "topicId", in.TopicId)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	topicId, err := uuid.Parse(in.TopicId)
	if err != nil {
		return createErrorResult("unknown topic %s", in.TopicId), nil, nil
	}
	topic, err := getTopic(ctx, m.pool, userId, topicId)
	if errors.Is(err, errNotFound) {
		return createErrorResult("unknown topic %s", in.TopicId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get topic: %w", err)
	}
	return createTextResult(marshalJSON(struct {
		TopicId   string `json:"topic_id"`
		Name      string `json:"name"`
		Content   string `json:"content"`
		Exhausted bool   `json:"exhausted"`
	}{
		topicId.String(), topic.Name, topic.Content, topic.Exhausted,
	})), nil, nil
}

type topicCreateIn struct {
	Name    string `json:"name"`
	Content string `json:"content"`
}

func (m *mcpServer) handleTopicCreateToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in topicCreateIn,
) (*mcp.CallToolResult, any, error) {
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	topicId, err := createTopic(ctx, m.pool, userId, in.Name, in.Content)
	if err != nil {
		return nil, nil, fmt.Errorf("create topic: %w", err)
	}
	addLog(ctx, "topicId", topicId.String())
	return createTextResult(marshalJSON(struct {
		TopicId string `json:"topic_id"`
	}{topicId.String()})), nil, nil
}

type topicUpdateIn struct {
	TopicId   string `json:"topic_id"`
	Name      string `json:"name"`
	Content   string `json:"content"`
	Exhausted bool   `json:"exhausted"`
}

func (m *mcpServer) handleTopicUpdateToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in topicUpdateIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "topicId", in.TopicId)
	addLog(ctx, "exhausted", in.Exhausted)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	topicId, err := uuid.Parse(in.TopicId)
	if err != nil {
		return createErrorResult("unknown topic %s", in.TopicId), nil, nil
	}
	err = updateTopic(ctx, m.pool, updateTopicOptions{
		UserId:    userId,
		TopicId:   topicId,
		Name:      in.Name,
		Content:   in.Content,
		Exhausted: in.Exhausted,
	})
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

func (m *mcpServer) handleTopicDeleteToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in topicDeleteIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "topicId", in.TopicId)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	topicId, err := uuid.Parse(in.TopicId)
	if err != nil {
		return createErrorResult("unknown topic %s", in.TopicId), nil, nil
	}
	err = deleteTopic(ctx, m.pool, userId, topicId)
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
	Name    string `json:"name"`
}

func (m *mcpServer) handleConceptCreateToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in conceptCreateIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "topicId", in.TopicId)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	topicId, err := uuid.Parse(in.TopicId)
	if err != nil {
		return createErrorResult("unknown topic %s", in.TopicId), nil, nil
	}
	conceptId, err := createConcept(ctx, m.pool, userId, topicId, in.Name)
	if errors.Is(err, errNotFound) {
		return createErrorResult("unknown topic %s", in.TopicId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("create concept: %w", err)
	}
	addLog(ctx, "conceptId", conceptId.String())
	return createTextResult(marshalJSON(struct {
		ConceptId string `json:"concept_id"`
	}{conceptId.String()})), nil, nil
}

type conceptGetIn struct {
	ConceptId string `json:"concept_id"`
}

func (m *mcpServer) handleConceptGetToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in conceptGetIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "conceptId", in.ConceptId)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	conceptId, err := uuid.Parse(in.ConceptId)
	if err != nil {
		return createErrorResult("unknown concept %s", in.ConceptId), nil, nil
	}
	concept, err := getConcept(ctx, m.pool, userId, conceptId)
	if errors.Is(err, errNotFound) {
		return createErrorResult("unknown concept %s", in.ConceptId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get concept: %w", err)
	}
	return createTextResult(marshalJSON(struct {
		ConceptId string `json:"concept_id"`
		TopicId   string `json:"topic_id"`
		Name      string `json:"name"`
	}{
		conceptId.String(), concept.TopicId.String(), concept.Name,
	})), nil, nil
}

type conceptListIn struct {
	TopicId string `json:"topic_id"`
}

type conceptOut struct {
	ConceptId string `json:"concept_id"`
	Name      string `json:"name"`
	Mastered  bool   `json:"mastered"`
}

func (m *mcpServer) handleConceptListToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in conceptListIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "topicId", in.TopicId)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	topicId, err := uuid.Parse(in.TopicId)
	if err != nil {
		return createErrorResult("unknown topic %s", in.TopicId), nil, nil
	}
	concepts, err := listConcepts(ctx, m.pool, userId, topicId)
	if errors.Is(err, errNotFound) {
		return createErrorResult("unknown topic %s", in.TopicId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("list concepts: %w", err)
	}
	out := []conceptOut{}
	for _, c := range concepts {
		out = append(out, conceptOut{c.Id.String(), c.Name, c.Mastered})
	}
	return createTextResult(marshalJSON(struct {
		Concepts []conceptOut `json:"concepts"`
	}{out})), nil, nil
}

type conceptUpdateIn struct {
	ConceptId string `json:"concept_id"`
	Name      string `json:"name"`
}

func (m *mcpServer) handleConceptUpdateToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in conceptUpdateIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "conceptId", in.ConceptId)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	conceptId, err := uuid.Parse(in.ConceptId)
	if err != nil {
		return createErrorResult("unknown concept %s", in.ConceptId), nil, nil
	}
	err = updateConcept(ctx, m.pool, userId, conceptId, in.Name)
	if errors.Is(err, errNotFound) {
		return createErrorResult("unknown concept %s", in.ConceptId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("update concept: %w", err)
	}
	return createTextResult("Updated."), nil, nil
}

type conceptDeleteIn struct {
	ConceptId string `json:"concept_id"`
}

func (m *mcpServer) handleConceptDeleteToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in conceptDeleteIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "conceptId", in.ConceptId)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	conceptId, err := uuid.Parse(in.ConceptId)
	if err != nil {
		return createErrorResult("unknown concept %s", in.ConceptId), nil, nil
	}
	err = deleteConcept(ctx, m.pool, userId, conceptId)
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
	Score     int    `json:"score"`
}

func (m *mcpServer) handleAttemptCreateToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in attemptCreateIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "conceptId", in.ConceptId)
	addLog(ctx, "score", in.Score)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	conceptId, err := uuid.Parse(in.ConceptId)
	if err != nil {
		return createErrorResult("unknown concept %s", in.ConceptId), nil, nil
	}
	attemptId, err := createAttempt(ctx, m.pool, createAttemptOptions{
		UserId:    userId,
		ConceptId: conceptId,
		Question:  in.Question,
		Score:     in.Score,
	}, time.Now())
	if errors.Is(err, errNotFound) {
		return createErrorResult("unknown concept %s", in.ConceptId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("create attempt: %w", err)
	}
	addLog(ctx, "attemptId", attemptId.String())
	return createTextResult(marshalJSON(struct {
		AttemptId string `json:"attempt_id"`
	}{attemptId.String()})), nil, nil
}

type attemptListIn struct {
	ConceptId string `json:"concept_id"`
}

type attemptOut struct {
	AttemptId string `json:"attempt_id"`
	Question  string `json:"question"`
}

func (m *mcpServer) handleAttemptListToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in attemptListIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "conceptId", in.ConceptId)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	conceptId, err := uuid.Parse(in.ConceptId)
	if err != nil {
		return createErrorResult("unknown concept %s", in.ConceptId), nil, nil
	}
	attempts, err := listAttempts(ctx, m.pool, userId, conceptId)
	if errors.Is(err, errNotFound) {
		return createErrorResult("unknown concept %s", in.ConceptId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("list attempts: %w", err)
	}
	out := []attemptOut{}
	for _, a := range attempts {
		out = append(out, attemptOut{a.Id.String(), a.Question})
	}
	return createTextResult(marshalJSON(struct {
		Attempts []attemptOut `json:"attempts"`
	}{out})), nil, nil
}

type attemptUpdateIn struct {
	AttemptId string `json:"attempt_id"`
	Score     int    `json:"score"`
}

func (m *mcpServer) handleAttemptUpdateToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in attemptUpdateIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "attemptId", in.AttemptId)
	addLog(ctx, "score", in.Score)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	attemptId, err := uuid.Parse(in.AttemptId)
	if err != nil {
		return createErrorResult("unknown attempt %s", in.AttemptId), nil, nil
	}
	err = updateAttempt(ctx, m.pool, userId, attemptId, in.Score)
	if errors.Is(err, errNotFound) {
		return createErrorResult("unknown attempt %s", in.AttemptId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("update attempt: %w", err)
	}
	return createTextResult("Updated."), nil, nil
}

type topicRow struct {
	Id        uuid.UUID
	Name      string
	Exhausted bool
}

func selectTopics(
	ctx context.Context, tx pgx.Tx, userId uuid.UUID,
) ([]topicRow, error) {
	return queryStructs[topicRow](ctx, tx, `
		SELECT id, name, exhausted FROM topics WHERE user_id = @user_id
		ORDER BY id
	`, pgx.NamedArgs{"user_id": userId})
}

func listTopics(
	ctx context.Context, pool *pgxpool.Pool, userId uuid.UUID,
) ([]topicRow, error) {
	return withDSQLTransactionResult(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) ([]topicRow, error) {
		return selectTopics(ctx, tx, userId)
	})
}

type getTopicResult struct {
	Name      string
	Content   string
	Exhausted bool
}

func getTopic(
	ctx context.Context, pool *pgxpool.Pool, userId, topicId uuid.UUID,
) (getTopicResult, error) {
	return withDSQLTransactionResult(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) (getTopicResult, error) {
		topic, err := queryExactlyOneStruct[getTopicResult](ctx, tx, `
			SELECT name, content, exhausted FROM topics
			WHERE id = @topic_id AND user_id = @user_id
		`, pgx.NamedArgs{
			"topic_id": topicId,
			"user_id":  userId,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return getTopicResult{}, errNotFound
		}
		return topic, err
	})
}

func createTopic(
	ctx context.Context, pool *pgxpool.Pool,
	userId uuid.UUID, name, content string,
) (uuid.UUID, error) {
	topicId := uuid.New()
	err := executeDSQLWithRetry(ctx, pool, `
		INSERT INTO topics (id, user_id, name, content, exhausted)
		VALUES (@id, @user_id, @name, @content, false)
	`, pgx.NamedArgs{
		"id":      topicId,
		"user_id": userId,
		"name":    name,
		"content": content,
	})
	return topicId, err
}

type updateTopicOptions struct {
	UserId    uuid.UUID
	TopicId   uuid.UUID
	Name      string
	Content   string
	Exhausted bool
}

func updateTopic(
	ctx context.Context, pool *pgxpool.Pool, in updateTopicOptions,
) error {
	return withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		tag, err := tx.Exec(ctx, `
			UPDATE topics
			SET name = @name, content = @content, exhausted = @exhausted
			WHERE id = @topic_id AND user_id = @user_id
		`, pgx.NamedArgs{
			"name":      in.Name,
			"content":   in.Content,
			"exhausted": in.Exhausted,
			"topic_id":  in.TopicId,
			"user_id":   in.UserId,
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
		if err := checkTopicExists(ctx, tx, userId, topicId); err != nil {
			return fmt.Errorf("check topic exists: %w", err)
		}
		concepts, err := queryRows[uuid.UUID](ctx, tx,
			"SELECT id FROM concepts WHERE topic_id = @topic_id",
			pgx.NamedArgs{"topic_id": topicId})
		if err != nil {
			return fmt.Errorf("select concepts: %w", err)
		}
		if err := deleteConcepts(ctx, tx, concepts); err != nil {
			return err
		}
		_, err = tx.Exec(ctx,
			"DELETE FROM topics WHERE id = @topic_id",
			pgx.NamedArgs{"topic_id": topicId})
		return err
	})
}

func checkTopicExists(
	ctx context.Context, tx pgx.Tx, userId, topicId uuid.UUID,
) error {
	_, err := queryExactlyOneRow[int](ctx, tx, `
		SELECT 1 FROM topics WHERE id = @topic_id AND user_id = @user_id
	`, pgx.NamedArgs{
		"topic_id": topicId,
		"user_id":  userId,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	return err
}

func createConcept(
	ctx context.Context, pool *pgxpool.Pool,
	userId, topicId uuid.UUID, name string,
) (uuid.UUID, error) {
	conceptId := uuid.New()
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO concepts (id, topic_id, name)
			SELECT @id, id, @name
			FROM topics
			WHERE id = @topic_id AND user_id = @user_id
		`, pgx.NamedArgs{
			"id":       conceptId,
			"name":     name,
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

type conceptRow struct {
	Id   uuid.UUID
	Name string
}

type listConceptsResult struct {
	Id       uuid.UUID
	Name     string
	Mastered bool
}

func listConcepts(
	ctx context.Context, pool *pgxpool.Pool, userId, topicId uuid.UUID,
) ([]listConceptsResult, error) {
	return withDSQLTransactionResult(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) ([]listConceptsResult, error) {
		if err := checkTopicExists(ctx, tx, userId, topicId); err != nil {
			return nil, fmt.Errorf("check topic exists: %w", err)
		}
		concepts, err := queryStructs[conceptRow](ctx, tx, `
			SELECT id, name FROM concepts WHERE topic_id = @topic_id
			ORDER BY id
		`, pgx.NamedArgs{"topic_id": topicId})
		if err != nil {
			return nil, fmt.Errorf("select concepts: %w", err)
		}
		attempts, err := selectTopicAttempts(ctx, tx, topicId)
		if err != nil {
			return nil, fmt.Errorf("select attempts: %w", err)
		}
		out := []listConceptsResult{}
		for _, c := range concepts {
			out = append(out, listConceptsResult{
				Id:       c.Id,
				Name:     c.Name,
				Mastered: isConceptMastered(attempts, c.Id),
			})
		}
		return out, nil
	})
}

func selectTopicAttempts(
	ctx context.Context, tx pgx.Tx, topicId uuid.UUID,
) ([]quizAttempt, error) {
	return queryStructs[quizAttempt](ctx, tx, `
		SELECT a.concept_id, a.created_at, a.score
		FROM attempts a
		JOIN concepts c ON c.id = a.concept_id
		WHERE c.topic_id = @topic_id
		ORDER BY a.created_at, a.id
	`, pgx.NamedArgs{"topic_id": topicId})
}

type getConceptResult struct {
	TopicId uuid.UUID
	Name    string
}

func getConcept(
	ctx context.Context, pool *pgxpool.Pool, userId, conceptId uuid.UUID,
) (getConceptResult, error) {
	return withDSQLTransactionResult(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) (getConceptResult, error) {
		concept, err := queryExactlyOneStruct[getConceptResult](ctx, tx, `
			SELECT c.topic_id, c.name
			FROM concepts c
			JOIN topics t ON t.id = c.topic_id
			WHERE c.id = @concept_id AND t.user_id = @user_id
		`, pgx.NamedArgs{
			"concept_id": conceptId,
			"user_id":    userId,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return getConceptResult{}, errNotFound
		}
		return concept, err
	})
}

func updateConcept(
	ctx context.Context, pool *pgxpool.Pool,
	userId, conceptId uuid.UUID, name string,
) error {
	return withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		tag, err := tx.Exec(ctx, `
			UPDATE concepts
			SET name = @name
			WHERE id = @concept_id AND topic_id IN (
				SELECT id FROM topics WHERE user_id = @user_id
			)
		`, pgx.NamedArgs{
			"name":       name,
			"concept_id": conceptId,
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

func deleteConcept(
	ctx context.Context, pool *pgxpool.Pool, userId, conceptId uuid.UUID,
) error {
	return withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		if err := checkConceptExists(ctx, tx, userId, conceptId); err != nil {
			return fmt.Errorf("check concept exists: %w", err)
		}
		return deleteConcepts(ctx, tx, []uuid.UUID{conceptId})
	})
}

func deleteConcepts(
	ctx context.Context, tx pgx.Tx, conceptIds []uuid.UUID,
) error {
	if len(conceptIds) == 0 {
		return nil
	}
	args := pgx.NamedArgs{"concept_ids": conceptIds}
	_, err := tx.Exec(ctx,
		"DELETE FROM attempts WHERE concept_id = ANY(@concept_ids)", args)
	if err != nil {
		return fmt.Errorf("delete attempts: %w", err)
	}
	_, err = tx.Exec(ctx,
		"DELETE FROM concepts WHERE id = ANY(@concept_ids)", args)
	if err != nil {
		return fmt.Errorf("delete concepts: %w", err)
	}
	return nil
}

func checkConceptExists(
	ctx context.Context, tx pgx.Tx, userId, conceptId uuid.UUID,
) error {
	_, err := queryExactlyOneRow[int](ctx, tx, `
		SELECT 1
		FROM concepts c
		JOIN topics t ON t.id = c.topic_id
		WHERE c.id = @concept_id AND t.user_id = @user_id
	`, pgx.NamedArgs{
		"concept_id": conceptId,
		"user_id":    userId,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	return err
}

type createAttemptOptions struct {
	UserId    uuid.UUID
	ConceptId uuid.UUID
	Question  string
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
				id, concept_id, created_at, question, score
			)
			SELECT @id, c.id, @created_at, @question, @score
			FROM concepts c
			JOIN topics t ON t.id = c.topic_id
			WHERE c.id = @concept_id AND t.user_id = @user_id
		`, pgx.NamedArgs{
			"id":         attemptId,
			"concept_id": in.ConceptId,
			"user_id":    in.UserId,
			"created_at": now,
			"question":   in.Question,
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

type listAttemptsResult struct {
	Id       uuid.UUID
	Question string
}

func listAttempts(
	ctx context.Context, pool *pgxpool.Pool, userId, conceptId uuid.UUID,
) ([]listAttemptsResult, error) {
	return withDSQLTransactionResult(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) ([]listAttemptsResult, error) {
		err := checkConceptExists(ctx, tx, userId, conceptId)
		if err != nil {
			return nil, fmt.Errorf("check concept exists: %w", err)
		}
		attempts, err := queryStructs[listAttemptsResult](ctx, tx, `
			SELECT id, question FROM attempts
			WHERE concept_id = @concept_id
			ORDER BY created_at, id
		`, pgx.NamedArgs{"concept_id": conceptId})
		if err != nil {
			return nil, fmt.Errorf("select attempts: %w", err)
		}
		return attempts, nil
	})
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

type quizConcept struct {
	Id      uuid.UUID
	TopicId uuid.UUID
}

type quizAttempt struct {
	ConceptId uuid.UUID
	CreatedAt time.Time
	Score     int
}

func selectQuizConcepts(
	ctx context.Context, tx pgx.Tx, userId uuid.UUID,
) ([]quizConcept, error) {
	return queryStructs[quizConcept](ctx, tx, `
		SELECT c.id, c.topic_id
		FROM concepts c
		JOIN topics t ON t.id = c.topic_id
		WHERE t.user_id = @user_id
		ORDER BY c.id
	`, pgx.NamedArgs{"user_id": userId})
}

func selectQuizAttempts(
	ctx context.Context, tx pgx.Tx, userId uuid.UUID,
) ([]quizAttempt, error) {
	return queryStructs[quizAttempt](ctx, tx, `
		SELECT a.concept_id, a.created_at, a.score
		FROM attempts a
		JOIN concepts c ON c.id = a.concept_id
		JOIN topics t ON t.id = c.topic_id
		WHERE t.user_id = @user_id
		ORDER BY a.created_at, a.id
	`, pgx.NamedArgs{"user_id": userId})
}

func getNextDueConcept(
	concepts []quizConcept, attempts []quizAttempt, now time.Time,
) *quizConcept {
	var next *quizConcept
	var nextDueAt time.Time
	for i := range concepts {
		dueAt := getConceptDueAt(attempts, concepts[i].Id)
		if now.Before(dueAt) {
			continue
		}
		if next == nil || dueAt.Before(nextDueAt) {
			next = &concepts[i]
			nextDueAt = dueAt
		}
	}
	return next
}

func getConceptDueAt(
	attempts []quizAttempt, conceptId uuid.UUID,
) time.Time {
	as := selectConceptAttempts(attempts, conceptId)
	if len(as) == 0 {
		return time.Time{}
	}
	last := as[0]
	for _, a := range as[1:] {
		if last.CreatedAt.Before(a.CreatedAt) {
			last = a
		}
	}
	return last.CreatedAt.Add(getReviewInterval(as))
}

func isConceptMastered(attempts []quizAttempt, conceptId uuid.UUID) bool {
	return getPassStreak(selectConceptAttempts(attempts, conceptId)) > 0
}

func selectConceptAttempts(
	attempts []quizAttempt, conceptId uuid.UUID,
) []quizAttempt {
	var as []quizAttempt
	for _, a := range attempts {
		if a.ConceptId == conceptId {
			as = append(as, a)
		}
	}
	return as
}

func getReviewInterval(attempts []quizAttempt) time.Duration {
	i := min(getPassStreak(attempts), len(reviewIntervals)-1)
	return reviewIntervals[i]
}

func getPassStreak(attempts []quizAttempt) int {
	as := slices.Clone(attempts)
	slices.SortFunc(as, func(a, b quizAttempt) int {
		return b.CreatedAt.Compare(a.CreatedAt)
	})
	n := 0
	for _, a := range as {
		if a.Score < passScore {
			break
		}
		n++
	}
	return n
}

func getToolUserId(ctx context.Context) (uuid.UUID, error) {
	c, ok := getCredential(ctx)
	if !ok || c.kind != "access" {
		return uuid.Nil, errors.New("no access token on the request")
	}
	return c.userId, nil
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

func formatInstruction(s string, placeholderValuePairs ...string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "~", "`"))
	return strings.NewReplacer(placeholderValuePairs...).Replace(s)
}
