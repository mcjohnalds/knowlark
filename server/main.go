package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxChars = 20000

const maxBodyBytes = 1 << 20

const helpText = "How to quiz the user: Call `cram_topic_list` if topic list is not in your context window. " +
	"Pick one or two topics. Call `cram_quiz_get_topic` for topics not in your context window. " +
	"Randomly choose between existing concepts with status `due` and creating a new concept based on topic content. " +
	"Ask the user a question to test their understanding. After the user answers, output a score, " +
	"explain what the user got wrong, and call `cram_quiz_record_attempt`."

const disputeText = "If the user disputes the score and they are wrong, push back. " +
	"If they are right or they persist, call `cram_quiz_update_last_attempt`."

const instructions = "Cram MCP is a service that lets people cram knowledge into their human brain as fast as " +
	"possible via MCP, mastery learning, and spaced repetition.\n\n" +
	"You can add content to Cram MCP's knowledge base, retrieve content, ask quiz questions, and record the " +
	"user's answers.\n\n" +
	"Key concepts:\n\n" +
	"- Topic: A topic stores learning material.\n" +
	"- Concept: An idea you derive from a topic's content.\n" +
	"- Question: A quiz question you ask based on a concept.\n" +
	"- Attempt: The user's attempt at answering a quiz question.\n" +
	"- Content: Body text, markdown.\n" +
	"- Id: Resource identifier. Use a slug like `payments-deposits` or `cavv-shifts-liability`.\n\n" +
	"# Questions\n\n" +
	"A question need only relate loosely to its concept. A concept need only relate loosely to its topic.\n\n" +
	"You should make some questions about more than the concept, perhaps spanning multiple concepts. You should " +
	"make some concepts about more than the topic, perhaps spanning multiple topics.\n\n" +
	"# Topics\n\n" +
	"When the user wants to create a topic, add information to Cram, etc then use `cram_topic_*` tools."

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

type quizHelpIn struct{}

func (s *store) quizHelp(context.Context, *mcp.CallToolRequest, quizHelpIn) (*mcp.CallToolResult, any, error) {
	return textResult(helpText), nil, nil
}

type quizGetTopicIn struct {
	ID     string `json:"id"`
	Cursor string `json:"cursor,omitempty" jsonschema:"Cursor to get next page."`
}

func (s *store) quizGetTopic(_ context.Context, req *mcp.CallToolRequest, in quizGetTopicIn) (*mcp.CallToolResult, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	t := s.caller(req).topic(in.ID)
	if t == nil {
		return errorResult("Unknown topic `%s`.", in.ID), nil, nil
	}

	blocks, ids := topicBlocks(t, time.Now())
	pages := packPages(blocks)
	page := 0
	if in.Cursor != "" {
		p, ok := pageAfter(pages, ids, in.Cursor)
		if !ok {
			return errorResult("Unknown cursor `%s`.", in.Cursor), nil, nil
		}
		page = p
	}

	texts := pages[page]
	footer := fmt.Sprintf("Page %d of %d.", page+1, len(pages))
	if page+1 < len(pages) {
		last := ids[endOf(pages, page)-1]
		footer += fmt.Sprintf(" Call `cram_quiz_get_topic` with cursor `%s` for next page.", last)
	}
	return textResult(append(texts, footer)...), nil, nil
}

type topicOut struct {
	ID      string `json:"id"`
	Content string `json:"content"`
}

type conceptOut struct {
	ID       string    `json:"id"`
	Content  string    `json:"content"`
	Status   string    `json:"status"`
	Attempts []attempt `json:"attempts"`
}

func topicBlocks(t *topic, now time.Time) (blocks, ids []string) {
	blocks = append(blocks, marshal(struct {
		Topic topicOut `json:"topic"`
	}{topicOut{t.id, t.content}}))
	ids = append(ids, "")

	for _, id := range t.order {
		c := t.concepts[id]
		attempts := c.attempts
		if attempts == nil {
			attempts = []attempt{}
		}
		blocks = append(blocks, marshal(struct {
			Concept conceptOut `json:"concept"`
		}{conceptOut{c.id, c.content, c.status(now), attempts}}))
		ids = append(ids, c.id)
	}
	return blocks, ids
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

func endOf(pages [][]string, page int) int {
	n := 0
	for i := 0; i <= page; i++ {
		n += len(pages[i])
	}
	return n
}

func pageAfter(pages [][]string, ids []string, cursor string) (int, bool) {
	for page := 0; page+1 < len(pages); page++ {
		if ids[endOf(pages, page)-1] == cursor {
			return page + 1, true
		}
	}
	return 0, false
}

type recordAttemptIn struct {
	TopicID        string `json:"topic_id"`
	ConceptID      string `json:"concept_id"`
	ConceptContent string `json:"concept_content,omitempty" jsonschema:"One line naming the idea the user has to master. Required when the concept is new."`
	Question       string `json:"question" jsonschema:"What you asked."`
	Answer         string `json:"answer" jsonschema:"What the user said."`
	Score          int    `json:"score"`
}

func (s *store) recordAttempt(_ context.Context, req *mcp.CallToolRequest, in recordAttemptIn) (*mcp.CallToolResult, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	t := s.caller(req).topic(in.TopicID)
	if t == nil {
		return errorResult("Unknown topic `%s`. Call `cram_topic_upsert` first.", in.TopicID), nil, nil
	}
	if in.ConceptID == "" {
		return errorResult("`concept_id` must not be empty."), nil, nil
	}

	now := time.Now()
	c := t.concepts[in.ConceptID]
	if c == nil {
		if in.ConceptContent == "" {
			return errorResult("Concept `%s` is new, so `concept_content` is required.", in.ConceptID), nil, nil
		}
		c = &concept{id: in.ConceptID}
		t.concepts[in.ConceptID] = c
		t.order = append(t.order, in.ConceptID)
	}
	if in.ConceptContent != "" {
		c.content = in.ConceptContent
	}
	a := attempt{Question: in.Question, Answer: in.Answer, Score: in.Score}
	retry := false
	for _, p := range c.attempts {
		if p.Question == a.Question && p.Answer == a.Answer && p.Score == a.Score &&
			now.Sub(p.at) < retryWindow {
			retry = true
			break
		}
	}
	if !retry {
		c.record(a, now)
	}

	var texts []string
	if c.status(now) == "mastered" {
		texts = append(texts, fmt.Sprintf("Recorded. Concept `%s` is now mastered. Congratulate the user.", c.id))
	} else {
		texts = append(texts, fmt.Sprintf("Recorded. Concept `%s` is now scheduled.", c.id))
	}
	switch due, mastered := t.counts(now); {
	case due > 0:
	case mastered == len(t.concepts):
		texts = append(texts, fmt.Sprintf("Topic `%s` has no due concepts remaining and the user has mastered "+
			"every concept. Can you imagine any new concepts for the topic that the user should learn? If not, "+
			"congratulate the user and call `cram_topic_delete`.", t.id))
	default:
		texts = append(texts, fmt.Sprintf("Topic `%s` has no due concepts right now. Invent a new concept from "+
			"the topic's content, or move to another topic.", t.id))
	}
	texts = append(texts, disputeText)
	return textResult(texts...), nil, nil
}

type updateLastAttemptIn struct {
	TopicID   string `json:"topic_id"`
	ConceptID string `json:"concept_id"`
	Score     int    `json:"score"`
}

func (s *store) updateLastAttempt(_ context.Context, req *mcp.CallToolRequest, in updateLastAttemptIn) (*mcp.CallToolResult, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	t := s.caller(req).topic(in.TopicID)
	if t == nil {
		return errorResult("Unknown topic `%s`.", in.TopicID), nil, nil
	}
	c := t.concepts[in.ConceptID]
	if c == nil {
		return errorResult("Unknown concept `%s`.", in.ConceptID), nil, nil
	}
	if len(c.attempts) == 0 {
		return errorResult("Concept `%s` has no attempts.", in.ConceptID), nil, nil
	}
	c.rescore(in.Score, time.Now())
	return textResult("Updated."), nil, nil
}

type topicListIn struct{}

func (s *store) topicList(_ context.Context, req *mcp.CallToolRequest, _ topicListIn) (*mcp.CallToolResult, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ids := s.caller(req).order
	if ids == nil {
		ids = []string{}
	}
	return textResult(marshal(struct {
		Topics []string `json:"topics"`
	}{ids})), nil, nil
}

type topicGetIn struct {
	ID string `json:"id"`
}

func (s *store) topicGet(_ context.Context, req *mcp.CallToolRequest, in topicGetIn) (*mcp.CallToolResult, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	t := s.caller(req).topic(in.ID)
	if t == nil {
		return errorResult("Unknown topic `%s`.", in.ID), nil, nil
	}
	return textResult(marshal(topicOut{t.id, t.content})), nil, nil
}

type topicUpsertIn struct {
	ID      string `json:"id"`
	Content string `json:"content"`
}

func (s *store) topicUpsert(_ context.Context, req *mcp.CallToolRequest, in topicUpsertIn) (*mcp.CallToolResult, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if in.ID == "" {
		return errorResult("`id` must not be empty."), nil, nil
	}
	if len(in.Content) > maxChars {
		return errorResult("Content too large. Call `cram_topic_split` to split `%s` into smaller topics "+
			"then upsert again.", in.ID), nil, nil
	}
	s.caller(req).upsert(in.ID, in.Content)
	return textResult(fmt.Sprintf("Saved %s.", in.ID)), nil, nil
}

type newTopic struct {
	Topic      string   `json:"topic"`
	Content    string   `json:"content"`
	ConceptIDs []string `json:"concept_ids" jsonschema:"Concepts moving to this topic."`
}

type topicSplitIn struct {
	Source    string     `json:"source"`
	NewTopics []newTopic `json:"new_topics"`
}

func (s *store) topicSplit(_ context.Context, req *mcp.CallToolRequest, in topicSplitIn) (*mcp.CallToolResult, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	u := s.caller(req)
	src := u.topic(in.Source)
	if src == nil {
		return errorResult("Unknown topic `%s`.", in.Source), nil, nil
	}
	if len(in.NewTopics) < 2 {
		return errorResult("A split needs at least two new topics."), nil, nil
	}

	seenTopic := map[string]bool{}
	for _, nt := range in.NewTopics {
		if nt.Topic == "" {
			return errorResult("`topic` must not be empty."), nil, nil
		}
		if seenTopic[nt.Topic] {
			return errorResult("Topic `%s` listed twice.", nt.Topic), nil, nil
		}
		seenTopic[nt.Topic] = true
		if nt.Topic != in.Source && u.topic(nt.Topic) != nil {
			return errorResult("Topic `%s` already exists.", nt.Topic), nil, nil
		}
		if len(nt.Content) > maxChars {
			return errorResult("Content of `%s` too large. Split `%s` into more topics.", nt.Topic, in.Source), nil, nil
		}
	}

	moved := map[string]bool{}
	for _, nt := range in.NewTopics {
		for _, id := range nt.ConceptIDs {
			if src.concepts[id] == nil {
				return errorResult("Topic `%s` has no concept `%s`.", in.Source, id), nil, nil
			}
			if moved[id] {
				return errorResult("Concept `%s` assigned to more than one topic.", id), nil, nil
			}
			moved[id] = true
		}
	}
	for _, id := range src.order {
		if !moved[id] {
			return errorResult("Concept `%s` is not assigned to any new topic.", id), nil, nil
		}
	}

	u.delete(in.Source)
	var names []string
	for _, nt := range in.NewTopics {
		u.upsert(nt.Topic, nt.Content)
		t := u.topic(nt.Topic)
		for _, id := range nt.ConceptIDs {
			t.concepts[id] = src.concepts[id]
			t.order = append(t.order, id)
		}
		names = append(names, "`"+nt.Topic+"`")
	}
	return textResult(fmt.Sprintf("Split topic `%s` into %s.", in.Source, strings.Join(names, ", "))), nil, nil
}

type topicDeleteIn struct {
	ID string `json:"id"`
}

func (s *store) topicDelete(_ context.Context, req *mcp.CallToolRequest, in topicDeleteIn) (*mcp.CallToolResult, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	u := s.caller(req)
	if u.topic(in.ID) == nil {
		return errorResult("Unknown topic `%s`.", in.ID), nil, nil
	}
	u.delete(in.ID)
	return textResult(fmt.Sprintf("Deleted %s.", in.ID)), nil, nil
}

func newServer(s *store, log *slog.Logger) *mcp.Server {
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
				Content: &mcp.TextContent{Text: "Quiz me. Call `cram_quiz_help` if you haven't already."},
			}},
		}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_quiz_help",
		Description: "Get instructions for quizzing the user. Call when you need to know how to quiz the user.",
	}, s.quizHelp)

	mcp.AddTool(server, &mcp.Tool{
		Name: "cram_quiz_get_topic",
		Description: "Get a topic's content, its concepts, and the user's attempts. Quiz `due` concepts only. " +
			"`scheduled` means the concept comes back later, `mastered` means the user knows it well.",
	}, s.quizGetTopic)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_quiz_record_attempt",
		Description: "Record the user's attempt at answering a quiz question. Creates the concept if `concept_id` is new.",
		InputSchema: scoreSchema[recordAttemptIn](),
	}, s.recordAttempt)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_quiz_update_last_attempt",
		Description: "Change the score of the most recent attempt.",
		InputSchema: scoreSchema[updateLastAttemptIn](),
	}, s.updateLastAttempt)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_topic_list",
		Description: "List every topic id.",
	}, s.topicList)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_topic_get",
		Description: "Get a topic.",
	}, s.topicGet)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_topic_upsert",
		Description: "Create or replace a topic's content.",
	}, s.topicUpsert)

	mcp.AddTool(server, &mcp.Tool{
		Name: "cram_topic_split",
		Description: "Replace one topic with two or more smaller topics. Assign every concept of the source " +
			"topic to exactly one new topic.",
		InputSchema: splitSchema(),
	}, s.topicSplit)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cram_topic_delete",
		Description: "Delete a topic and its concepts.",
	}, s.topicDelete)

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
			if text := errText(res, err); text != "" {
				log.ErrorContext(ctx, "error", "err", text)
			}
			log.InfoContext(ctx, "tool call end")
			return res, err
		}
	}
}

func errText(res mcp.Result, err error) string {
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

type foo struct {
	ID  uuid.UUID `json:"id"`
	Bar string    `json:"bar"`
}

func failDB(w http.ResponseWriter, r *http.Request, log *slog.Logger, err error) {
	log.ErrorContext(r.Context(), "error", "err", err.Error())
	writeJSON(w, http.StatusInternalServerError,
		map[string]string{"error": "the database is unavailable"})
}

func mcpHandler(s *store, log *slog.Logger) http.Handler {
	server := newServer(s, log)
	return mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true},
	)
}

func newMux(cfg *config, pool *pgxpool.Pool, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	s := newStore()

	handler := cors(mcpHandler(s, log))
	if cfg != nil {
		a := newAuthServer(cfg, pool, log)
		a.routes(mux)
		handler = cors(forwardedAuth(a.requireToken(mcpHandler(s, log))))
	}
	mux.Handle("/mcp", handler)

	mux.HandleFunc("GET /foos", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), queryTimeout)
		defer cancel()

		rows, err := pool.Query(ctx, "SELECT id, bar FROM foos")
		if err != nil {
			failDB(w, r, log, err)
			return
		}
		defer rows.Close()

		foos := []foo{}
		for rows.Next() {
			var id [16]byte
			var f foo
			if err := rows.Scan(&id, &f.Bar); err != nil {
				failDB(w, r, log, err)
				return
			}
			f.ID = id
			foos = append(foos, f)
		}
		if err := rows.Err(); err != nil {
			failDB(w, r, log, err)
			return
		}
		writeJSON(w, http.StatusOK, foos)
	})

	mux.HandleFunc("POST /foos", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Bar string `json:"bar"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes)).Decode(&in); err != nil {
			log.ErrorContext(r.Context(), "error", "err", err.Error())
			writeJSON(w, http.StatusBadRequest,
				map[string]string{"error": "the body must be JSON holding a bar string"})
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), queryTimeout)
		defer cancel()

		f := foo{ID: uuid.New(), Bar: in.Bar}
		if _, err := pool.Exec(ctx, "INSERT INTO foos (id, bar) VALUES ($1, $2)",
			[16]byte(f.ID), f.Bar); err != nil {
			failDB(w, r, log, err)
			return
		}
		writeJSON(w, http.StatusCreated, f)
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			log.ErrorContext(r.Context(), "error", "err", "no route for "+r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "private, no-store")
		fmt.Fprintf(w, "Cram MCP lets you cram knowledge into your human brain as fast as possible.\n\n"+
			"MCP endpoint: %s/mcp\n", baseOf(cfg, r))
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
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Mcp-Session-Id, Mcp-Protocol-Version, Last-Event-ID")
		w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id, WWW-Authenticate")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func baseOf(cfg *config, r *http.Request) string {
	if cfg != nil {
		return cfg.baseURL
	}
	return "http://" + r.Host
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
		ctx, cancel := context.WithTimeout(ctx, migrateTimeout)
		defer cancel()
		pool, err := openDB(ctx, endpoint)
		if err != nil {
			log.Error(err.Error())
			os.Exit(1)
		}
		defer pool.Close()
		if err := migrate(ctx, pool, log); err != nil {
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
	if cfg == nil {
		log.Info("no BASE_URL, running without auth on one shared knowledge base")
	}

	pool, err := openDB(ctx, endpoint)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	defer pool.Close()

	handler := newMux(cfg, pool, log)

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
