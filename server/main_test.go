package main

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mcjohnalds/cram-mcp/server/dsql"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type testUser struct {
	userId string
	req    *mcp.CallToolRequest
}

func newTestUser(t *testing.T) *testUser {
	t.Helper()
	testDB(t)
	userId := uuid.NewString()
	return &testUser{userId: userId, req: callerReq(userId)}
}

func callerReq(userId string) *mcp.CallToolRequest {
	return &mcp.CallToolRequest{
		Extra: &mcp.RequestExtra{TokenInfo: &sdkauth.TokenInfo{UserID: userId}},
	}
}

func asUser(userId string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if r, ok := req.(*mcp.CallToolRequest); ok {
				r.Extra = callerReq(userId).Extra
			}
			return next(ctx, method, req)
		}
	}
}

func connect(t *testing.T) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	s := newTestUser(t)
	server := newServer(newLogger(io.Discard))
	server.AddReceivingMiddleware(asUser(s.userId))
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0.0.1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cs.Close()
		ss.Close()
	})
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

func texts(t *testing.T, res *mcp.CallToolResult) []string {
	t.Helper()
	var out []string
	for _, c := range res.Content {
		tc, ok := c.(*mcp.TextContent)
		if !ok {
			t.Fatalf("want text content, got %T", c)
		}
		out = append(out, tc.Text)
	}
	return out
}

func TestQuizSession(t *testing.T) {
	t.Parallel()
	cs := connect(t)

	call(t, cs, "cram_topic_upsert", map[string]any{
		"id":      "interchange-fees",
		"content": "# Interchange fees\n\nIssuers charge...",
	})

	if got := texts(t, call(t, cs, "cram_topic_list", nil))[0]; got != `{"topics":["interchange-fees"]}` {
		t.Errorf("topic list = %s", got)
	}

	got := texts(t, call(t, cs, "cram_quiz_get_topic", map[string]any{"id": "interchange-fees"}))
	want := []string{
		`{"topic":{"id":"interchange-fees","content":"# Interchange fees\n\nIssuers charge..."}}`,
		"Page 1 of 1.",
	}
	if !slices.Equal(got, want) {
		t.Errorf("get topic = %q, want %q", got, want)
	}

	got = texts(t, call(t, cs, "cram_quiz_record_attempt", map[string]any{
		"topic_id":        "interchange-fees",
		"concept_id":      "cross-border-surcharge",
		"concept_content": "Cross border adds a surcharge",
		"question":        "Why does a cross border sale cost the merchant more?",
		"answer":          "Because of currency conversion I think",
		"score":           40,
	}))
	if got[0] != "Recorded. Concept `cross-border-surcharge` is now scheduled." {
		t.Errorf("record attempt = %q", got[0])
	}
	if !strings.Contains(got[1], "no due concepts right now") {
		t.Errorf("want nothing due message, got %q", got[1])
	}

	got = texts(t, call(t, cs, "cram_quiz_record_attempt", map[string]any{
		"topic_id":   "interchange-fees",
		"concept_id": "cross-border-surcharge",
		"question":   "Which party sets the cross border surcharge?",
		"answer":     "The card network",
		"score":      90,
	}))
	if got[0] != "Recorded. Concept `cross-border-surcharge` is now mastered. Congratulate the user." {
		t.Errorf("record attempt = %q", got[0])
	}
	if !strings.Contains(got[1], "has no due concepts remaining") {
		t.Errorf("want no due concepts message, got %q", got[1])
	}

	got = texts(t, call(t, cs, "cram_quiz_get_topic", map[string]any{"id": "interchange-fees"}))
	if !strings.Contains(got[1], `"status":"mastered"`) {
		t.Errorf("want mastered concept, got %q", got[1])
	}
	if !strings.Contains(got[1], `"score":40`) || !strings.Contains(got[1], `"score":90`) {
		t.Errorf("want both attempts, got %q", got[1])
	}
}

func TestRecordAttemptErrors(t *testing.T) {
	t.Parallel()
	cs := connect(t)

	res := call(t, cs, "cram_quiz_record_attempt", map[string]any{
		"topic_id": "nope", "concept_id": "c", "question": "q", "answer": "a", "score": 50,
	})
	if !res.IsError || !strings.Contains(texts(t, res)[0], "Unknown topic") {
		t.Errorf("want unknown topic error, got %q", texts(t, res))
	}

	call(t, cs, "cram_topic_upsert", map[string]any{"id": "t", "content": "c"})
	res = call(t, cs, "cram_quiz_record_attempt", map[string]any{
		"topic_id": "t", "concept_id": "new", "question": "q", "answer": "a", "score": 50,
	})
	if !res.IsError || !strings.Contains(texts(t, res)[0], "`concept_content` is required") {
		t.Errorf("want missing content error, got %q", texts(t, res))
	}

	res = call(t, cs, "cram_quiz_record_attempt", map[string]any{
		"topic_id": "t", "concept_id": "c", "concept_content": "x",
		"question": "q", "answer": "a", "score": 101,
	})
	if !res.IsError || !strings.Contains(texts(t, res)[0], "greater than 100") {
		t.Errorf("want score range error, got %q", texts(t, res))
	}
}

func TestUpdateLastAttempt(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	call(t, cs, "cram_topic_upsert", map[string]any{"id": "t", "content": "c"})

	res := call(t, cs, "cram_quiz_update_last_attempt", map[string]any{
		"topic_id": "t", "concept_id": "c", "score": 70,
	})
	if !res.IsError || !strings.Contains(texts(t, res)[0], "Unknown concept") {
		t.Errorf("want unknown concept error, got %q", texts(t, res))
	}

	call(t, cs, "cram_quiz_record_attempt", map[string]any{
		"topic_id": "t", "concept_id": "c", "concept_content": "x",
		"question": "q", "answer": "a", "score": 90,
	})
	if got := texts(t, call(t, cs, "cram_quiz_update_last_attempt", map[string]any{
		"topic_id": "t", "concept_id": "c", "score": 30,
	}))[0]; got != "Updated." {
		t.Errorf("update = %q", got)
	}

	got := texts(t, call(t, cs, "cram_quiz_get_topic", map[string]any{"id": "t"}))
	if !strings.Contains(got[1], `"status":"scheduled"`) || !strings.Contains(got[1], `"score":30`) {
		t.Errorf("want rescored concept, got %q", got[1])
	}
}

func TestTopicSplit(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	call(t, cs, "cram_topic_upsert", map[string]any{"id": "src", "content": "c"})
	for _, id := range []string{"a", "b"} {
		call(t, cs, "cram_quiz_record_attempt", map[string]any{
			"topic_id": "src", "concept_id": id, "concept_content": id,
			"question": "q", "answer": "a", "score": 50,
		})
	}

	res := call(t, cs, "cram_topic_split", map[string]any{
		"source": "src",
		"new_topics": []any{
			map[string]any{"topic": "one", "content": "1", "concept_ids": []any{"a"}},
			map[string]any{"topic": "two", "content": "2", "concept_ids": []any{}},
		},
	})
	if !res.IsError || !strings.Contains(texts(t, res)[0], "not assigned") {
		t.Errorf("want unassigned concept error, got %q", texts(t, res))
	}

	got := texts(t, call(t, cs, "cram_topic_split", map[string]any{
		"source": "src",
		"new_topics": []any{
			map[string]any{"topic": "one", "content": "1", "concept_ids": []any{"a"}},
			map[string]any{"topic": "two", "content": "2", "concept_ids": []any{"b"}},
		},
	}))[0]
	if got != "Split topic `src` into `one`, `two`." {
		t.Errorf("split = %q", got)
	}
	if got := texts(t, call(t, cs, "cram_topic_list", nil))[0]; got != `{"topics":["one","two"]}` {
		t.Errorf("topic list = %s", got)
	}
	if got := texts(t, call(t, cs, "cram_quiz_get_topic", map[string]any{"id": "two"}))[1]; !strings.Contains(got, `"id":"b"`) {
		t.Errorf("want concept b in topic two, got %q", got)
	}
}

func TestTopicDelete(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	call(t, cs, "cram_topic_upsert", map[string]any{"id": "t", "content": "c"})
	call(t, cs, "cram_quiz_record_attempt", map[string]any{
		"topic_id": "t", "concept_id": "c", "concept_content": "x",
		"question": "q", "answer": "a", "score": 90,
	})

	if got := texts(t, call(t, cs, "cram_topic_delete", map[string]any{"id": "t"}))[0]; got != "Deleted t." {
		t.Errorf("delete = %q", got)
	}
	if got := texts(t, call(t, cs, "cram_topic_list", nil))[0]; got != `{"topics":[]}` {
		t.Errorf("topic list = %s", got)
	}

	res := call(t, cs, "cram_topic_delete", map[string]any{"id": "t"})
	if !res.IsError || !strings.Contains(texts(t, res)[0], "Unknown topic") {
		t.Errorf("want unknown topic error, got %q", texts(t, res))
	}
}

func TestUpsertTooLarge(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	res := call(t, cs, "cram_topic_upsert", map[string]any{
		"id":      "big",
		"content": strings.Repeat("x", maxChars+1),
	})
	if !res.IsError || !strings.Contains(texts(t, res)[0], "Call `cram_topic_split`") {
		t.Errorf("want split advice, got %q", texts(t, res))
	}
}

var footerCursor = regexp.MustCompile("cursor `([^`]+)`")

func TestArgumentsTooLarge(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	call(t, cs, "cram_topic_upsert", map[string]any{"id": "t", "content": "c"})

	res := call(t, cs, "cram_quiz_get_topic", map[string]any{
		"id": "t", "cursor": strings.Repeat("x", maxChars),
	})
	if !res.IsError || !strings.Contains(texts(t, res)[0], "Tool call too large") {
		t.Errorf("want a size error, got %q", texts(t, res))
	}
}

func TestLargeResultIsTruncated(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	call(t, cs, "cram_topic_upsert", map[string]any{
		"id": "t", "content": strings.Repeat("x", maxChars),
	})

	got := texts(t, call(t, cs, "cram_topic_get", map[string]any{"id": "t"}))[0]
	if len(got) > maxChars {
		t.Errorf("result is %d characters, want at most %d", len(got), maxChars)
	}
	if !strings.HasSuffix(got, "\n[truncated]") {
		t.Errorf("result does not end in the truncation marker: %q", got[len(got)-20:])
	}
}

func TestGetTopicPagination(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	call(t, cs, "cram_topic_upsert", map[string]any{"id": "t", "content": "c"})
	ids := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"}
	for _, id := range ids {
		call(t, cs, "cram_quiz_record_attempt", map[string]any{
			"topic_id": "t", "concept_id": id, "concept_content": strings.Repeat("x", 5000),
			"question": "q", "answer": "a", "score": 50,
		})
	}

	var blocks []string
	cursor := ""
	pages := 0
	for {
		pages++
		if pages > len(ids) {
			t.Fatal("pagination never ran out of pages")
		}
		args := map[string]any{"id": "t"}
		if cursor != "" {
			args["cursor"] = cursor
		}
		got := texts(t, call(t, cs, "cram_quiz_get_topic", args))
		footer := got[len(got)-1]
		if want := fmt.Sprintf("Page %d of ", pages); !strings.HasPrefix(footer, want) {
			t.Fatalf("footer = %q, want it to start with %q", footer, want)
		}
		blocks = append(blocks, got[:len(got)-1]...)
		m := footerCursor.FindStringSubmatch(footer)
		if m == nil {
			break
		}
		cursor = m[1]
	}

	if pages < 2 {
		t.Errorf("%d blocks fit on %d page, want more than one page", len(blocks), pages)
	}
	if len(blocks) != len(ids)+1 {
		t.Errorf("saw %d blocks, want %d", len(blocks), len(ids)+1)
	}
	if !strings.HasPrefix(blocks[0], `{"topic":`) {
		t.Errorf("first block = %q, want the topic", blocks[0])
	}
	for _, b := range blocks[1:] {
		if !strings.HasPrefix(b, `{"concept":`) {
			t.Errorf("block = %q, want a concept", b)
		}
	}

	res := call(t, cs, "cram_quiz_get_topic", map[string]any{"id": "t", "cursor": "nope"})
	if !res.IsError || !strings.Contains(texts(t, res)[0], "Unknown cursor") {
		t.Errorf("want unknown cursor error, got %q", texts(t, res))
	}
}

func TestQuizPrompt(t *testing.T) {
	t.Parallel()
	res, err := connect(t).GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "cram-quiz"})
	if err != nil {
		t.Fatal(err)
	}
	got := res.Messages[0].Content.(*mcp.TextContent).Text
	if got != "Quiz me. Call `cram_quiz_help` if you haven't already." {
		t.Errorf("prompt = %q", got)
	}
}

func upsert(t *testing.T, s *testUser, id, content string) {
	t.Helper()
	if _, _, err := topicUpsert(context.Background(), s.req,
		topicUpsertIn{Id: id, Content: content}); err != nil {
		t.Fatal(err)
	}
}

func record(t *testing.T, s *testUser, in recordAttemptIn) []string {
	t.Helper()
	res, _, err := recordAttempt(context.Background(), s.req, in)
	if err != nil {
		t.Fatal(err)
	}
	return texts(t, res)
}

func getTopicContents(
	t *testing.T, s *testUser, topicSlug string,
) dsql.TopicContents {
	t.Helper()
	contents, denial, err := dsql.GetTopicContents(context.Background(),
		db, s.userId, topicSlug)
	if err != nil {
		t.Fatal(err)
	}
	if denial.Reason != "" {
		t.Fatalf("topic %s: %s", topicSlug, denial.Reason)
	}
	return contents
}

func listAttempts(
	t *testing.T, s *testUser, topicSlug, conceptSlug string,
) []dsql.Attempt {
	t.Helper()
	contents := getTopicContents(t, s, topicSlug)
	for _, c := range contents.Concepts {
		if c.Slug == conceptSlug {
			return contents.Attempts[c.Id]
		}
	}
	t.Fatalf("topic %s has no concept %s", topicSlug, conceptSlug)
	return nil
}

func moveAttemptBackInTime(
	t *testing.T, s *testUser, a dsql.Attempt, d time.Duration,
) {
	t.Helper()
	_, err := db.Exec(context.Background(),
		"UPDATE attempts SET created_at = $1 WHERE id = $2",
		a.CreatedAt.Add(-d), a.Id)
	if err != nil {
		t.Fatal(err)
	}
}

func TestRecordAttemptRetry(t *testing.T) {
	t.Parallel()
	s := newTestUser(t)
	upsert(t, s, "t", "c")
	in := recordAttemptIn{
		TopicId: "t", ConceptId: "c", ConceptContent: "x",
		Question: "q", Answer: "a", Score: 90,
	}

	first := record(t, s, in)
	before := listAttempts(t, s, "t", "c")

	second := record(t, s, in)
	after := listAttempts(t, s, "t", "c")
	if !slices.Equal(first, second) {
		t.Errorf("retry = %q, want %q", second, first)
	}
	if len(after) != 1 {
		t.Errorf("retry stored %d attempts, want 1", len(after))
	}
	if countPassStreak(after) != countPassStreak(before) {
		t.Errorf("retry set the streak to %d, want %d",
			countPassStreak(after), countPassStreak(before))
	}
	if !calcDueAt(after).Equal(calcDueAt(before)) {
		t.Errorf("retry set the due date to %v, want %v",
			calcDueAt(after), calcDueAt(before))
	}

	in.Score = 40
	record(t, s, in)
	if got := listAttempts(t, s, "t", "c"); len(got) != 2 {
		t.Errorf("a new score stored %d attempts, want 2", len(got))
	}
}

func TestOldAttemptsFallOff(t *testing.T) {
	t.Parallel()
	s := newTestUser(t)
	upsert(t, s, "t", "c")

	for i := range dsql.MaxAttempts + 1 {
		record(t, s, recordAttemptIn{
			TopicId: "t", ConceptId: "c", ConceptContent: "x",
			Question: fmt.Sprintf("q%d", i), Answer: "a", Score: 90,
		})
	}

	got := listAttempts(t, s, "t", "c")
	if len(got) != dsql.MaxAttempts {
		t.Fatalf("kept %d attempts, want %d", len(got), dsql.MaxAttempts)
	}
	if got[0].Question != "q1" {
		t.Errorf("oldest attempt = %q, want q1", got[0].Question)
	}
}

func insertConcepts(t *testing.T, s *testUser, topicId string, n int) {
	t.Helper()
	var sql strings.Builder
	sql.WriteString("INSERT INTO concepts (id, topic_id, slug, content) VALUES ")
	args := []any{}
	for i := range n {
		if i > 0 {
			sql.WriteString(", ")
		}
		fmt.Fprintf(&sql, "($%d, $%d, $%d, 'x')",
			len(args)+1, len(args)+2, len(args)+3)
		args = append(args, uuid.NewString(), topicId,
			fmt.Sprintf("c%03d", i))
	}
	_, err := db.Exec(context.Background(), sql.String(), args...)
	if err != nil {
		t.Fatal(err)
	}
}

func TestConceptLimit(t *testing.T) {
	t.Parallel()
	s := newTestUser(t)
	upsert(t, s, "t", "c")

	insertConcepts(t, s, getTopicContents(t, s, "t").Topic.Id,
		dsql.MaxConcepts)

	got := record(t, s, recordAttemptIn{
		TopicId: "t", ConceptId: "over", ConceptContent: "x",
		Question: "q", Answer: "a", Score: 90,
	})
	if !strings.Contains(got[0], "already holds 100 concepts") {
		t.Errorf("record = %q, want the concept limit", got[0])
	}

	got = record(t, s, recordAttemptIn{
		TopicId: "t", ConceptId: "c001", Question: "q", Answer: "a", Score: 90,
	})
	if !strings.HasPrefix(got[0], "Recorded.") {
		t.Errorf("record on a known concept = %q", got[0])
	}
}

func TestRetryWindow(t *testing.T) {
	t.Parallel()
	s := newTestUser(t)
	upsert(t, s, "t", "c")
	in := recordAttemptIn{
		TopicId: "t", ConceptId: "c", ConceptContent: "x",
		Question: "q", Answer: "a", Score: 90,
	}

	record(t, s, in)
	record(t, s, recordAttemptIn{
		TopicId: "t", ConceptId: "c",
		Question: "q2", Answer: "a2", Score: 50,
	})

	record(t, s, in)
	got := listAttempts(t, s, "t", "c")
	if len(got) != 2 {
		t.Fatalf("an older match stored %d attempts, want 2", len(got))
	}

	moveAttemptBackInTime(t, s, got[0], dsql.RetryWindow)
	record(t, s, in)
	if got := listAttempts(t, s, "t", "c"); len(got) != 3 {
		t.Errorf("a match outside the window stored %d attempts, want 3",
			len(got))
	}
}
