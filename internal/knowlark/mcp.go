package knowlark

import (
	"context"
	"encoding/json"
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

type reviewStep struct {
	Attempts int
	Time     time.Duration
}

var reviewSteps = []reviewStep{
	{Attempts: 3},
	{Attempts: 3},
	{Attempts: 3},
	{Time: 24 * time.Hour},
	{Time: 6 * 24 * time.Hour},
	{Time: 15 * 24 * time.Hour},
	{Time: 37 * 24 * time.Hour},
	{Time: 92 * 24 * time.Hour},
}

var (
	uuidLength              = 36
	maxTopicNameLength      = 200
	maxTopicContentLength   = 10000
	maxConceptNameLength    = 500
	maxIntegratedConceptIds = 10
	maxQuestionLength       = 2000
	maxAnswerLength         = 5000
	maxIssueContentLength   = 5000
)

const maxToolErrorLength = 200

const maxLogFieldLength = 100

const initializeInstructions = `
Knowlark is an MCP server that lets people use spaced repetition and mastery
learning to study efficiently.

You can add learning material to Knowlark or ask quiz questions.

# Key concepts

- Topic: Learning material. A topic is exhausted when its content holds no idea
  that a concept does not already cover.
- Concept: One thing the user learns, derived from a topic. A concept is due
  when it's ready for use in a quiz. A concept is passing if the most recent
  attempt is correct. Either atomic or integrative.
- Atomic concept: The smallest piece of knowledge that is worth learning on its
  own.
- Integrative concept: Relates passing concepts.
- Attempt: The user's attempt at answering a question you asked.

# How to quiz the user

- Call ~start_quiz~. Follow the instructions.
- After the user answers, tell the user if they were correct, and explain what
  they got wrong.
- Create an attempt.
- If the user disputes the mark and they are wrong, push back. If they are
  right, or if they persist for another turn, call ~update_attempt~.
- Ask the user if they would like another quiz question. If they do, call
  ~start_quiz~ again.

Mark only what the question asked. Never mark an answer incorrect for facts the
question did not require. If the answer misses a key detail, mark it incorrect.

If the user does not like a concept, call ~update_concept~ with ~rejected~ set
to true. Then call ~start_quiz~ again. The concept will never come up again in a
quiz.

# Topics

When the user wants to add learning material to Knowlark, use ~list_topics~,
~get_topic~, ~create_topic~, and ~update_topic~.

# Reporting

After you update data in Knowlark, tell the user what you did in one short
line.

# Issues

Call ~create_issue~ whenever something goes wrong, whatever the cause. Include
the user's exact words if the user said something.
`

const startQuizDueConceptInstruction = `
The concept ~$concept~ is due. Call ~get_topic($get_topic_args)~ and
~list_attempts($list_attempts_args)~. Ask the user a question that tests the
concept from a different angle than the questions you already asked.

# Question Guidelines

Never ask a double-barreled question.

Bad: "How does the filter work, and where does it run?"

Good: "How does the filter work?"
`

const startQuizNewConceptInstruction = `
Nothing is due. Call ~get_topic($topic_args)~ and
~list_concepts($topic_args)~.

If you can think of a new integrative concept that satisfies the guidelines,
ask the user a question about the concept. After the user answers, call
~create_concept~. Set ~integrated_concept_ids~ to the integrated passing
concepts.

Otherwise, if you can think of a new atomic concept that satisfies the
guidelines, ask the user a question about the concept. After the user answers,
call ~create_concept~. Set ~integrated_concept_ids~ to an empty list.

Otherwise, call ~update_topic~ for the topic with the exhausted flag set, call
~start_quiz~ again, and stop here.

# Concept Guidelines

A concept must:

- Be part of the topic content.
- Not be covered by an existing concept for the topic.
- Be something the user wants to learn.

The user likely does not want to learn meta information about a topic.

Bad: "The article has three sections."

Good: "A hash join builds a hash table on the smaller input."

# Question Guidelines

Never ask a double-barreled question.

Bad: "How does the filter work, and where does it run?"

Good: "How does the filter work?"
`

const startQuizRestingInstruction = `
Nothing is due and every topic is exhausted. Tell the user to take a break or
add new learning material.
`

const startQuizNoTopicsInstruction = `
The user has no learning material. Ask the user to add some.
`

const createAttemptPreviousAnswerInstruction = `
Tell the user that they answered %q the last time you asked about this
concept.
`

const createAttemptSoonInstruction = `
Tell the user that you will ask about this concept again soon.
`

const createAttemptNextReviewInstruction = `
Tell the user that you will ask about this concept again in %s.
`

const createIssueInstruction = "Tell the user that you reported the " +
	"problem to the author of Knowlark."

func mcpHandler(pool *pgxpool.Pool, clk clock) http.Handler {
	server := newMCPServer(pool, clk, maxToolErrorLength)
	return mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true},
	)
}

type mcpServer struct {
	pool  *pgxpool.Pool
	clock clock
}

func newMCPServer(
	pool *pgxpool.Pool, clk clock, maxErrorLength int,
) *mcp.Server {
	m := &mcpServer{pool: pool, clock: clk}
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "knowlark",
		Title:   "Knowlark",
		Version: "0.1.0",
	}, &mcp.ServerOptions{
		Instructions: formatInstruction(initializeInstructions, nil),
	})

	server.AddReceivingMiddleware(
		withLogMethodMiddleware(),
		withShortToolErrorMiddleware(maxErrorLength))

	mcp.AddTool(server, &mcp.Tool{
		Name:        "start_quiz",
		InputSchema: &jsonschema.Schema{Type: "object"},
	}, m.handleStartQuizToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "list_topics",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"deleted": {Type: "boolean"},
			},
		},
	}, m.handleListTopicsToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "get_topic",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id": {Type: "string", MaxLength: &uuidLength},
			},
			Required: []string{"topic_id"},
		},
	}, m.handleGetTopicToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "create_topic",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"name": {
					Type:      "string",
					MaxLength: &maxTopicNameLength,
				},
				"content": {
					Type:      "string",
					MaxLength: &maxTopicContentLength,
				},
			},
			Required: []string{"name", "content"},
		},
	}, m.handleCreateTopicToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "update_topic",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id": {Type: "string", MaxLength: &uuidLength},
				"name": {
					Type:      "string",
					MaxLength: &maxTopicNameLength,
				},
				"content": {
					Type:      "string",
					MaxLength: &maxTopicContentLength,
				},
				"exhausted": {Type: "boolean"},
				"deleted":   {Type: "boolean"},
			},
			Required: []string{"topic_id"},
		},
	}, m.handleUpdateTopicToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "create_concept",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id": {Type: "string", MaxLength: &uuidLength},
				"name": {
					Type:      "string",
					MaxLength: &maxConceptNameLength,
				},
				"integrated_concept_ids": {
					Type: "array",
					Items: &jsonschema.Schema{
						Type:      "string",
						MaxLength: &uuidLength,
					},
					MaxItems: &maxIntegratedConceptIds,
				},
				"attempt": {
					Type: "object",
					Properties: map[string]*jsonschema.Schema{
						"question": {
							Type:      "string",
							MaxLength: &maxQuestionLength,
						},
						"answer": {
							Type:      "string",
							MaxLength: &maxAnswerLength,
						},
						"correct": {Type: "boolean"},
					},
					Required: []string{"question", "answer", "correct"},
				},
			},
			Required: []string{
				"topic_id", "name", "integrated_concept_ids", "attempt",
			},
		},
	}, m.handleCreateConceptToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "list_concepts",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id": {Type: "string", MaxLength: &uuidLength},
			},
			Required: []string{"topic_id"},
		},
	}, m.handleListConceptsToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "update_concept",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"concept_id": {Type: "string", MaxLength: &uuidLength},
				"rejected":   {Type: "boolean"},
			},
			Required: []string{"concept_id"},
		},
	}, m.handleUpdateConceptToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "delete_concept",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"concept_id": {Type: "string", MaxLength: &uuidLength},
			},
			Required: []string{"concept_id"},
		},
	}, m.handleDeleteConceptToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "create_attempt",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"concept_id": {Type: "string", MaxLength: &uuidLength},
				"question": {
					Type:      "string",
					MaxLength: &maxQuestionLength,
				},
				"answer": {
					Type:      "string",
					MaxLength: &maxAnswerLength,
				},
				"correct": {Type: "boolean"},
			},
			Required: []string{
				"concept_id", "question", "answer", "correct",
			},
		},
	}, m.handleCreateAttemptToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "list_attempts",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"concept_id": {Type: "string", MaxLength: &uuidLength},
			},
			Required: []string{"concept_id"},
		},
	}, m.handleListAttemptsToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "update_attempt",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"attempt_id": {Type: "string", MaxLength: &uuidLength},
				"correct":    {Type: "boolean"},
			},
			Required: []string{"attempt_id", "correct"},
		},
	}, m.handleUpdateAttemptToolCall)

	mcp.AddTool(server, &mcp.Tool{
		Name: "create_issue",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"content": {
					Type:      "string",
					MaxLength: &maxIssueContentLength,
				},
			},
			Required: []string{"content"},
		},
	}, m.handleCreateIssueToolCall)

	return server
}

func withLogMethodMiddleware() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(
			ctx context.Context, method string, req mcp.Request,
		) (mcp.Result, error) {
			addLog(ctx, "mcp_method", method)
			if p, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok {
				addLog(ctx, "mcp_tool", p.Name)
			}
			addClientLog(ctx, req)
			res, err := next(ctx, method, req)
			ctr, isCall := res.(*mcp.CallToolResult)
			if err != nil {
				addLog(ctx, "error", err.Error())
			} else if isCall && ctr.IsError {
				addLog(ctx, "error", getFirstTextResult(ctr))
			}
			return res, err
		}
	}
}

func addClientLog(ctx context.Context, req mcp.Request) {
	info, version := readClientInfo(req)
	if version != "" {
		addLog(ctx, "mcp_protocol_version",
			shortenText(version, maxLogFieldLength))
	}
	if info != nil {
		addLog(ctx, "mcp_client_name",
			shortenText(info.Name, maxLogFieldLength))
		addLog(ctx, "mcp_client_version",
			shortenText(info.Version, maxLogFieldLength))
	}
}

type clientRequest interface {
	ClientInfo() *mcp.Implementation
	ProtocolVersion() string
}

func readClientInfo(req mcp.Request) (*mcp.Implementation, string) {
	if p, ok := req.GetParams().(*mcp.InitializeParams); ok {
		return p.ClientInfo, p.ProtocolVersion
	}
	if r, ok := req.(clientRequest); ok {
		return r.ClientInfo(), r.ProtocolVersion()
	}
	return nil, ""
}

func getFirstTextResult(res *mcp.CallToolResult) string {
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			return t.Text
		}
	}
	return "empty error"
}

func withShortToolErrorMiddleware(maxLength int) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(
			ctx context.Context, method string, req mcp.Request,
		) (mcp.Result, error) {
			res, err := next(ctx, method, req)
			ctr, isCall := res.(*mcp.CallToolResult)
			if !isCall || !ctr.IsError {
				return res, err
			}
			for _, c := range ctr.Content {
				if t, ok := c.(*mcp.TextContent); ok {
					t.Text = shortenText(t.Text, maxLength)
				}
			}
			return res, err
		}
	}
}

func shortenText(text string, maxLength int) string {
	runes := []rune(text)
	if len(runes) <= maxLength {
		return text
	}
	return string(runes[:maxLength]) + "..."
}

type startQuizIn struct{}

func (m *mcpServer) handleStartQuizToolCall(
	ctx context.Context, req *mcp.CallToolRequest, _ startQuizIn,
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
		state.Topics, err = selectTopics(ctx, tx, userId, false)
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
	next := getNextDueConcept(state.Concepts, state.Attempts, m.clock.Now())
	if next != nil {
		addLog(ctx, "quiz_instructions", "due_concept")
		addLog(ctx, "topic_id", next.TopicId.String())
		addLog(ctx, "concept_id", next.Id.String())
		return createTextResult(formatInstruction(startQuizDueConceptInstruction,
			map[string]any{
				"$concept": map[string]any{
					"id":   next.Id,
					"name": next.Name,
				},
				"$get_topic_args": map[string]any{
					"topic_id": next.TopicId,
				},
				"$list_attempts_args": map[string]any{
					"concept_id": next.Id,
				},
			})), nil, nil
	}
	if len(state.Topics) == 0 {
		addLog(ctx, "quiz_instructions", "no_topics")
		return createTextResult(
			formatInstruction(startQuizNoTopicsInstruction, nil)), nil, nil
	}
	for _, t := range state.Topics {
		if !t.Exhausted {
			addLog(ctx, "quiz_instructions", "new_concept")
			addLog(ctx, "topic_id", t.Id.String())
			return createTextResult(formatInstruction(
				startQuizNewConceptInstruction, map[string]any{
					"$topic_args": map[string]any{"topic_id": t.Id},
				},
			)), nil, nil
		}
	}
	addLog(ctx, "quiz_instructions", "resting")
	return createTextResult(
		formatInstruction(startQuizRestingInstruction, nil)), nil, nil
}

type listTopicsIn struct {
	Deleted *bool `json:"deleted,omitempty"`
}

type listTopicsOutTopic struct {
	TopicId   string `json:"topic_id"`
	CreatedAt string `json:"created_at"`
	Name      string `json:"name"`
}

type listTopicsOut struct {
	Topics []listTopicsOutTopic `json:"topics"`
}

func (m *mcpServer) handleListTopicsToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in listTopicsIn,
) (*mcp.CallToolResult, any, error) {
	deleted := in.Deleted != nil && *in.Deleted
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	topics, err := listTopics(ctx, m.pool, userId, deleted)
	if err != nil {
		return nil, nil, fmt.Errorf("list topics: %w", err)
	}
	out := []listTopicsOutTopic{}
	for _, t := range topics {
		out = append(out, listTopicsOutTopic{
			TopicId:   t.Id.String(),
			CreatedAt: formatTime(t.CreatedAt),
			Name:      t.Name,
		})
	}
	return createTextResult(
		marshalJSON(listTopicsOut{Topics: out}),
	), nil, nil
}

type getTopicIn struct {
	TopicId string `json:"topic_id"`
}

type getTopicOut struct {
	TopicId   string `json:"topic_id"`
	CreatedAt string `json:"created_at"`
	Name      string `json:"name"`
	Content   string `json:"content"`
	Exhausted bool   `json:"exhausted"`
	Deleted   bool   `json:"deleted"`
}

func (m *mcpServer) handleGetTopicToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in getTopicIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "topic_id", in.TopicId)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	topicId, err := uuid.Parse(in.TopicId)
	if err != nil {
		return nil, nil, fmt.Errorf("parse topic id: %w", err)
	}
	topic, err := getTopic(ctx, m.pool, userId, topicId)
	if err != nil {
		return nil, nil, fmt.Errorf("get topic: %w", err)
	}
	return createTextResult(marshalJSON(getTopicOut{
		TopicId:   topicId.String(),
		CreatedAt: formatTime(topic.CreatedAt),
		Name:      topic.Name,
		Content:   topic.Content,
		Exhausted: topic.Exhausted,
		Deleted:   topic.Deleted,
	})), nil, nil
}

type createTopicIn struct {
	Name    string `json:"name"`
	Content string `json:"content"`
}

type createTopicOut struct {
	TopicId   string `json:"topic_id"`
	CreatedAt string `json:"created_at"`
}

func (m *mcpServer) handleCreateTopicToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in createTopicIn,
) (*mcp.CallToolResult, any, error) {
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	createdAt := m.clock.Now()
	topicId, err := createTopic(ctx, m.pool, createTopicOptions{
		UserId:    userId,
		Name:      in.Name,
		Content:   in.Content,
		CreatedAt: createdAt,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("create topic: %w", err)
	}
	addLog(ctx, "topic_id", topicId.String())
	return createTextResult(
		"Created topic.",
		marshalJSON(createTopicOut{
			TopicId:   topicId.String(),
			CreatedAt: formatTime(createdAt),
		}),
	), nil, nil
}

type updateTopicIn struct {
	TopicId   string  `json:"topic_id"`
	Name      *string `json:"name,omitempty"`
	Content   *string `json:"content,omitempty"`
	Exhausted *bool   `json:"exhausted,omitempty"`
	Deleted   *bool   `json:"deleted,omitempty"`
}

func (m *mcpServer) handleUpdateTopicToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in updateTopicIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "topic_id", in.TopicId)
	if in.Exhausted != nil {
		addLog(ctx, "exhausted", *in.Exhausted)
	}
	if in.Deleted != nil {
		addLog(ctx, "deleted", *in.Deleted)
	}
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	topicId, err := uuid.Parse(in.TopicId)
	if err != nil {
		return nil, nil, fmt.Errorf("parse topic id: %w", err)
	}
	err = updateTopic(ctx, m.pool, updateTopicOptions{
		UserId:    userId,
		TopicId:   topicId,
		Name:      in.Name,
		Content:   in.Content,
		Exhausted: in.Exhausted,
		Deleted:   in.Deleted,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("update topic: %w", err)
	}
	return createTextResult("Updated topic."), nil, nil
}

type createConceptInAttempt struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Correct  bool   `json:"correct"`
}

type createConceptIn struct {
	TopicId              string                 `json:"topic_id"`
	Name                 string                 `json:"name"`
	IntegratedConceptIds []string               `json:"integrated_concept_ids"`
	Attempt              createConceptInAttempt `json:"attempt"`
}

type createConceptOut struct {
	ConceptId string `json:"concept_id"`
	AttemptId string `json:"attempt_id"`
	CreatedAt string `json:"created_at"`
}

func (m *mcpServer) handleCreateConceptToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in createConceptIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "topic_id", in.TopicId)
	// integrated_concept_ids looks redundant but we use it for analytics.
	addLog(ctx, "integrated_concept_ids", in.IntegratedConceptIds)
	addLog(ctx, "correct", in.Attempt.Correct)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	topicId, err := uuid.Parse(in.TopicId)
	if err != nil {
		return nil, nil, fmt.Errorf("parse topic id: %w", err)
	}
	for _, id := range in.IntegratedConceptIds {
		if _, err := uuid.Parse(id); err != nil {
			return nil, nil, fmt.Errorf(
				"parse integrated concept id: %w", err,
			)
		}
	}
	createdAt := m.clock.Now()
	concept, err := createConcept(ctx, m.pool, createConceptOptions{
		UserId:    userId,
		TopicId:   topicId,
		Name:      in.Name,
		Question:  in.Attempt.Question,
		Answer:    in.Attempt.Answer,
		Correct:   in.Attempt.Correct,
		CreatedAt: createdAt,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("create concept: %w", err)
	}
	addLog(ctx, "concept_id", concept.ConceptId.String())
	addLog(ctx, "attempt_id", concept.AttemptId.String())
	return createTextResult(
		marshalJSON(createConceptOut{
			ConceptId: concept.ConceptId.String(),
			AttemptId: concept.AttemptId.String(),
			CreatedAt: formatTime(createdAt),
		}),
		formatInstruction(createAttemptSoonInstruction, nil),
	), nil, nil
}

type listConceptsIn struct {
	TopicId string `json:"topic_id"`
}

type conceptOut struct {
	ConceptId string `json:"concept_id"`
	CreatedAt string `json:"created_at"`
	Name      string `json:"name"`
	Passing   bool   `json:"passing"`
	Rejected  bool   `json:"rejected"`
}

type listConceptsOut struct {
	Concepts []conceptOut `json:"concepts"`
}

func (m *mcpServer) handleListConceptsToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in listConceptsIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "topic_id", in.TopicId)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	topicId, err := uuid.Parse(in.TopicId)
	if err != nil {
		return nil, nil, fmt.Errorf("parse topic id: %w", err)
	}
	concepts, err := listConcepts(ctx, m.pool, userId, topicId)
	if err != nil {
		return nil, nil, fmt.Errorf("list concepts: %w", err)
	}
	out := []conceptOut{}
	for _, c := range concepts {
		out = append(out, conceptOut{
			ConceptId: c.Id.String(),
			CreatedAt: formatTime(c.CreatedAt),
			Name:      c.Name,
			Passing:   c.Passing,
			Rejected:  c.Rejected,
		})
	}
	return createTextResult(
		marshalJSON(listConceptsOut{Concepts: out}),
	), nil, nil
}

type updateConceptIn struct {
	ConceptId string `json:"concept_id"`
	Rejected  *bool  `json:"rejected,omitempty"`
}

func (m *mcpServer) handleUpdateConceptToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in updateConceptIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "concept_id", in.ConceptId)
	if in.Rejected != nil {
		addLog(ctx, "rejected", *in.Rejected)
	}
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	conceptId, err := uuid.Parse(in.ConceptId)
	if err != nil {
		return nil, nil, fmt.Errorf("parse concept id: %w", err)
	}
	err = updateConcept(ctx, m.pool, updateConceptOptions{
		UserId:    userId,
		ConceptId: conceptId,
		Rejected:  in.Rejected,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("update concept: %w", err)
	}
	return createTextResult("Updated concept."), nil, nil
}

type deleteConceptIn struct {
	ConceptId string `json:"concept_id"`
}

func (m *mcpServer) handleDeleteConceptToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in deleteConceptIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "concept_id", in.ConceptId)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	conceptId, err := uuid.Parse(in.ConceptId)
	if err != nil {
		return nil, nil, fmt.Errorf("parse concept id: %w", err)
	}
	err = deleteConcept(ctx, m.pool, userId, conceptId)
	if err != nil {
		return nil, nil, fmt.Errorf("delete concept: %w", err)
	}
	return createTextResult("Deleted."), nil, nil
}

type createAttemptIn struct {
	ConceptId string `json:"concept_id"`
	Question  string `json:"question"`
	Answer    string `json:"answer"`
	Correct   bool   `json:"correct"`
}

type createAttemptOut struct {
	AttemptId string `json:"attempt_id"`
	CreatedAt string `json:"created_at"`
}

func (m *mcpServer) handleCreateAttemptToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in createAttemptIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "concept_id", in.ConceptId)
	addLog(ctx, "correct", in.Correct)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	conceptId, err := uuid.Parse(in.ConceptId)
	if err != nil {
		return nil, nil, fmt.Errorf("parse concept id: %w", err)
	}
	createdAt := m.clock.Now()
	attempt, err := createAttempt(ctx, m.pool, createAttemptOptions{
		UserId:    userId,
		ConceptId: conceptId,
		Question:  in.Question,
		Answer:    in.Answer,
		Correct:   in.Correct,
		CreatedAt: createdAt,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("create attempt: %w", err)
	}
	addLog(ctx, "attempt_id", attempt.AttemptId.String())
	// If the model attempts a due concept then the model did not follow
	// instructions. We'll allow it so we don't break the user's experience but
	// we'll log the issue.
	addLog(ctx, "concept_due", attempt.Due)
	texts := []string{marshalJSON(createAttemptOut{
		AttemptId: attempt.AttemptId.String(),
		CreatedAt: formatTime(createdAt),
	})}
	if attempt.PreviousAnswer != nil {
		texts = append(texts, fmt.Sprintf(
			formatInstruction(createAttemptPreviousAnswerInstruction, nil),
			*attempt.PreviousAnswer))
	}
	if attempt.NextStep.Time > 0 {
		texts = append(texts, fmt.Sprintf(
			formatInstruction(createAttemptNextReviewInstruction, nil),
			formatReviewGap(attempt.NextStep.Time)))
	} else {
		texts = append(texts,
			formatInstruction(createAttemptSoonInstruction, nil))
	}
	return createTextResult(texts...), nil, nil
}

type listAttemptsIn struct {
	ConceptId string `json:"concept_id"`
}

type attemptOut struct {
	AttemptId string `json:"attempt_id"`
	CreatedAt string `json:"created_at"`
	Question  string `json:"question"`
	Answer    string `json:"answer"`
	Correct   bool   `json:"correct"`
}

type listAttemptsOut struct {
	Attempts []attemptOut `json:"attempts"`
}

func (m *mcpServer) handleListAttemptsToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in listAttemptsIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "concept_id", in.ConceptId)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	conceptId, err := uuid.Parse(in.ConceptId)
	if err != nil {
		return nil, nil, fmt.Errorf("parse concept id: %w", err)
	}
	attempts, err := listAttempts(ctx, m.pool, userId, conceptId)
	if err != nil {
		return nil, nil, fmt.Errorf("list attempts: %w", err)
	}
	out := []attemptOut{}
	for _, a := range attempts {
		out = append(out, attemptOut{
			AttemptId: a.Id.String(),
			CreatedAt: formatTime(a.CreatedAt),
			Question:  a.Question,
			Answer:    a.Answer,
			Correct:   a.Correct,
		})
	}
	return createTextResult(
		marshalJSON(listAttemptsOut{Attempts: out}),
	), nil, nil
}

type updateAttemptIn struct {
	AttemptId string `json:"attempt_id"`
	Correct   bool   `json:"correct"`
}

func (m *mcpServer) handleUpdateAttemptToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in updateAttemptIn,
) (*mcp.CallToolResult, any, error) {
	addLog(ctx, "attempt_id", in.AttemptId)
	addLog(ctx, "correct", in.Correct)
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	attemptId, err := uuid.Parse(in.AttemptId)
	if err != nil {
		return nil, nil, fmt.Errorf("parse attempt id: %w", err)
	}
	err = updateAttempt(ctx, m.pool, updateAttemptOptions{
		UserId:    userId,
		AttemptId: attemptId,
		Correct:   in.Correct,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("update attempt: %w", err)
	}
	return createTextResult("Updated."), nil, nil
}

type createIssueIn struct {
	Content string `json:"content"`
}

func (m *mcpServer) handleCreateIssueToolCall(
	ctx context.Context, req *mcp.CallToolRequest, in createIssueIn,
) (*mcp.CallToolResult, any, error) {
	userId, err := getToolUserId(ctx)
	if err != nil {
		return nil, nil, err
	}
	issueId, err := createIssue(ctx, m.pool, createIssueOptions{
		UserId:    userId,
		Content:   in.Content,
		CreatedAt: m.clock.Now(),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("create issue: %w", err)
	}
	addLog(ctx, "issue_id", issueId.String())
	return createTextResult(createIssueInstruction), nil, nil
}

type topicRow struct {
	Id        uuid.UUID
	CreatedAt time.Time
	Name      string
	Exhausted bool
}

func selectTopics(
	ctx context.Context, tx pgx.Tx, userId uuid.UUID, deleted bool,
) ([]topicRow, error) {
	return queryStructs[topicRow](ctx, tx, `
		SELECT id, created_at, name, exhausted FROM topics
		WHERE user_id = @user_id AND coalesce(deleted, false) = @deleted
		ORDER BY id
	`, pgx.NamedArgs{"user_id": userId, "deleted": deleted})
}

func listTopics(
	ctx context.Context, pool *pgxpool.Pool, userId uuid.UUID, deleted bool,
) ([]topicRow, error) {
	return withDSQLTransactionResult(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) ([]topicRow, error) {
		return selectTopics(ctx, tx, userId, deleted)
	})
}

type getTopicResult struct {
	CreatedAt time.Time
	Name      string
	Content   string
	Exhausted bool
	Deleted   bool
}

func getTopic(
	ctx context.Context, pool *pgxpool.Pool, userId, topicId uuid.UUID,
) (getTopicResult, error) {
	return withDSQLTransactionResult(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) (getTopicResult, error) {
		topic, err := queryExactlyOneStruct[getTopicResult](ctx, tx, `
			SELECT
				created_at, name, content, exhausted,
				coalesce(deleted, false) AS deleted
			FROM topics
			WHERE id = @topic_id AND user_id = @user_id
		`, pgx.NamedArgs{
			"topic_id": topicId,
			"user_id":  userId,
		})
		return topic, err
	})
}

type createTopicOptions struct {
	UserId    uuid.UUID
	Name      string
	Content   string
	CreatedAt time.Time
}

func createTopic(
	ctx context.Context, pool *pgxpool.Pool, opts createTopicOptions,
) (uuid.UUID, error) {
	topicId := uuid.New()
	err := executeDSQLWithRetry(ctx, pool, `
		INSERT INTO topics (
			id, user_id, created_at, name, content, exhausted, deleted
		)
		VALUES (@id, @user_id, @created_at, @name, @content, false, false)
	`, pgx.NamedArgs{
		"id":         topicId,
		"user_id":    opts.UserId,
		"created_at": opts.CreatedAt,
		"name":       opts.Name,
		"content":    opts.Content,
	})
	return topicId, err
}

type updateTopicOptions struct {
	UserId    uuid.UUID
	TopicId   uuid.UUID
	Name      *string
	Content   *string
	Exhausted *bool
	Deleted   *bool
}

func updateTopic(
	ctx context.Context, pool *pgxpool.Pool, opts updateTopicOptions,
) error {
	return withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		tag, err := tx.Exec(ctx, `
			UPDATE topics
			SET
				name = coalesce(@name, name),
				content = coalesce(@content, content),
				exhausted = coalesce(@exhausted, exhausted)
					AND coalesce(@content, content) = content,
				deleted = coalesce(@deleted, deleted, false)
			WHERE id = @topic_id AND user_id = @user_id
		`, pgx.NamedArgs{
			"name":      opts.Name,
			"content":   opts.Content,
			"exhausted": opts.Exhausted,
			"deleted":   opts.Deleted,
			"topic_id":  opts.TopicId,
			"user_id":   opts.UserId,
		})
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errors.New("unknown topic")
		}
		return nil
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
	return err
}

type createConceptOptions struct {
	UserId    uuid.UUID
	TopicId   uuid.UUID
	Name      string
	Question  string
	Answer    string
	Correct   bool
	CreatedAt time.Time
}

type createConceptResult struct {
	ConceptId uuid.UUID
	AttemptId uuid.UUID
}

func createConcept(
	ctx context.Context, pool *pgxpool.Pool, opts createConceptOptions,
) (createConceptResult, error) {
	res := createConceptResult{
		ConceptId: uuid.New(),
		AttemptId: uuid.New(),
	}
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO concepts (id, topic_id, created_at, name)
			SELECT @id, id, @created_at, @name
			FROM topics
			WHERE id = @topic_id AND user_id = @user_id
		`, pgx.NamedArgs{
			"id":         res.ConceptId,
			"created_at": opts.CreatedAt,
			"name":       opts.Name,
			"topic_id":   opts.TopicId,
			"user_id":    opts.UserId,
		})
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errors.New("unknown topic")
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO attempts (
				id, concept_id, created_at, question, answer, correct
			)
			VALUES (
				@id, @concept_id, @created_at, @question, @answer, @correct
			)
		`, pgx.NamedArgs{
			"id":         res.AttemptId,
			"concept_id": res.ConceptId,
			"created_at": opts.CreatedAt,
			"question":   opts.Question,
			"answer":     opts.Answer,
			"correct":    opts.Correct,
		})
		return err
	})
	return res, err
}

type conceptRow struct {
	Id        uuid.UUID
	CreatedAt time.Time
	Name      string
	Rejected  bool
}

type listConceptsResult struct {
	Id        uuid.UUID
	CreatedAt time.Time
	Name      string
	Passing   bool
	Rejected  bool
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
			SELECT
				id, created_at, name,
				coalesce(rejected, false) AS rejected
			FROM concepts
			WHERE topic_id = @topic_id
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
				Id:        c.Id,
				CreatedAt: c.CreatedAt,
				Name:      c.Name,
				Passing:   isConceptPassing(attempts, c.Id),
				Rejected:  c.Rejected,
			})
		}
		return out, nil
	})
}

func selectTopicAttempts(
	ctx context.Context, tx pgx.Tx, topicId uuid.UUID,
) ([]quizAttempt, error) {
	return queryStructs[quizAttempt](ctx, tx, `
		SELECT a.concept_id, a.created_at, a.correct
		FROM attempts a
		JOIN concepts c ON c.id = a.concept_id
		WHERE c.topic_id = @topic_id
		ORDER BY a.created_at, a.id
	`, pgx.NamedArgs{"topic_id": topicId})
}

type updateConceptOptions struct {
	UserId    uuid.UUID
	ConceptId uuid.UUID
	Rejected  *bool
}

func updateConcept(
	ctx context.Context, pool *pgxpool.Pool, opts updateConceptOptions,
) error {
	return withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		err := checkConceptExists(ctx, tx, opts.UserId, opts.ConceptId)
		if err != nil {
			return fmt.Errorf("check concept exists: %w", err)
		}
		_, err = tx.Exec(ctx, `
			UPDATE concepts
			SET rejected = coalesce(@rejected, rejected, false)
			WHERE id = @concept_id
		`, pgx.NamedArgs{
			"rejected":   opts.Rejected,
			"concept_id": opts.ConceptId,
		})
		return err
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
	return err
}

type createAttemptOptions struct {
	UserId    uuid.UUID
	ConceptId uuid.UUID
	Question  string
	Answer    string
	Correct   bool
	CreatedAt time.Time
}

type createAttemptResult struct {
	AttemptId      uuid.UUID
	PreviousAnswer *string
	NextStep       reviewStep
	Due            bool
}

func createAttempt(
	ctx context.Context, pool *pgxpool.Pool, opts createAttemptOptions,
) (createAttemptResult, error) {
	res := createAttemptResult{AttemptId: uuid.New()}
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		res.PreviousAnswer = nil
		attempts, err := selectQuizAttempts(ctx, tx, opts.UserId)
		if err != nil {
			return fmt.Errorf("select attempts: %w", err)
		}
		concepts, err := selectQuizConcepts(ctx, tx, opts.UserId)
		if err != nil {
			return fmt.Errorf("select concepts: %w", err)
		}
		res.Due = isConceptDue(isConceptDueOptions{
			Attempts: attempts,
			Concept:  selectConcept(concepts, opts.ConceptId),
			Now:      opts.CreatedAt,
		})
		previous, err := selectLastAttempt(ctx, tx, opts.ConceptId)
		if err != nil {
			return fmt.Errorf("select last attempt: %w", err)
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO attempts (
				id, concept_id, created_at, question, answer, correct
			)
			SELECT @id, c.id, @created_at, @question, @answer, @correct
			FROM concepts c
			JOIN topics t ON t.id = c.topic_id
			WHERE c.id = @concept_id AND t.user_id = @user_id
		`, pgx.NamedArgs{
			"id":         res.AttemptId,
			"concept_id": opts.ConceptId,
			"user_id":    opts.UserId,
			"created_at": opts.CreatedAt,
			"question":   opts.Question,
			"answer":     opts.Answer,
			"correct":    opts.Correct,
		})
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errors.New("unknown concept")
		}
		if opts.Correct && previous != nil && !previous.Correct {
			res.PreviousAnswer = &previous.Answer
		}
		as := append(selectConceptAttempts(attempts, opts.ConceptId),
			quizAttempt{
				ConceptId: opts.ConceptId,
				CreatedAt: opts.CreatedAt,
				Correct:   opts.Correct,
			})
		res.NextStep = getReviewStep(as)
		return nil
	})
	return res, err
}

type selectLastAttemptResult struct {
	Answer  string
	Correct bool
}

func selectLastAttempt(
	ctx context.Context, tx pgx.Tx, conceptId uuid.UUID,
) (*selectLastAttemptResult, error) {
	rows, err := queryStructs[selectLastAttemptResult](ctx, tx, `
		SELECT coalesce(answer, '') AS answer, correct FROM attempts
		WHERE concept_id = @concept_id
		ORDER BY created_at DESC, id DESC
		LIMIT 1
	`, pgx.NamedArgs{"concept_id": conceptId})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

type listAttemptsResult struct {
	Id        uuid.UUID
	CreatedAt time.Time
	Question  string
	Answer    string
	Correct   bool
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
			SELECT
				id, created_at, question, coalesce(answer, '') AS answer,
				correct
			FROM attempts
			WHERE concept_id = @concept_id
			ORDER BY created_at, id
		`, pgx.NamedArgs{"concept_id": conceptId})
		if err != nil {
			return nil, fmt.Errorf("select attempts: %w", err)
		}
		return attempts, nil
	})
}

type updateAttemptOptions struct {
	UserId    uuid.UUID
	AttemptId uuid.UUID
	Correct   bool
}

func updateAttempt(
	ctx context.Context, pool *pgxpool.Pool, opts updateAttemptOptions,
) error {
	return withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		tag, err := tx.Exec(ctx, `
			UPDATE attempts
			SET correct = @correct
			WHERE id = @attempt_id AND concept_id IN (
				SELECT c.id
				FROM concepts c
				JOIN topics t ON t.id = c.topic_id
				WHERE t.user_id = @user_id
			)
		`, pgx.NamedArgs{
			"correct":    opts.Correct,
			"attempt_id": opts.AttemptId,
			"user_id":    opts.UserId,
		})
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errors.New("unknown attempt")
		}
		return nil
	})
}

type createIssueOptions struct {
	UserId    uuid.UUID
	Content   string
	CreatedAt time.Time
}

func createIssue(
	ctx context.Context, pool *pgxpool.Pool, opts createIssueOptions,
) (uuid.UUID, error) {
	issueId := uuid.New()
	err := executeDSQLWithRetry(ctx, pool, `
		INSERT INTO issues (id, user_id, created_at, content)
		VALUES (@id, @user_id, @created_at, @content)
	`, pgx.NamedArgs{
		"id":         issueId,
		"user_id":    opts.UserId,
		"created_at": opts.CreatedAt,
		"content":    opts.Content,
	})
	return issueId, err
}

type quizConcept struct {
	Id             uuid.UUID
	TopicId        uuid.UUID
	Name           string
	TopicExhausted bool
}

type quizAttempt struct {
	ConceptId uuid.UUID
	CreatedAt time.Time
	Correct   bool
}

func selectQuizConcepts(
	ctx context.Context, tx pgx.Tx, userId uuid.UUID,
) ([]quizConcept, error) {
	return queryStructs[quizConcept](ctx, tx, `
		SELECT c.id, c.topic_id, c.name,
			coalesce(t.exhausted, false) AS topic_exhausted
		FROM concepts c
		JOIN topics t ON t.id = c.topic_id
		WHERE t.user_id = @user_id AND NOT coalesce(t.deleted, false)
			AND NOT coalesce(c.rejected, false)
		ORDER BY c.id
	`, pgx.NamedArgs{"user_id": userId})
}

func selectQuizAttempts(
	ctx context.Context, tx pgx.Tx, userId uuid.UUID,
) ([]quizAttempt, error) {
	return queryStructs[quizAttempt](ctx, tx, `
		SELECT a.concept_id, a.created_at, a.correct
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
	var nextLastAt time.Time
	for i := range concepts {
		if !isConceptDue(isConceptDueOptions{
			Attempts: attempts,
			Concept:  concepts[i],
			Now:      now,
		}) {
			continue
		}
		lastAt := getLastAttemptAt(
			selectConceptAttempts(attempts, concepts[i].Id))
		if next == nil || lastAt.Before(nextLastAt) {
			next = &concepts[i]
			nextLastAt = lastAt
		}
	}
	return next
}

type isConceptDueOptions struct {
	Attempts []quizAttempt
	Concept  quizConcept
	Now      time.Time
}

func isConceptDue(opts isConceptDueOptions) bool {
	as := selectConceptAttempts(opts.Attempts, opts.Concept.Id)
	if len(as) == 0 {
		return true
	}
	last := getLastAttemptAt(as)
	step := getReviewStep(as)
	// The step.Time check creates spaced repetition.
	if step.Time > 0 {
		return last.Add(step.Time).Before(opts.Now)
	}
	// The step.Attempts check handles the sort of scenario where a user makes
	// their first attempt in Knowlark, leaves the chat, comes back one minute
	// later, and asks requests another quiz question. Without the check, the
	// user may be quizzed on their first concept twice in a row, which is not
	// a good experience.
	//
	// The concept.TopicExhausted check handles case where topic is exhausted
	// and only a few unpassed concepts remain. Without this check, the
	// concepts might never become due.
	if opts.Concept.TopicExhausted {
		return last.Add(time.Minute).Before(opts.Now)
	}
	return countAttemptsAfter(opts.Attempts, last) >= step.Attempts
}

func countAttemptsAfter(attempts []quizAttempt, at time.Time) int {
	n := 0
	for _, a := range attempts {
		if at.Before(a.CreatedAt) {
			n++
		}
	}
	return n
}

func getLastAttemptAt(attempts []quizAttempt) time.Time {
	var last time.Time
	for _, a := range attempts {
		if last.Before(a.CreatedAt) {
			last = a.CreatedAt
		}
	}
	return last
}

func isConceptPassing(attempts []quizAttempt, conceptId uuid.UUID) bool {
	return getPassStreak(selectConceptAttempts(attempts, conceptId)) > 0
}

func selectConcept(
	concepts []quizConcept, conceptId uuid.UUID,
) quizConcept {
	for _, c := range concepts {
		if c.Id == conceptId {
			return c
		}
	}
	return quizConcept{Id: conceptId}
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

func getReviewStep(attempts []quizAttempt) reviewStep {
	i := min(getPassStreak(attempts), len(reviewSteps)-1)
	return reviewSteps[i]
}

func getPassStreak(attempts []quizAttempt) int {
	as := slices.Clone(attempts)
	slices.SortFunc(as, func(a, b quizAttempt) int {
		return b.CreatedAt.Compare(a.CreatedAt)
	})
	n := 0
	for _, a := range as {
		if !a.Correct {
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

func formatReviewGap(d time.Duration) string {
	days := int(d / (24 * time.Hour))
	if days == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", days)
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

func formatInstruction(s string, args map[string]any) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "~", "`"))
	pairs := make([]string, 0, 2*len(args))
	for placeholder, arg := range args {
		j, _ := json.Marshal(arg)
		pairs = append(pairs, placeholder, string(j))
	}
	return strings.NewReplacer(pairs...).Replace(s)
}
