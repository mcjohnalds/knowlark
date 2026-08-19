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
	"github.com/jackc/pgx/v5"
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
		return func(
			ctx context.Context, method string, req mcp.Request,
		) (mcp.Result, error) {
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
	testDSQL(t)
	ct, st := mcp.NewInMemoryTransports()
	server := newServer(newLogger(io.Discard))
	server.AddReceivingMiddleware(asUser(uuid.NewString()))
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	impl := &mcp.Implementation{Name: "test", Version: "v0.0.1"}
	cs, err := mcp.NewClient(impl, nil).Connect(ctx, ct, nil)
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
	res, err := cs.CallTool(
		context.Background(),
		&mcp.CallToolParams{Name: name, Arguments: args},
	)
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

func object(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	body := text(t, res)
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return m
}

func id(t *testing.T, res *mcp.CallToolResult, key string) string {
	t.Helper()
	m := object(t, res)
	s, ok := m[key].(string)
	if !ok {
		t.Fatalf("result %s has no %s", text(t, res), key)
	}
	return s
}

func callToolTopicCreate(
	t *testing.T, cs *mcp.ClientSession, name, content string,
) string {
	t.Helper()
	return id(t, call(t, cs, "topic_create",
		map[string]any{"name": name, "content": content}), "topic_id")
}

func callToolConceptCreate(
	t *testing.T, cs *mcp.ClientSession, topicId, name string,
) string {
	t.Helper()
	return id(t, call(t, cs, "concept_create",
		map[string]any{"topic_id": topicId, "name": name}), "concept_id")
}

func callToolAttemptCreate(
	t *testing.T, cs *mcp.ClientSession, conceptId string, score int,
) string {
	t.Helper()
	return id(t, call(t, cs, "attempt_create", map[string]any{
		"concept_id": conceptId,
		"question":   fmt.Sprintf("q%d", score),
		"score":      score,
	}), "attempt_id")
}

func callToolTopicGet(
	t *testing.T, cs *mcp.ClientSession, topicId string,
) string {
	t.Helper()
	return text(t, call(t, cs, "topic_get",
		map[string]any{"topic_id": topicId}))
}

func callToolTopicExhaust(
	t *testing.T, cs *mcp.ClientSession, topicId, name, content string,
) {
	t.Helper()
	got := text(t, call(t, cs, "topic_update", map[string]any{
		"topic_id":  topicId,
		"name":      name,
		"content":   content,
		"exhausted": true,
	}))
	if got != "Updated." {
		t.Fatalf("update topic = %q", got)
	}
}

func callToolQuizNext(t *testing.T, cs *mcp.ClientSession) string {
	t.Helper()
	return text(t, call(t, cs, "quiz_next", nil))
}

func setAttemptTime(t *testing.T, attemptId string, at time.Time) {
	t.Helper()
	_, err := dsqlPool.Exec(context.Background(), `
		UPDATE attempts SET created_at = @created_at WHERE id = @id
	`, pgx.NamedArgs{
		"created_at": at,
		"id":         attemptId,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestQuizSession(t *testing.T) {
	t.Parallel()
	cs := connect(t)

	want := formatInstruction(instructionNoTopics)
	if got := callToolQuizNext(t, cs); got != want {
		t.Errorf("quiz next = %q, want the no topics instruction", got)
	}

	topicId := callToolTopicCreate(
		t, cs, "Interchange fees", "# Interchange fees\n\nIssuers charge...")

	want = fmt.Sprintf(
		`{"topics":[{"topic_id":%q,"name":"Interchange fees"}]}`, topicId)
	if got := text(t, call(t, cs, "topic_list", nil)); got != want {
		t.Errorf("topic list = %s, want %s", got, want)
	}

	want = fmt.Sprintf(
		`{"topic_id":%q,"name":"Interchange fees",`+
			`"content":"# Interchange fees\n\nIssuers charge...",`+
			`"exhausted":false}`,
		topicId)
	if got := callToolTopicGet(t, cs, topicId); got != want {
		t.Errorf("get topic = %s, want %s", got, want)
	}

	want = formatInstruction(instructionNewConcept, "$topic_id", topicId)
	if got := callToolQuizNext(t, cs); got != want {
		t.Errorf("quiz next = %q, want %q", got, want)
	}

	conceptId := callToolConceptCreate(t, cs, topicId, "Who pays the fee")
	want = fmt.Sprintf(
		`{"concepts":[{"concept_id":%q,"name":"Who pays the fee"}]}`, conceptId)
	if got := text(t, call(t, cs, "concept_list",
		map[string]any{"topic_id": topicId})); got != want {
		t.Errorf("concept list = %s, want %s", got, want)
	}

	want = fmt.Sprintf(
		`{"concept_id":%q,"topic_id":%q,"name":"Who pays the fee"}`,
		conceptId, topicId)
	if got := text(t, call(t, cs, "concept_get",
		map[string]any{"concept_id": conceptId})); got != want {
		t.Errorf("get concept = %s, want %s", got, want)
	}

	want = formatInstruction(instructionDueConcept,
		"$topic_id", topicId, "$concept_id", conceptId)
	if got := callToolQuizNext(t, cs); got != want {
		t.Errorf("quiz next = %q, want %q", got, want)
	}

	firstId := callToolAttemptCreate(t, cs, conceptId, 40)
	attemptId := callToolAttemptCreate(t, cs, conceptId, 90)

	want = fmt.Sprintf(
		`{"attempts":[{"attempt_id":%q,"question":"q40"},`+
			`{"attempt_id":%q,"question":"q90"}]}`,
		firstId, attemptId)
	if got := text(t, call(t, cs, "attempt_list",
		map[string]any{"concept_id": conceptId})); got != want {
		t.Errorf("attempt list = %s, want %s", got, want)
	}

	if got := text(t, call(t, cs, "attempt_update", map[string]any{
		"attempt_id": attemptId, "score": 30,
	})); got != "Updated." {
		t.Errorf("update attempt = %q", got)
	}

	want = formatInstruction(instructionDueConcept,
		"$topic_id", topicId, "$concept_id", conceptId)
	if got := callToolQuizNext(t, cs); got != want {
		t.Errorf("quiz next = %q, want the failed concept again", got)
	}
}

func TestQuizNextPicksTheMostOverdueConcept(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	topicId := callToolTopicCreate(t, cs, "t", "c")

	recentId := callToolConceptCreate(t, cs, topicId, "recent")
	setAttemptTime(t, callToolAttemptCreate(t, cs, recentId, 90),
		time.Now().Add(-25*time.Hour))

	staleId := callToolConceptCreate(t, cs, topicId, "stale")
	setAttemptTime(t, callToolAttemptCreate(t, cs, staleId, 90),
		time.Now().Add(-100*time.Hour))

	want := formatInstruction(instructionDueConcept,
		"$topic_id", topicId, "$concept_id", staleId)
	if got := callToolQuizNext(t, cs); got != want {
		t.Errorf("quiz next = %q, want the stale concept %s", got, staleId)
	}
}

func TestQuizNextOffersAnotherTopic(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	firstId := callToolTopicCreate(t, cs, "first", "c")
	secondId := callToolTopicCreate(t, cs, "second", "c")

	offered, other := firstId, secondId
	if !strings.Contains(callToolQuizNext(t, cs), firstId) {
		offered, other = secondId, firstId
	}
	callToolTopicExhaust(t, cs, offered, "t", "c")

	want := formatInstruction(instructionNewConcept, "$topic_id", other)
	if got := callToolQuizNext(t, cs); got != want {
		t.Errorf("quiz next = %q, want the other topic %s", got, other)
	}
}

func TestQuizNextCongratulates(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	topicId := callToolTopicCreate(t, cs, "t", "c")
	conceptId := callToolConceptCreate(t, cs, topicId, "n")
	callToolAttemptCreate(t, cs, conceptId, 90)
	callToolTopicExhaust(t, cs, topicId, "t", "c")

	want := formatInstruction(instructionResting)
	if got := callToolQuizNext(t, cs); got != want {
		t.Errorf("quiz next = %q, want %q", got, want)
	}
}

func TestQuizNextWithNothingToStudy(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	topicId := callToolTopicCreate(t, cs, "t", "c")
	callToolTopicExhaust(t, cs, topicId, "t", "c")

	want := formatInstruction(instructionResting)
	if got := callToolQuizNext(t, cs); got != want {
		t.Errorf("quiz next = %q, want the resting instruction", got)
	}
}

func TestConceptFallsDue(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	topicId := callToolTopicCreate(t, cs, "t", "c")
	conceptId := callToolConceptCreate(t, cs, topicId, "n")
	callToolAttemptCreate(t, cs, conceptId, 40)
	callToolTopicExhaust(t, cs, topicId, "t", "c")

	want := formatInstruction(instructionDueConcept,
		"$topic_id", topicId, "$concept_id", conceptId)
	if got := callToolQuizNext(t, cs); got != want {
		t.Errorf("quiz next = %q, want a concept that stays due", got)
	}

	attemptId := callToolAttemptCreate(t, cs, conceptId, 90)

	resting := formatInstruction(instructionResting)
	if got := callToolQuizNext(t, cs); got != resting {
		t.Errorf("quiz next = %q, want a concept that rests", got)
	}

	setAttemptTime(t, attemptId, time.Now().Add(-25*time.Hour))
	if got := callToolQuizNext(t, cs); got != want {
		t.Errorf("quiz next = %q, want a due concept", got)
	}
}

func TestTopicUpdate(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	topicId := callToolTopicCreate(t, cs, "old name", "old")

	if got := text(t, call(t, cs, "topic_update", map[string]any{
		"topic_id":  topicId,
		"name":      "new name",
		"content":   "new",
		"exhausted": true,
	})); got != "Updated." {
		t.Errorf("update topic = %q", got)
	}
	want := fmt.Sprintf(
		`{"topic_id":%q,"name":"new name","content":"new","exhausted":true}`,
		topicId)
	if got := callToolTopicGet(t, cs, topicId); got != want {
		t.Errorf("get topic = %s, want %s", got, want)
	}
}

func TestTopicDelete(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	topicId := callToolTopicCreate(t, cs, "t", "c")
	conceptId := callToolConceptCreate(t, cs, topicId, "n")
	callToolAttemptCreate(t, cs, conceptId, 90)

	if got := text(t, call(t, cs, "topic_delete",
		map[string]any{"topic_id": topicId})); got != "Deleted." {
		t.Errorf("delete topic = %q", got)
	}
	if got := text(t, call(t, cs, "topic_list", nil)); got != `{"topics":[]}` {
		t.Errorf("topic list = %s", got)
	}

	res := call(t, cs, "topic_delete", map[string]any{"topic_id": topicId})
	if !res.IsError || !strings.Contains(text(t, res), "unknown topic") {
		t.Errorf("want unknown topic error, got %q", text(t, res))
	}
}

func TestConceptUpdate(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	topicId := callToolTopicCreate(t, cs, "t", "c")
	conceptId := callToolConceptCreate(t, cs, topicId, "old name")

	if got := text(t, call(t, cs, "concept_update", map[string]any{
		"concept_id": conceptId, "name": "new name",
	})); got != "Updated." {
		t.Errorf("update concept = %q", got)
	}
	want := fmt.Sprintf(
		`{"concept_id":%q,"topic_id":%q,"name":"new name"}`, conceptId, topicId)
	if got := text(t, call(t, cs, "concept_get",
		map[string]any{"concept_id": conceptId})); got != want {
		t.Errorf("get concept = %s, want %s", got, want)
	}
}

func TestConceptDelete(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	topicId := callToolTopicCreate(t, cs, "t", "c")
	conceptId := callToolConceptCreate(t, cs, topicId, "n")
	callToolAttemptCreate(t, cs, conceptId, 90)

	if got := text(t, call(t, cs, "concept_delete",
		map[string]any{"concept_id": conceptId})); got != "Deleted." {
		t.Errorf("delete concept = %q", got)
	}
	if got := text(t, call(t, cs, "concept_list",
		map[string]any{"topic_id": topicId})); got != `{"concepts":[]}` {
		t.Errorf("concept list = %s", got)
	}

	res := call(t, cs, "concept_delete",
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
		{
			"topic_get",
			map[string]any{"topic_id": uuid.NewString()},
			"unknown topic",
		},
		{"topic_get", map[string]any{"topic_id": "nope"}, "unknown topic"},
		{
			"topic_update",
			map[string]any{
				"topic_id":  uuid.NewString(),
				"name":      "n",
				"content":   "c",
				"exhausted": false,
			},
			"unknown topic",
		},
		{"topic_delete", map[string]any{"topic_id": "nope"}, "unknown topic"},
		{
			"concept_create",
			map[string]any{"topic_id": uuid.NewString(), "name": "n"},
			"unknown topic",
		},
		{
			"concept_list",
			map[string]any{"topic_id": uuid.NewString()},
			"unknown topic",
		},
		{
			"concept_get",
			map[string]any{"concept_id": uuid.NewString()},
			"unknown concept",
		},
		{
			"concept_update",
			map[string]any{"concept_id": uuid.NewString(), "name": "n"},
			"unknown concept",
		},
		{
			"concept_delete",
			map[string]any{"concept_id": "nope"},
			"unknown concept",
		},
		{
			"attempt_create",
			map[string]any{
				"concept_id": uuid.NewString(),
				"question":   "q",
				"score":      50,
			},
			"unknown concept",
		},
		{
			"attempt_list",
			map[string]any{"concept_id": uuid.NewString()},
			"unknown concept",
		},
		{
			"attempt_update",
			map[string]any{"attempt_id": uuid.NewString(), "score": 50},
			"unknown attempt",
		},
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
	res := call(t, cs, "attempt_create", map[string]any{
		"concept_id": uuid.NewString(),
		"question":   "q",
		"score":      101,
	})
	if !res.IsError || !strings.Contains(text(t, res), "greater than 100") {
		t.Errorf("want score range error, got %q", text(t, res))
	}
}
