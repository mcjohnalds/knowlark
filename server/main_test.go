package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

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
	testDB(t)
	ct, st := mcp.NewInMemoryTransports()
	server := newServer(newLogger(io.Discard))
	server.AddReceivingMiddleware(asUser(uuid.NewString()))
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

func call(
	t *testing.T, cs *mcp.ClientSession, name string, args map[string]any,
) *mcp.CallToolResult {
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

func text(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	got := texts(t, res)
	if len(got) != 1 {
		t.Fatalf("want one text block, got %q", got)
	}
	return got[0]
}

func id(t *testing.T, res *mcp.CallToolResult, key string) string {
	t.Helper()
	body := text(t, res)
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	s, ok := m[key].(string)
	if !ok {
		t.Fatalf("result %s has no %s", body, key)
	}
	return s
}

func createTopic(t *testing.T, cs *mcp.ClientSession, content string) string {
	t.Helper()
	return id(t, call(t, cs, "cram_topic_create",
		map[string]any{"content": content}), "topic_id")
}

func createConcept(t *testing.T, cs *mcp.ClientSession, topicId string) string {
	t.Helper()
	return id(t, call(t, cs, "cram_concept_create",
		map[string]any{"topic_id": topicId}), "concept_id")
}

func createAttempt(
	t *testing.T, cs *mcp.ClientSession, conceptId string, score int,
) string {
	t.Helper()
	return id(t, call(t, cs, "cram_attempt_create", map[string]any{
		"concept_id": conceptId,
		"question":   fmt.Sprintf("q%d", score),
		"answer":     "a",
		"score":      score,
	}), "attempt_id")
}

func getTopic(t *testing.T, cs *mcp.ClientSession, topicId string) string {
	t.Helper()
	return text(t, call(t, cs, "cram_topic_get",
		map[string]any{"topic_id": topicId}))
}

func moveAttemptBackInTime(t *testing.T, attemptId string, d time.Duration) {
	t.Helper()
	_, err := db.Exec(context.Background(),
		"UPDATE attempts SET created_at = $1 WHERE id = $2",
		time.Now().Add(-d), attemptId)
	if err != nil {
		t.Fatal(err)
	}
}

func TestQuizSession(t *testing.T) {
	t.Parallel()
	cs := connect(t)

	topicId := createTopic(t, cs, "# Interchange fees\n\nIssuers charge...")

	want := fmt.Sprintf(
		`{"topics":[{"topic_id":%q,"head":"# Interchange fees\n\nIssuers charge..."}]}`,
		topicId)
	if got := text(t, call(t, cs, "cram_topic_list", nil)); got != want {
		t.Errorf("topic list = %s, want %s", got, want)
	}

	want = `{"content":"# Interchange fees\n\nIssuers charge...","concepts":[]}`
	if got := getTopic(t, cs, topicId); got != want {
		t.Errorf("get topic = %s, want %s", got, want)
	}

	conceptId := createConcept(t, cs, topicId)
	want = fmt.Sprintf(
		`{"content":"# Interchange fees\n\nIssuers charge...","concepts":[{"concept_id":%q,"due":true,"attempts":[]}]}`,
		conceptId)
	if got := getTopic(t, cs, topicId); got != want {
		t.Errorf("get topic = %s, want %s", got, want)
	}

	createAttempt(t, cs, conceptId, 40)
	attemptId := createAttempt(t, cs, conceptId, 90)

	want = fmt.Sprintf(
		`{"content":"# Interchange fees\n\nIssuers charge...","concepts":[{"concept_id":%q,"due":false,`+
			`"attempts":[{"question":"q40","answer":"a","score":40},{"question":"q90","answer":"a","score":90}]}]}`,
		conceptId)
	if got := getTopic(t, cs, topicId); got != want {
		t.Errorf("get topic = %s, want %s", got, want)
	}

	if got := text(t, call(t, cs, "cram_attempt_update", map[string]any{
		"attempt_id": attemptId, "score": 30,
	})); got != "Updated." {
		t.Errorf("update attempt = %q", got)
	}
	if got := getTopic(t, cs, topicId); !strings.Contains(got, `"score":30`) {
		t.Errorf("get topic = %s, want the new score", got)
	}
}

func TestConceptFallsDue(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	topicId := createTopic(t, cs, "c")
	conceptId := createConcept(t, cs, topicId)
	attemptId := createAttempt(t, cs, conceptId, 40)

	if got := getTopic(t, cs, topicId); !strings.Contains(got, `"due":false`) {
		t.Errorf("get topic = %s, want a concept that rests", got)
	}

	moveAttemptBackInTime(t, attemptId, 11*time.Minute)
	if got := getTopic(t, cs, topicId); !strings.Contains(got, `"due":true`) {
		t.Errorf("get topic = %s, want a due concept", got)
	}
}

func TestTopicListShowsTheFirst100Characters(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	createTopic(t, cs, strings.Repeat("x", 150))

	want := strings.Repeat("x", 100)
	if got := text(t, call(t, cs, "cram_topic_list", nil)); !strings.Contains(
		got, fmt.Sprintf(`"head":%q}`, want)) {
		t.Errorf("topic list = %s, want %d characters of content", got, 100)
	}
}

func TestTopicUpdate(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	topicId := createTopic(t, cs, "old")

	if got := text(t, call(t, cs, "cram_topic_update", map[string]any{
		"topic_id": topicId, "content": "new",
	})); got != "Updated." {
		t.Errorf("update topic = %q", got)
	}
	if got := getTopic(t, cs, topicId); got != `{"content":"new","concepts":[]}` {
		t.Errorf("get topic = %s", got)
	}
}

func TestTopicDelete(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	topicId := createTopic(t, cs, "c")
	createAttempt(t, cs, createConcept(t, cs, topicId), 90)

	if got := text(t, call(t, cs, "cram_topic_delete",
		map[string]any{"topic_id": topicId})); got != "Deleted." {
		t.Errorf("delete topic = %q", got)
	}
	if got := text(t, call(t, cs, "cram_topic_list", nil)); got != `{"topics":[]}` {
		t.Errorf("topic list = %s", got)
	}

	res := call(t, cs, "cram_topic_delete", map[string]any{"topic_id": topicId})
	if !res.IsError || !strings.Contains(text(t, res), "unknown topic") {
		t.Errorf("want unknown topic error, got %q", text(t, res))
	}
}

func TestConceptDelete(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	topicId := createTopic(t, cs, "c")
	conceptId := createConcept(t, cs, topicId)
	createAttempt(t, cs, conceptId, 90)

	if got := text(t, call(t, cs, "cram_concept_delete",
		map[string]any{"concept_id": conceptId})); got != "Deleted." {
		t.Errorf("delete concept = %q", got)
	}
	if got := getTopic(t, cs, topicId); got != `{"content":"c","concepts":[]}` {
		t.Errorf("get topic = %s", got)
	}

	res := call(t, cs, "cram_concept_delete",
		map[string]any{"concept_id": conceptId})
	if !res.IsError || !strings.Contains(text(t, res), "unknown concept") {
		t.Errorf("want unknown concept error, got %q", text(t, res))
	}
}

func TestUnknownIds(t *testing.T) {
	t.Parallel()
	cs := connect(t)

	cases := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"cram_topic_get", map[string]any{"topic_id": uuid.NewString()}, "unknown topic"},
		{"cram_topic_get", map[string]any{"topic_id": "nope"}, "unknown topic"},
		{"cram_topic_update", map[string]any{"topic_id": uuid.NewString(), "content": "c"}, "unknown topic"},
		{"cram_topic_delete", map[string]any{"topic_id": "nope"}, "unknown topic"},
		{"cram_concept_create", map[string]any{"topic_id": uuid.NewString()}, "unknown topic"},
		{"cram_concept_delete", map[string]any{"concept_id": "nope"}, "unknown concept"},
		{"cram_attempt_create", map[string]any{
			"concept_id": uuid.NewString(), "question": "q", "answer": "a", "score": 50,
		}, "unknown concept"},
		{"cram_attempt_update", map[string]any{"attempt_id": uuid.NewString(), "score": 50}, "unknown attempt"},
	}
	for _, c := range cases {
		res := call(t, cs, c.tool, c.args)
		if !res.IsError || !strings.Contains(text(t, res), c.want) {
			t.Errorf("%s = %q, want %q", c.tool, text(t, res), c.want)
		}
	}
}

func TestScoreOutOfRange(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	res := call(t, cs, "cram_attempt_create", map[string]any{
		"concept_id": uuid.NewString(), "question": "q", "answer": "a", "score": 101,
	})
	if !res.IsError || !strings.Contains(text(t, res), "greater than 100") {
		t.Errorf("want score range error, got %q", text(t, res))
	}
}

func TestQuizPrompt(t *testing.T) {
	t.Parallel()
	res, err := connect(t).GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "cram-quiz"})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Messages[0].Content.(*mcp.TextContent).Text; got != "Quiz me." {
		t.Errorf("prompt = %q", got)
	}
}
