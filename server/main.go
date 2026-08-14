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
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mcjohnalds/cram-mcp/server/dsql"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxChars = 20000

const passScore = 85

var db *pgxpool.Pool

var intervals = []time.Duration{
	10 * time.Minute,
	24 * time.Hour,
	3 * 24 * time.Hour,
	7 * 24 * time.Hour,
	21 * 24 * time.Hour,
	60 * 24 * time.Hour,
}

var helpText = formatMarkdownConst(`
# How to quiz the user

1. If the topic list is not in your context window, call ~cram_topic_list~.
2. Pick one or two topics.
3. For each topic that is not in your context window, call ~cram_topic_get~.
4. Choose at random between an existing concept with status ~due~ and a new
   concept that you derive from the topic's content.
5. Ask the user a question that tests their understanding of the concept.
6. After the user answers, give a score out of 100.
7. Explain what the user got wrong.
8. Call ~cram_attempt_record~.
`)

var disputeText = formatMarkdownConst(`
If the user disputes the score and they are
wrong, push back. If they are right or they persist, call
~cram_attempt_rescore~.
`)

var instructions = formatMarkdownConst(`
Cram MCP is a service that lets people cram knowledge into their human brain as
fast as possible via MCP, mastery learning, and spaced repetition.

You can add content to Cram MCP's knowledge base, retrieve content, ask quiz
questions, and record the user's answers.

Key concepts:

- Topic: A topic stores learning material.
- Concept: An idea you derive from a topic's content.
- Question: A quiz question you ask based on a concept.
- Attempt: The user's attempt at answering a quiz question.
- Content: Body text, markdown.
- Slug: Resource identifier. Use a slug like ~payments-deposits~ or
  ~cavv-shifts-liability~.

# Questions

A question need only relate loosely to its concept. A concept need only relate
loosely to its topic.

You should make some questions about more than the concept, perhaps spanning
multiple concepts. You should make some concepts about more than the topic,
perhaps spanning multiple topics.

# Topics

When the user wants to create a topic, add information to Cram, etc then use
~cram_topic_*~ tools.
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

func calcDueAt(attempts []dsql.Attempt) time.Time {
	if len(attempts) == 0 {
		return time.Time{}
	}
	i := min(countPassStreak(attempts), len(intervals)-1)
	return attempts[len(attempts)-1].CreatedAt.Add(intervals[i])
}

func checkStatus(attempts []dsql.Attempt, now time.Time) string {
	dueAt := calcDueAt(attempts)
	if dueAt.IsZero() || !now.Before(dueAt) {
		return "due"
	}
	if countPassStreak(attempts) > 0 {
		return "mastered"
	}
	return "scheduled"
}

func countDueAndMastered(
	concepts []dsql.Concept, attempts map[string][]dsql.Attempt, now time.Time,
) (due, mastered int) {
	for _, c := range concepts {
		switch checkStatus(attempts[c.Id], now) {
		case "due":
			due++
		case "mastered":
			mastered++
		}
	}
	return due, mastered
}

type helpIn struct{}

func help(
	context.Context, *mcp.CallToolRequest, helpIn,
) (*mcp.CallToolResult, any, error) {
	return textResult(helpText), nil, nil
}

type topicGetIn struct {
	Slug   string `json:"slug"`
	Cursor string `json:"cursor,omitempty" jsonschema:"Cursor to get next page."`
}

func topicGet(
	ctx context.Context, req *mcp.CallToolRequest, in topicGetIn,
) (*mcp.CallToolResult, any, error) {
	contents, err := dsql.GetTopicContents(
		ctx, db, req.Extra.TokenInfo.UserID, in.Slug)
	if errors.Is(err, dsql.ErrTopicNotFound) {
		return errorResult("Unknown topic `%s`.", in.Slug), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("cannot read the topic: %w", err)
	}

	blocks, slugs := buildBlocks(contents, time.Now())
	pages := packPages(blocks)
	page := 0
	if in.Cursor != "" {
		p, ok := pageAfter(pages, slugs, in.Cursor)
		if !ok {
			return errorResult("Unknown cursor `%s`.", in.Cursor), nil, nil
		}
		page = p
	}

	texts := pages[page]
	footer := fmt.Sprintf("Page %d of %d.", page+1, len(pages))
	if page+1 < len(pages) {
		last := findLastSlug(pages, slugs, page)
		footer += fmt.Sprintf(
			" Call `cram_topic_get` with cursor `%s` for next page.", last)
	}
	return textResult(append(texts, footer)...), nil, nil
}

type topicOut struct {
	Slug    string `json:"slug"`
	Content string `json:"content"`
}

type attemptOut struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Score    int    `json:"score"`
}

type conceptOut struct {
	Slug     string       `json:"slug"`
	Content  string       `json:"content"`
	Status   string       `json:"status"`
	Attempts []attemptOut `json:"attempts"`
}

func buildBlocks(
	contents dsql.TopicContents, now time.Time,
) (blocks, slugs []string) {
	topic := contents.Topic
	blocks = append(blocks, marshal(struct {
		Topic topicOut `json:"topic"`
	}{topicOut{topic.Slug, topic.Content}}))
	slugs = append(slugs, "")

	for _, c := range contents.Concepts {
		attempts := contents.Attempts[c.Id]
		out := []attemptOut{}
		for _, a := range attempts {
			out = append(out, attemptOut{a.Question, a.Answer, a.Score})
		}
		blocks = append(blocks, marshal(struct {
			Concept conceptOut `json:"concept"`
		}{conceptOut{c.Slug, c.Content, checkStatus(attempts, now), out}}))
		slugs = append(slugs, c.Slug)
	}
	return blocks, slugs
}

func packPages(blocks []string) [][]string {
	limit := maxChars - 500
	var pages [][]string
	var page []string
	n := 0
	for _, b := range blocks {
		if len(page) > 0 && n+len(b) > limit {
			pages = append(pages, page)
			page, n = nil, 0
		}
		page = append(page, b)
		n += len(b)
	}
	return append(pages, page)
}

func findLastSlug(pages [][]string, slugs []string, page int) string {
	n := 0
	for i := 0; i <= page; i++ {
		n += len(pages[i])
	}
	return slugs[n-1]
}

func pageAfter(pages [][]string, slugs []string, cursor string) (int, bool) {
	for page := 0; page+1 < len(pages); page++ {
		if findLastSlug(pages, slugs, page) == cursor {
			return page + 1, true
		}
	}
	return 0, false
}

type recordAttemptIn struct {
	TopicSlug      string `json:"topic_slug"`
	ConceptSlug    string `json:"concept_slug"`
	ConceptContent string `json:"concept_content,omitempty" jsonschema:"One line naming the idea the user has to master. Required when the concept is new."`
	Question       string `json:"question" jsonschema:"What you asked."`
	Answer         string `json:"answer" jsonschema:"What the user said."`
	Score          int    `json:"score"`
}

func recordAttempt(
	ctx context.Context, req *mcp.CallToolRequest, in recordAttemptIn,
) (*mcp.CallToolResult, any, error) {
	if in.ConceptSlug == "" {
		return errorResult("`concept_slug` must not be empty."), nil, nil
	}

	now := time.Now()
	recorded, err := dsql.RecordAttempt(ctx, db,
		dsql.NewAttempt{
			UserId:         req.Extra.TokenInfo.UserID,
			TopicSlug:      in.TopicSlug,
			ConceptSlug:    in.ConceptSlug,
			ConceptContent: in.ConceptContent,
			Question:       in.Question,
			Answer:         in.Answer,
			Score:          in.Score,
		}, now)
	switch {
	case err == nil:
	case errors.Is(err, dsql.ErrTopicNotFound):
		return errorResult(
			"Unknown topic `%s`. Call `cram_topic_upsert` first.",
			in.TopicSlug), nil, nil
	case errors.Is(err, dsql.ErrConceptContentEmpty):
		return errorResult(
			"Concept `%s` is new, so `concept_content` is required.",
			in.ConceptSlug), nil, nil
	case errors.Is(err, dsql.ErrTooManyConcepts):
		return errorResult("Topic `%s` already holds %d concepts. Call "+
			"`cram_topic_split` to split it into smaller topics.",
			in.TopicSlug, dsql.MaxConcepts), nil, nil
	default:
		return nil, nil, fmt.Errorf("cannot record the attempt: %w", err)
	}

	concepts := recorded.Contents.Concepts
	attempts := recorded.Contents.Attempts
	var texts []string
	if checkStatus(attempts[recorded.ConceptId], now) == "mastered" {
		texts = append(texts, fmt.Sprintf(
			"Recorded. Concept `%s` is now mastered. Congratulate the user.",
			in.ConceptSlug))
	} else {
		texts = append(texts, fmt.Sprintf(
			"Recorded. Concept `%s` is now scheduled.", in.ConceptSlug))
	}
	switch due, mastered := countDueAndMastered(concepts, attempts, now); {
	case due > 0:
	case mastered == len(concepts):
		texts = append(texts, fmt.Sprintf("Topic `%s` has no due concepts "+
			"remaining and the user has mastered every concept. Can you "+
			"imagine any new concepts for the topic that the user should "+
			"learn? If not, congratulate the user and call "+
			"`cram_topic_delete`.", in.TopicSlug))
	default:
		texts = append(texts, fmt.Sprintf("Topic `%s` has no due concepts "+
			"right now. Invent a new concept from the topic's content, or "+
			"move to another topic.", in.TopicSlug))
	}
	texts = append(texts, disputeText)
	return textResult(texts...), nil, nil
}

type rescoreAttemptIn struct {
	TopicSlug   string `json:"topic_slug"`
	ConceptSlug string `json:"concept_slug"`
	Score       int    `json:"score"`
}

func rescoreAttempt(
	ctx context.Context, req *mcp.CallToolRequest, in rescoreAttemptIn,
) (*mcp.CallToolResult, any, error) {
	err := dsql.RescoreLastAttempt(ctx, db, req.Extra.TokenInfo.UserID,
		in.TopicSlug, in.ConceptSlug, in.Score)
	switch {
	case err == nil:
	case errors.Is(err, dsql.ErrTopicNotFound):
		return errorResult("Unknown topic `%s`.", in.TopicSlug), nil, nil
	case errors.Is(err, dsql.ErrAttemptNotFound):
		return errorResult(
			"Concept `%s` has no attempt to update.", in.ConceptSlug), nil, nil
	default:
		return nil, nil, fmt.Errorf("cannot update the attempt: %w", err)
	}
	return textResult("Updated."), nil, nil
}

type topicListIn struct{}

func topicList(
	ctx context.Context, req *mcp.CallToolRequest, _ topicListIn,
) (*mcp.CallToolResult, any, error) {
	slugs, err := dsql.ListTopicSlugs(ctx, db, req.Extra.TokenInfo.UserID)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot list the topics: %w", err)
	}
	if slugs == nil {
		slugs = []string{}
	}
	return textResult(marshal(struct {
		TopicSlugs []string `json:"topic_slugs"`
	}{slugs})), nil, nil
}

type topicUpsertIn struct {
	Slug    string `json:"slug"`
	Content string `json:"content"`
}

func topicUpsert(
	ctx context.Context, req *mcp.CallToolRequest, in topicUpsertIn,
) (*mcp.CallToolResult, any, error) {
	if in.Slug == "" {
		return errorResult("`slug` must not be empty."), nil, nil
	}
	if len(in.Content) > maxChars {
		return errorResult("Content too large. Call `cram_topic_split` to "+
			"split `%s` into smaller topics then upsert again.",
			in.Slug), nil, nil
	}

	err := dsql.UpsertTopic(
		ctx, db, req.Extra.TokenInfo.UserID, in.Slug, in.Content)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot save the topic: %w", err)
	}
	return textResult(fmt.Sprintf("Saved %s.", in.Slug)), nil, nil
}

type newTopic struct {
	Slug         string   `json:"slug"`
	Content      string   `json:"content"`
	ConceptSlugs []string `json:"concept_slugs" jsonschema:"Concepts moving to this topic."`
}

type topicSplitIn struct {
	SourceSlug string     `json:"source_slug"`
	NewTopics  []newTopic `json:"new_topics"`
}

func topicSplit(
	ctx context.Context, req *mcp.CallToolRequest, in topicSplitIn,
) (*mcp.CallToolResult, any, error) {
	if len(in.NewTopics) < 2 {
		return errorResult("A split needs at least two new topics."), nil, nil
	}
	seenTopic := map[string]bool{}
	seenConcept := map[string]bool{}
	var into []dsql.NewTopic
	for _, nt := range in.NewTopics {
		if nt.Slug == "" {
			return errorResult("`slug` must not be empty."), nil, nil
		}
		if seenTopic[nt.Slug] {
			return errorResult("Topic `%s` listed twice.", nt.Slug), nil, nil
		}
		seenTopic[nt.Slug] = true
		if len(nt.Content) > maxChars {
			return errorResult(
				"Content of `%s` too large. Split `%s` into more topics.",
				nt.Slug, in.SourceSlug), nil, nil
		}
		for _, slug := range nt.ConceptSlugs {
			if seenConcept[slug] {
				return errorResult(
					"Concept `%s` assigned to more than one topic.",
					slug), nil, nil
			}
			seenConcept[slug] = true
		}
		into = append(into, dsql.NewTopic{
			Slug:         nt.Slug,
			Content:      nt.Content,
			ConceptSlugs: nt.ConceptSlugs,
		})
	}

	err := dsql.SplitTopic(
		ctx, db, req.Extra.TokenInfo.UserID, in.SourceSlug, into)
	switch {
	case err == nil:
	case errors.Is(err, dsql.ErrTopicNotFound):
		return errorResult("Unknown topic `%s`.", in.SourceSlug), nil, nil
	case errors.Is(err, dsql.ErrInvalidSplit):
		return errorResult(
			"Cannot split topic `%s`: %s.", in.SourceSlug, err), nil, nil
	default:
		return nil, nil, fmt.Errorf("cannot split the topic: %w", err)
	}

	var names []string
	for _, nt := range in.NewTopics {
		names = append(names, "`"+nt.Slug+"`")
	}
	return textResult(fmt.Sprintf("Split topic `%s` into %s.",
		in.SourceSlug, strings.Join(names, ", "))), nil, nil
}

type topicDeleteIn struct {
	Slug string `json:"slug"`
}

func topicDelete(
	ctx context.Context, req *mcp.CallToolRequest, in topicDeleteIn,
) (*mcp.CallToolResult, any, error) {
	err := dsql.DeleteTopic(ctx, db, req.Extra.TokenInfo.UserID, in.Slug)
	if errors.Is(err, dsql.ErrTopicNotFound) {
		return errorResult("Unknown topic `%s`.", in.Slug), nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("cannot delete the topic: %w", err)
	}
	return textResult(fmt.Sprintf("Deleted %s.", in.Slug)), nil, nil
}

func newServer(log *slog.Logger) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "cram",
		Title:   "Cram MCP",
		Version: "0.1.0",
	}, &mcp.ServerOptions{Instructions: instructions})

	server.AddReceivingMiddleware(logMiddleware(log), capMiddleware)

	server.AddPrompt(&mcp.Prompt{
		Name:        "cram-quiz",
		Title:       "Quiz me",
		Description: "Ask a quiz question.",
	}, func(context.Context, *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{
			Messages: []*mcp.PromptMessage{{
				Role:    "user",
				Content: &mcp.TextContent{Text: "Quiz me. Call `cram_help` if you haven't already."},
			}},
		}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_help",
		Description: "Get instructions for quizzing the user. Call when you need to know how to quiz the user.",
	}, help)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_topic_list",
		Description: "List every topic slug.",
	}, topicList)

	mcp.AddTool(server, &mcp.Tool{
		Name: "cram_topic_get",
		Description: "Get a topic's content, its concepts, and the user's attempts. Quiz `due` concepts only. " +
			"`scheduled` means the concept comes back later, `mastered` means the user knows it well.",
	}, topicGet)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_topic_upsert",
		Description: "Create or replace a topic's content.",
	}, topicUpsert)

	mcp.AddTool(server, &mcp.Tool{
		Name: "cram_topic_split",
		Description: "Replace one topic with two or more smaller topics. Assign every concept of the source " +
			"topic to exactly one new topic.",
		InputSchema: splitSchema(),
	}, topicSplit)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_topic_delete",
		Description: "Delete a topic and its concepts.",
	}, topicDelete)

	mcp.AddTool(server, &mcp.Tool{
		Name: "cram_attempt_record",
		Description: "Record the user's attempt at answering a quiz question. Creates the concept if " +
			"`concept_slug` is new.",
		InputSchema: scoreSchema[recordAttemptIn](),
	}, recordAttempt)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_attempt_rescore",
		Description: "Change the score of the concept's most recent attempt.",
		InputSchema: scoreSchema[rescoreAttemptIn](),
	}, rescoreAttempt)

	return server
}

func scoreSchema[T any]() *jsonschema.Schema {
	s := inferSchema[T]()
	score := s.Properties["score"]
	score.Minimum = jsonschema.Ptr(0.0)
	score.Maximum = jsonschema.Ptr(100.0)
	return s
}

func splitSchema() *jsonschema.Schema {
	s := inferSchema[topicSplitIn]()
	s.Properties["new_topics"].MinItems = jsonschema.Ptr(2)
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

func capMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	ownsCap := map[string]bool{"cram_topic_upsert": true, "cram_topic_split": true}
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if p, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok {
			if len(p.Arguments) > maxChars && !ownsCap[p.Name] {
				return errorResult("Tool call too large. Keep arguments under %d characters.", maxChars), nil
			}
		}
		res, err := next(ctx, method, req)
		if ctr, ok := res.(*mcp.CallToolResult); ok {
			truncate(ctr)
		}
		return res, err
	}
}

func truncate(res *mcp.CallToolResult) {
	left := maxChars
	for i, c := range res.Content {
		t, ok := c.(*mcp.TextContent)
		if !ok {
			continue
		}
		if len(t.Text) <= left {
			left -= len(t.Text)
			continue
		}
		const marker = "\n[truncated]"
		if left > len(marker) {
			t.Text = t.Text[:left-len(marker)] + marker
			res.Content = res.Content[:i+1]
		} else {
			res.Content = res.Content[:i]
		}
		return
	}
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
