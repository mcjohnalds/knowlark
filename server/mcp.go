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
	"github.com/mcjohnalds/cram-mcp/server/dsql"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const passScore = 85

const headChars = 100

var intervals = []time.Duration{
	10 * time.Minute,
	24 * time.Hour,
	3 * 24 * time.Hour,
	7 * 24 * time.Hour,
	21 * 24 * time.Hour,
	60 * 24 * time.Hour,
}

var instructions = formatMarkdownConst(`
Cram MCP is a service that lets people cram knowledge into their human brain as
fast as possible via MCP, mastery learning, and spaced repetition.

You can add material to Cram MCP's knowledge base, read material back, ask quiz
questions, and record the user's answers.

Key concepts:

- Topic: Learning material, written as markdown.
- Concept: One idea that you derive from a topic. A concept holds no text of its
  own. Its questions and answers show what it covers.
- Question: A quiz question that you ask about a concept.
- Attempt: The user's attempt at answering a question.

# How to quiz the user

1. If the topic list is not in your context window, call ~topic_list~.
2. Pick one or two topics.
3. For each topic that is not in your context window, call ~topic_get~.
4. Choose at random between a due concept and a new concept that you derive from
   the topic's content. For a new concept, call ~concept_create~ first.
5. Ask the user a question that tests their understanding of the concept.
6. After the user answers, score the answer out of 100. A score of 85 or more
   passes.
7. Explain what the user got wrong.
8. Call ~attempt_create~.
9. If the user disputes the score and they are wrong, push back. If they are
   right, or if they persist, call ~attempt_update~.

# Questions

A question need only relate loosely to its concept. A concept need only relate
loosely to its topic.

Make some questions about more than one concept. Make some concepts about more
than one topic.

# Topics

When the user wants to add material to Cram, call ~topic_create~.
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
		Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(format, a...)}},
	}
}

func getPassStreak(attempts []dsql.GetTopicResultAttempt) int {
	n := 0
	for i := len(attempts) - 1; i >= 0; i-- {
		if attempts[i].Score < passScore {
			break
		}
		n++
	}
	return n
}

func isConceptDue(attempts []dsql.GetTopicResultAttempt, now time.Time) bool {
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

func topicList(
	ctx context.Context, req *mcp.CallToolRequest, _ topicListIn,
) (*mcp.CallToolResult, any, error) {
	userId, err := getToolUserId(req)
	if err != nil {
		return nil, nil, err
	}
	topics, err := dsql.ListTopics(ctx, db, userId)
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

func topicGet(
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
	detail, err := dsql.GetTopic(ctx, db, userId, topicId)
	if errors.Is(err, dsql.ErrNotFound) {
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

func topicCreate(
	ctx context.Context, req *mcp.CallToolRequest, in topicCreateIn,
) (*mcp.CallToolResult, any, error) {
	userId, err := getToolUserId(req)
	if err != nil {
		return nil, nil, err
	}
	topicId, err := dsql.CreateTopic(ctx, db, userId, in.Content)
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

func topicUpdate(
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
	err = dsql.UpdateTopic(ctx, db, userId, topicId, in.Content)
	if errors.Is(err, dsql.ErrNotFound) {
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

func topicDelete(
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
	err = dsql.DeleteTopic(ctx, db, userId, topicId)
	if errors.Is(err, dsql.ErrNotFound) {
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

func conceptCreate(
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
	conceptId, err := dsql.CreateConcept(ctx, db, userId, topicId)
	if errors.Is(err, dsql.ErrNotFound) {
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

func conceptDelete(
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
	err = dsql.DeleteConcept(ctx, db, userId, conceptId)
	if errors.Is(err, dsql.ErrNotFound) {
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

func attemptCreate(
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
	attemptId, err := dsql.CreateAttempt(ctx, db, dsql.CreateAttemptOptions{
		UserId:    userId,
		ConceptId: conceptId,
		Question:  in.Question,
		Answer:    in.Answer,
		Score:     in.Score,
	}, time.Now())
	if errors.Is(err, dsql.ErrNotFound) {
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

func attemptUpdate(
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
	err = dsql.UpdateAttempt(ctx, db, userId, attemptId, in.Score)
	if errors.Is(err, dsql.ErrNotFound) {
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
	}, &mcp.ServerOptions{Instructions: instructions})

	server.AddReceivingMiddleware(logMiddleware(log))

	mcp.AddTool(server, &mcp.Tool{
		Name:        "topic_list",
		Description: "List every topic and the start of its content.",
		InputSchema: &jsonschema.Schema{Type: "object"},
	}, topicList)

	mcp.AddTool(server, &mcp.Tool{
		Name: "topic_get",
		Description: "Get a topic's content, its concepts, and the user's attempts at each concept. " +
			"Quiz `due` concepts only.",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id": {Type: "string"},
			},
			Required: []string{"topic_id"},
		},
	}, topicGet)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "topic_create",
		Description: "Create a topic.",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"content": {Type: "string", Description: "The material, written as markdown."},
			},
			Required: []string{"content"},
		},
	}, topicCreate)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "topic_update",
		Description: "Replace a topic's content.",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id": {Type: "string"},
				"content":  {Type: "string", Description: "The new material, written as markdown."},
			},
			Required: []string{"topic_id", "content"},
		},
	}, topicUpdate)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "topic_delete",
		Description: "Delete a topic, its concepts, and its attempts.",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id": {Type: "string"},
			},
			Required: []string{"topic_id"},
		},
	}, topicDelete)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "concept_create",
		Description: "Create a concept in a topic. Call before the first attempt at a new concept.",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"topic_id": {Type: "string", Description: "The topic that the concept comes from."},
			},
			Required: []string{"topic_id"},
		},
	}, conceptCreate)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "concept_delete",
		Description: "Delete a concept and its attempts. Call when the topic no longer covers the concept.",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"concept_id": {Type: "string"},
			},
			Required: []string{"concept_id"},
		},
	}, conceptDelete)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "attempt_create",
		Description: "Record the user's attempt at answering a quiz question.",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"concept_id": {Type: "string"},
				"question":   {Type: "string", Description: "What you asked."},
				"answer":     {Type: "string", Description: "What the user said."},
				"score": {
					Type:    "integer",
					Minimum: jsonschema.Ptr(0.0),
					Maximum: jsonschema.Ptr(100.0),
				},
			},
			Required: []string{"concept_id", "question", "answer", "score"},
		},
	}, attemptCreate)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "attempt_update",
		Description: "Change the score of an attempt.",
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
	}, attemptUpdate)

	return server
}

func logMiddleware(log *slog.Logger) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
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
