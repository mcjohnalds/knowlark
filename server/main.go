package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/awslabs/aws-lambda-go-api-proxy/httpadapter"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mcjohnalds/cram-mcp/server/dsql"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const passScore = 85

const headChars = 100

var db *pgxpool.Pool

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

1. If the topic list is not in your context window, call ~cram_topic_list~.
2. Pick one or two topics.
3. For each topic that is not in your context window, call ~cram_topic_get~.
4. Choose at random between a due concept and a new concept that you derive from
   the topic's content. For a new concept, call ~cram_concept_create~ first.
5. Ask the user a question that tests their understanding of the concept.
6. After the user answers, score the answer out of 100. A score of 85 or more
   passes.
7. Explain what the user got wrong.
8. Call ~cram_attempt_create~.
9. If the user disputes the score and they are wrong, push back. If they are
   right, or if they persist, call ~cram_attempt_update~.

# Questions

A question need only relate loosely to its concept. A concept need only relate
loosely to its topic.

Make some questions about more than one concept. Make some concepts about more
than one topic.

# Topics

When the user wants to add material to Cram, call ~cram_topic_create~.
`)

func formatMarkdownConst(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "~", "`"))
}

func textResult(texts ...string) *mcp.CallToolResult {
	res := &mcp.CallToolResult{}
	for _, t := range texts {
		res.Content = append(res.Content, &mcp.TextContent{Text: t})
	}
	return res
}

func errorResult(format string, a ...any) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(format, a...)}},
	}
}

func countPassStreak(attempts []dsql.Attempt) int {
	n := 0
	for i := len(attempts) - 1; i >= 0; i-- {
		if attempts[i].Score < passScore {
			break
		}
		n++
	}
	return n
}

func isDue(attempts []dsql.Attempt, now time.Time) bool {
	if len(attempts) == 0 {
		return true
	}
	i := min(countPassStreak(attempts), len(intervals)-1)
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
		return uuid.Nil, fmt.Errorf("missing user id: %w", err)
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
		return nil, nil, fmt.Errorf("cannot list the topics: %w", err)
	}
	out := []topicHeadOut{}
	for _, t := range topics {
		out = append(out, topicHeadOut{t.Id.String(), getHead(t.Content)})
	}
	return textResult(marshal(struct {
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
		return errorResult("Unknown topic `%s`.", in.TopicId), nil, nil
	}
	detail, err := dsql.GetTopic(ctx, db, userId, topicId)
	if errors.Is(err, dsql.ErrTopicNotFound) {
		return errorResult("Unknown topic `%s`.", in.TopicId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("cannot read the topic: %w", err)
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
			conceptOut{conceptId.String(), isDue(attempts, now), out})
	}
	return textResult(marshal(struct {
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
		return nil, nil, fmt.Errorf("cannot create the topic: %w", err)
	}
	return textResult(marshal(struct {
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
		return errorResult("Unknown topic `%s`.", in.TopicId), nil, nil
	}
	err = dsql.UpdateTopic(ctx, db, userId, topicId, in.Content)
	if errors.Is(err, dsql.ErrTopicNotFound) {
		return errorResult("Unknown topic `%s`.", in.TopicId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("cannot save the topic: %w", err)
	}
	return textResult("Updated."), nil, nil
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
		return errorResult("Unknown topic `%s`.", in.TopicId), nil, nil
	}
	err = dsql.DeleteTopic(ctx, db, userId, topicId)
	if errors.Is(err, dsql.ErrTopicNotFound) {
		return errorResult("Unknown topic `%s`.", in.TopicId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("cannot delete the topic: %w", err)
	}
	return textResult("Deleted."), nil, nil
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
		return errorResult("Unknown topic `%s`.", in.TopicId), nil, nil
	}
	conceptId, err := dsql.CreateConcept(ctx, db, userId, topicId)
	if errors.Is(err, dsql.ErrTopicNotFound) {
		return errorResult("Unknown topic `%s`.", in.TopicId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("cannot create the concept: %w", err)
	}
	return textResult(marshal(struct {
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
		return errorResult("Unknown concept `%s`.", in.ConceptId), nil, nil
	}
	err = dsql.DeleteConcept(ctx, db, userId, conceptId)
	if errors.Is(err, dsql.ErrConceptNotFound) {
		return errorResult("Unknown concept `%s`.", in.ConceptId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("cannot delete the concept: %w", err)
	}
	return textResult("Deleted."), nil, nil
}

type attemptCreateIn struct {
	ConceptId string `json:"concept_id"`
	Question  string `json:"question" jsonschema:"What you asked."`
	Answer    string `json:"answer" jsonschema:"What the user said."`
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
		return errorResult("Unknown concept `%s`. Call `cram_concept_create` "+
			"first.", in.ConceptId), nil, nil
	}
	attemptId, err := dsql.CreateAttempt(ctx, db, dsql.NewAttempt{
		UserId:    userId,
		ConceptId: conceptId,
		Question:  in.Question,
		Answer:    in.Answer,
		Score:     in.Score,
	}, time.Now())
	if errors.Is(err, dsql.ErrConceptNotFound) {
		return errorResult("Unknown concept `%s`. Call `cram_concept_create` "+
			"first.", in.ConceptId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("cannot record the attempt: %w", err)
	}
	return textResult(marshal(struct {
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
		return errorResult("Unknown attempt `%s`.", in.AttemptId), nil, nil
	}
	err = dsql.UpdateAttempt(ctx, db, userId, attemptId, in.Score)
	if errors.Is(err, dsql.ErrAttemptNotFound) {
		return errorResult("Unknown attempt `%s`.", in.AttemptId), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("cannot update the attempt: %w", err)
	}
	return textResult("Updated."), nil, nil
}

func newServer(log *slog.Logger) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "cram",
		Title:   "Cram MCP",
		Version: "0.1.0",
	}, &mcp.ServerOptions{Instructions: instructions})

	server.AddReceivingMiddleware(logMiddleware(log))

	server.AddPrompt(&mcp.Prompt{
		Name:        "cram-quiz",
		Title:       "Quiz me",
		Description: "Ask a quiz question.",
	}, func(context.Context, *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{
			Messages: []*mcp.PromptMessage{{
				Role:    "user",
				Content: &mcp.TextContent{Text: "Quiz me."},
			}},
		}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_topic_list",
		Description: "List every topic and the start of its content.",
	}, topicList)

	mcp.AddTool(server, &mcp.Tool{
		Name: "cram_topic_get",
		Description: "Get a topic's content, its concepts, and the user's attempts at each concept. " +
			"Quiz `due` concepts only.",
	}, topicGet)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_topic_create",
		Description: "Create a topic.",
	}, topicCreate)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_topic_update",
		Description: "Replace a topic's content.",
	}, topicUpdate)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_topic_delete",
		Description: "Delete a topic, its concepts, and its attempts.",
	}, topicDelete)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_concept_create",
		Description: "Create a concept in a topic. Call before the first attempt at a new concept.",
	}, conceptCreate)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_concept_delete",
		Description: "Delete a concept and its attempts. Call when the topic no longer covers the concept.",
	}, conceptDelete)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_attempt_create",
		Description: "Record the user's attempt at answering a quiz question.",
		InputSchema: scoreSchema[attemptCreateIn](),
	}, attemptCreate)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_attempt_update",
		Description: "Change the score of an attempt.",
		InputSchema: scoreSchema[attemptUpdateIn](),
	}, attemptUpdate)

	return server
}

func scoreSchema[T any]() *jsonschema.Schema {
	s := inferSchema[T]()
	score := s.Properties["score"]
	score.Minimum = jsonschema.Ptr(0.0)
	score.Maximum = jsonschema.Ptr(100.0)
	return s
}

func inferSchema[T any]() *jsonschema.Schema {
	s, err := jsonschema.For[T](nil)
	if err != nil {
		panic(err)
	}
	return s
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

func marshal(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func mcpHandler(log *slog.Logger) http.Handler {
	server := newServer(log)
	return mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true},
	)
}

func newMux(cfg *config, pool *pgxpool.Pool, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()

	a := newAuthServer(cfg, pool, log)
	a.routes(mux)
	mux.Handle("/mcp", cors(forwardedAuth(a.requireToken(mcpHandler(log)))))

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			log.ErrorContext(r.Context(), "error", "err", "no route for "+r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "private, no-store")
		fmt.Fprintf(w, "Cram MCP lets you cram knowledge into your human brain as fast as possible.\n\n"+
			"MCP endpoint: %s/mcp\n", cfg.baseURL)
	})
	return logRequests(log, mux)
}

func forwardedAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := r.Header.Get("X-Forwarded-Authorization"); v != "" {
			r.Header.Set("Authorization", v)
		}
		next.ServeHTTP(w, r)
	})
}

func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Mcp-Session-Id, Mcp-Protocol-Version, Last-Event-Id")
		w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id, WWW-Authenticate")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func main() {
	log := newLogger(os.Stdout)
	ctx := context.Background()

	endpoint := os.Getenv("DB_ENDPOINT")
	if endpoint == "" {
		log.Error("DB_ENDPOINT must name an Aurora DSQL cluster")
		os.Exit(1)
	}

	if len(os.Args) > 1 {
		if os.Args[1] != "migrate" {
			log.Error("usage: server [migrate]")
			os.Exit(1)
		}
		pool, err := dsql.Open(ctx, endpoint)
		if err != nil {
			log.Error(err.Error())
			os.Exit(1)
		}
		defer pool.Close()
		if err := dsql.Migrate(ctx, pool, log); err != nil {
			log.Error(err.Error())
			os.Exit(1)
		}
		log.Info("migrated")
		return
	}

	cfg, err := configFromEnv(ctx)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	db, err = dsql.Open(ctx, endpoint)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	defer db.Close()

	handler := newMux(cfg, db, log)

	if os.Getenv("AWS_LAMBDA_FUNCTION_NAME") != "" {
		lambda.Start(httpadapter.NewV2(handler).ProxyWithContext)
		return
	}
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = "localhost:8080"
	}
	log.Info("listening", "addr", addr)
	if err := http.ListenAndServe(addr, handler); err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
}
