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
	"github.com/mcjohnalds/cram-mcp/server/dsql"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxChars = 20000

const maxBodyBytes = 1 << 20

const passScore = 85

const localUser = "local"

var intervals = []time.Duration{
	10 * time.Minute,
	24 * time.Hour,
	3 * 24 * time.Hour,
	7 * 24 * time.Hour,
	21 * 24 * time.Hour,
	60 * 24 * time.Hour,
}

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

type store struct {
	pool         *pgxpool.Pool
	fallbackUser string
}

func newStore(pool *pgxpool.Pool, fallbackUser string) *store {
	return &store{pool: pool, fallbackUser: fallbackUser}
}

func (s *store) caller(req *mcp.CallToolRequest) string {
	if req == nil || req.Extra == nil || req.Extra.TokenInfo == nil {
		return s.fallbackUser
	}
	if req.Extra.TokenInfo.UserID == "" {
		return s.fallbackUser
	}
	return req.Extra.TokenInfo.UserID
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
	concepts []dsql.Concept, attempts map[string][]dsql.Attempt,
	now time.Time,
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

type quizHelpIn struct{}

func (s *store) quizHelp(
	context.Context, *mcp.CallToolRequest, quizHelpIn,
) (*mcp.CallToolResult, any, error) {
	return textResult(helpText), nil, nil
}

type quizGetTopicIn struct {
	Id     string `json:"id"`
	Cursor string `json:"cursor,omitempty" jsonschema:"Cursor to get next page."`
}

func (s *store) quizGetTopic(
	ctx context.Context, req *mcp.CallToolRequest, in quizGetTopicIn,
) (*mcp.CallToolResult, any, error) {
	contents, denial, err := dsql.GetTopicContents(
		ctx, s.pool, s.caller(req), in.Id)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot read the topic: %w", err)
	}
	if denial.Reason != "" {
		return errorResult("Unknown topic `%s`.", in.Id), nil, nil
	}

	blocks, ids := buildBlocks(contents, time.Now())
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
		last := findLastId(pages, ids, page)
		footer += fmt.Sprintf(
			" Call `cram_quiz_get_topic` with cursor `%s` for next page.", last)
	}
	return textResult(append(texts, footer)...), nil, nil
}

type topicOut struct {
	Id      string `json:"id"`
	Content string `json:"content"`
}

type attemptOut struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Score    int    `json:"score"`
}

type conceptOut struct {
	Id       string       `json:"id"`
	Content  string       `json:"content"`
	Status   string       `json:"status"`
	Attempts []attemptOut `json:"attempts"`
}

func buildBlocks(
	contents dsql.TopicContents, now time.Time,
) (blocks, ids []string) {
	topic := contents.Topic
	blocks = append(blocks, marshal(struct {
		Topic topicOut `json:"topic"`
	}{topicOut{topic.Slug, topic.Content}}))
	ids = append(ids, "")

	for _, c := range contents.Concepts {
		attempts := contents.Attempts[c.Id]
		out := []attemptOut{}
		for _, a := range attempts {
			out = append(out, attemptOut{a.Question, a.Answer, a.Score})
		}
		blocks = append(blocks, marshal(struct {
			Concept conceptOut `json:"concept"`
		}{conceptOut{c.Slug, c.Content, checkStatus(attempts, now), out}}))
		ids = append(ids, c.Slug)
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

func findLastId(pages [][]string, ids []string, page int) string {
	n := 0
	for i := 0; i <= page; i++ {
		n += len(pages[i])
	}
	return ids[n-1]
}

func pageAfter(pages [][]string, ids []string, cursor string) (int, bool) {
	for page := 0; page+1 < len(pages); page++ {
		if findLastId(pages, ids, page) == cursor {
			return page + 1, true
		}
	}
	return 0, false
}

type recordAttemptIn struct {
	TopicId        string `json:"topic_id"`
	ConceptId      string `json:"concept_id"`
	ConceptContent string `json:"concept_content,omitempty" jsonschema:"One line naming the idea the user has to master. Required when the concept is new."`
	Question       string `json:"question" jsonschema:"What you asked."`
	Answer         string `json:"answer" jsonschema:"What the user said."`
	Score          int    `json:"score"`
}

func (s *store) recordAttempt(
	ctx context.Context, req *mcp.CallToolRequest, in recordAttemptIn,
) (*mcp.CallToolResult, any, error) {
	if in.ConceptId == "" {
		return errorResult("`concept_id` must not be empty."), nil, nil
	}

	now := time.Now()
	recorded, denial, err := dsql.RecordAttempt(ctx, s.pool,
		dsql.NewAttempt{
			UserId:         s.caller(req),
			TopicSlug:      in.TopicId,
			ConceptSlug:    in.ConceptId,
			ConceptContent: in.ConceptContent,
			Question:       in.Question,
			Answer:         in.Answer,
			Score:          in.Score,
		}, now)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot record the attempt: %w", err)
	}
	switch denial.Reason {
	case "":
	case dsql.NoTopic:
		return errorResult(
			"Unknown topic `%s`. Call `cram_topic_upsert` first.",
			in.TopicId), nil, nil
	case dsql.NoConceptContent:
		return errorResult(
			"Concept `%s` is new, so `concept_content` is required.",
			in.ConceptId), nil, nil
	case dsql.ConceptLimit:
		return errorResult("Topic `%s` already holds %d concepts. Call "+
			"`cram_topic_split` to split it into smaller topics.",
			in.TopicId, dsql.MaxConcepts), nil, nil
	default:
		return nil, nil, fmt.Errorf("unhandled refusal: %s", denial.Reason)
	}

	concepts := recorded.Contents.Concepts
	attempts := recorded.Contents.Attempts
	var texts []string
	if checkStatus(attempts[recorded.ConceptId], now) == "mastered" {
		texts = append(texts, fmt.Sprintf(
			"Recorded. Concept `%s` is now mastered. Congratulate the user.",
			in.ConceptId))
	} else {
		texts = append(texts, fmt.Sprintf(
			"Recorded. Concept `%s` is now scheduled.", in.ConceptId))
	}
	switch due, mastered := countDueAndMastered(concepts, attempts, now); {
	case due > 0:
	case mastered == len(concepts):
		texts = append(texts, fmt.Sprintf("Topic `%s` has no due concepts "+
			"remaining and the user has mastered every concept. Can you "+
			"imagine any new concepts for the topic that the user should "+
			"learn? If not, congratulate the user and call "+
			"`cram_topic_delete`.", in.TopicId))
	default:
		texts = append(texts, fmt.Sprintf("Topic `%s` has no due concepts "+
			"right now. Invent a new concept from the topic's content, or "+
			"move to another topic.", in.TopicId))
	}
	texts = append(texts, disputeText)
	return textResult(texts...), nil, nil
}

type updateLastAttemptIn struct {
	TopicId   string `json:"topic_id"`
	ConceptId string `json:"concept_id"`
	Score     int    `json:"score"`
}

func (s *store) updateLastAttempt(
	ctx context.Context, req *mcp.CallToolRequest, in updateLastAttemptIn,
) (*mcp.CallToolResult, any, error) {
	denial, err := dsql.UpdateLastAttemptScore(
		ctx, s.pool, s.caller(req), in.TopicId, in.ConceptId, in.Score)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot update the attempt: %w", err)
	}
	switch denial.Reason {
	case "":
	case dsql.NoTopic:
		return errorResult("Unknown topic `%s`.", in.TopicId), nil, nil
	case dsql.NoConcept:
		return errorResult("Unknown concept `%s`.", in.ConceptId), nil, nil
	case dsql.NoAttempt:
		return errorResult(
			"Concept `%s` has no attempts.", in.ConceptId), nil, nil
	default:
		return nil, nil, fmt.Errorf("unhandled refusal: %s", denial.Reason)
	}
	return textResult("Updated."), nil, nil
}

type topicListIn struct{}

func (s *store) topicList(
	ctx context.Context, req *mcp.CallToolRequest, _ topicListIn,
) (*mcp.CallToolResult, any, error) {
	ids, err := dsql.ListTopicSlugs(ctx, s.pool, s.caller(req))
	if err != nil {
		return nil, nil, fmt.Errorf("cannot list the topics: %w", err)
	}
	if ids == nil {
		ids = []string{}
	}
	return textResult(marshal(struct {
		Topics []string `json:"topics"`
	}{ids})), nil, nil
}

type topicGetIn struct {
	Id string `json:"id"`
}

func (s *store) topicGet(
	ctx context.Context, req *mcp.CallToolRequest, in topicGetIn,
) (*mcp.CallToolResult, any, error) {
	content, denial, err := dsql.GetTopicContent(
		ctx, s.pool, s.caller(req), in.Id)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot read the topic: %w", err)
	}
	if denial.Reason != "" {
		return errorResult("Unknown topic `%s`.", in.Id), nil, nil
	}
	return textResult(marshal(topicOut{in.Id, content})), nil, nil
}

type topicUpsertIn struct {
	Id      string `json:"id"`
	Content string `json:"content"`
}

func (s *store) topicUpsert(
	ctx context.Context, req *mcp.CallToolRequest, in topicUpsertIn,
) (*mcp.CallToolResult, any, error) {
	if in.Id == "" {
		return errorResult("`id` must not be empty."), nil, nil
	}
	if len(in.Content) > maxChars {
		return errorResult("Content too large. Call `cram_topic_split` to "+
			"split `%s` into smaller topics then upsert again.",
			in.Id), nil, nil
	}

	err := dsql.UpsertTopic(ctx, s.pool, s.caller(req), in.Id, in.Content)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot save the topic: %w", err)
	}
	return textResult(fmt.Sprintf("Saved %s.", in.Id)), nil, nil
}

type newTopic struct {
	Topic      string   `json:"topic"`
	Content    string   `json:"content"`
	ConceptIds []string `json:"concept_ids" jsonschema:"Concepts moving to this topic."`
}

type topicSplitIn struct {
	Source    string     `json:"source"`
	NewTopics []newTopic `json:"new_topics"`
}

func (s *store) topicSplit(
	ctx context.Context, req *mcp.CallToolRequest, in topicSplitIn,
) (*mcp.CallToolResult, any, error) {
	if len(in.NewTopics) < 2 {
		return errorResult("A split needs at least two new topics."), nil, nil
	}
	seenTopic := map[string]bool{}
	seenConcept := map[string]bool{}
	var into []dsql.NewTopic
	for _, nt := range in.NewTopics {
		if nt.Topic == "" {
			return errorResult("`topic` must not be empty."), nil, nil
		}
		if seenTopic[nt.Topic] {
			return errorResult("Topic `%s` listed twice.", nt.Topic), nil, nil
		}
		seenTopic[nt.Topic] = true
		if len(nt.Content) > maxChars {
			return errorResult(
				"Content of `%s` too large. Split `%s` into more topics.",
				nt.Topic, in.Source), nil, nil
		}
		for _, slug := range nt.ConceptIds {
			if seenConcept[slug] {
				return errorResult(
					"Concept `%s` assigned to more than one topic.",
					slug), nil, nil
			}
			seenConcept[slug] = true
		}
		into = append(into, dsql.NewTopic{
			Slug:         nt.Topic,
			Content:      nt.Content,
			ConceptSlugs: nt.ConceptIds,
		})
	}

	denial, err := dsql.SplitTopic(ctx, s.pool, s.caller(req), in.Source, into)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot split the topic: %w", err)
	}
	switch denial.Reason {
	case "":
	case dsql.NoTopic:
		return errorResult("Unknown topic `%s`.", in.Source), nil, nil
	case dsql.TopicTaken:
		return errorResult(
			"Topic `%s` already exists.", denial.Slug), nil, nil
	case dsql.ConceptNotInTopic:
		return errorResult("Topic `%s` has no concept `%s`.",
			in.Source, denial.Slug), nil, nil
	case dsql.ConceptUnassigned:
		return errorResult("Concept `%s` is not assigned to any new topic.",
			denial.Slug), nil, nil
	default:
		return nil, nil, fmt.Errorf("unhandled refusal: %s", denial.Reason)
	}

	var names []string
	for _, nt := range in.NewTopics {
		names = append(names, "`"+nt.Topic+"`")
	}
	return textResult(fmt.Sprintf("Split topic `%s` into %s.",
		in.Source, strings.Join(names, ", "))), nil, nil
}

type topicDeleteIn struct {
	Id string `json:"id"`
}

func (s *store) topicDelete(
	ctx context.Context, req *mcp.CallToolRequest, in topicDeleteIn,
) (*mcp.CallToolResult, any, error) {
	denial, err := dsql.DeleteTopic(ctx, s.pool, s.caller(req), in.Id)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot delete the topic: %w", err)
	}
	if denial.Reason != "" {
		return errorResult("Unknown topic `%s`.", in.Id), nil, nil
	}
	return textResult(fmt.Sprintf("Deleted %s.", in.Id)), nil, nil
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

type fooOut struct {
	Id  uuid.UUID `json:"id"`
	Bar string    `json:"bar"`
}

func toFooOut(f dsql.Foo) fooOut {
	return fooOut{f.Id, f.Bar}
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
	s := newStore(pool, localUser)

	handler := cors(mcpHandler(s, log))
	if cfg != nil {
		a := newAuthServer(cfg, pool, log)
		a.routes(mux)
		handler = cors(forwardedAuth(a.requireToken(mcpHandler(s, log))))
	}
	mux.Handle("/mcp", handler)

	mux.HandleFunc("GET /foos", func(w http.ResponseWriter, r *http.Request) {
		foos, err := dsql.ListFoos(r.Context(), pool)
		if err != nil {
			failDB(w, r, log, err)
			return
		}
		out := []fooOut{}
		for _, f := range foos {
			out = append(out, toFooOut(f))
		}
		writeJSON(w, http.StatusOK, out)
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

		f, err := dsql.InsertFoo(r.Context(), pool, in.Bar)
		if err != nil {
			failDB(w, r, log, err)
			return
		}
		writeJSON(w, http.StatusCreated, toFooOut(f))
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
			"MCP endpoint: %s/mcp\n", resolveBase(cfg, r))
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

func resolveBase(cfg *config, r *http.Request) string {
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
	if cfg == nil {
		log.Info("no BASE_URL, running without auth on one shared knowledge base")
	}

	pool, err := dsql.Open(ctx, endpoint)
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
