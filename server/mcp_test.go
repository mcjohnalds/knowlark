package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type toolCase struct {
	tool string
	args map[string]any
	want string
}

func asUser(userId string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(
			ctx context.Context, method string, req mcp.Request,
		) (mcp.Result, error) {
			if r, ok := req.(*mcp.CallToolRequest); ok {
				r.Extra = &mcp.RequestExtra{
					TokenInfo: &sdkauth.TokenInfo{UserID: userId},
				}
			}
			return next(ctx, method, req)
		}
	}
}

func connectTestMCP(t *testing.T) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	server := newMCPServer(testDSQL(t), newLogger(io.Discard))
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

func callTool(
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

func resultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) != 1 {
		t.Fatalf("want one content block, got %d", len(res.Content))
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("want text content, got %T", res.Content[0])
	}
	return tc.Text
}

func resultId(t *testing.T, res *mcp.CallToolResult, key string) string {
	t.Helper()
	body := resultText(t, res)
	var m map[string]string
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	if m[key] == "" {
		t.Fatalf("result %s has no %s", body, key)
	}
	return m[key]
}

func expectToolError(t *testing.T, cs *mcp.ClientSession, c toolCase) {
	t.Helper()
	res := callTool(t, cs, c.tool, c.args)
	got := resultText(t, res)
	if !res.IsError || !strings.Contains(got, c.want) {
		t.Errorf("%s = %q, want an error containing %q", c.tool, got, c.want)
	}
}

func countRows(t *testing.T, table, column, value string) int {
	t.Helper()
	sql := fmt.Sprintf(
		"SELECT count(*) FROM %s WHERE %s = @value", table, column)
	n, err := withDSQLTransactionResult(
		context.Background(), testDSQL(t),
		func(ctx context.Context, tx pgx.Tx) (int, error) {
			return queryExactlyOneRow[int](ctx, tx, sql,
				pgx.NamedArgs{"value": value})
		})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func createTestTopic(
	t *testing.T, cs *mcp.ClientSession, name, content string,
) string {
	t.Helper()
	return resultId(t, callTool(t, cs, "topic_create",
		map[string]any{"name": name, "content": content}), "topic_id")
}

func createTestConcept(
	t *testing.T, cs *mcp.ClientSession, topicId, name string,
) string {
	t.Helper()
	return resultId(t, callTool(t, cs, "concept_create",
		map[string]any{"topic_id": topicId, "name": name}), "concept_id")
}

func createTestAttempt(
	t *testing.T, cs *mcp.ClientSession, conceptId string, score int,
) string {
	t.Helper()
	return resultId(t, callTool(t, cs, "attempt_create", map[string]any{
		"concept_id": conceptId,
		"question":   fmt.Sprintf("q%d", score),
		"score":      score,
	}), "attempt_id")
}

func getTestTopic(
	t *testing.T, cs *mcp.ClientSession, topicId string,
) string {
	t.Helper()
	return resultText(t, callTool(t, cs, "topic_get",
		map[string]any{"topic_id": topicId}))
}

func exhaustTopic(t *testing.T, cs *mcp.ClientSession, topicId string) {
	t.Helper()
	callTool(t, cs, "topic_update", map[string]any{
		"topic_id":  topicId,
		"name":      "t",
		"content":   "c",
		"exhausted": true,
	})
}

func quizNext(t *testing.T, cs *mcp.ClientSession) string {
	t.Helper()
	got := resultText(t, callTool(t, cs, "quiz_next", nil))
	if strings.ContainsAny(got, "$~") {
		t.Fatalf("quiz next did not format the instruction: %q", got)
	}
	return got
}

func setAttemptTime(t *testing.T, attemptId string, at time.Time) {
	t.Helper()
	err := executeDSQLWithRetry(context.Background(), testDSQL(t), `
		UPDATE attempts SET created_at = @created_at WHERE id = @id
	`, pgx.NamedArgs{
		"created_at": at,
		"id":         attemptId,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func unknownIdCases(topicId, conceptId, attemptId string) []toolCase {
	return []toolCase{
		{
			"topic_get",
			map[string]any{"topic_id": topicId},
			"unknown topic",
		},
		{
			"topic_update",
			map[string]any{
				"topic_id":  topicId,
				"name":      "n",
				"content":   "c",
				"exhausted": false,
			},
			"unknown topic",
		},
		{
			"topic_delete",
			map[string]any{"topic_id": topicId},
			"unknown topic",
		},
		{
			"concept_create",
			map[string]any{"topic_id": topicId, "name": "n"},
			"unknown topic",
		},
		{
			"concept_list",
			map[string]any{"topic_id": topicId},
			"unknown topic",
		},
		{
			"concept_get",
			map[string]any{"concept_id": conceptId},
			"unknown concept",
		},
		{
			"concept_update",
			map[string]any{"concept_id": conceptId, "name": "n"},
			"unknown concept",
		},
		{
			"concept_delete",
			map[string]any{"concept_id": conceptId},
			"unknown concept",
		},
		{
			"attempt_create",
			map[string]any{
				"concept_id": conceptId,
				"question":   "q",
				"score":      50,
			},
			"unknown concept",
		},
		{
			"attempt_list",
			map[string]any{"concept_id": conceptId},
			"unknown concept",
		},
		{
			"attempt_update",
			map[string]any{"attempt_id": attemptId, "score": 50},
			"unknown attempt",
		},
	}
}

func TestFormatInstruction(t *testing.T) {
	t.Parallel()
	in := "\n  Call ~concept_get({\"concept_id\": \"$concept_id\"})~.\n"
	want := "Call `concept_get({\"concept_id\": \"abc\"})`."
	if got := formatInstruction(in, "$concept_id", "abc"); got != want {
		t.Errorf("format instruction = %q, want %q", got, want)
	}
}

func TestConceptDueDate(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	conceptId := uuid.New()
	cases := []struct {
		name   string
		scores []int
		want   time.Duration
	}{
		{"never attempted", nil, 0},
		{"failed", []int{40}, 0},
		{"passed once", []int{90}, time.Minute},
		{"passed twice", []int{90, 90}, 10 * time.Minute},
		{"passed three times", []int{90, 90, 90}, 24 * time.Hour},
		{"passed four times", []int{90, 90, 90, 90}, 6 * 24 * time.Hour},
		{"failure resets the streak", []int{90, 90, 40}, 0},
		{"streak restarts after a failure", []int{40, 90}, time.Minute},
		{
			"long streak stops at the last interval",
			[]int{90, 90, 90, 90, 90, 90, 90, 90, 90},
			92 * 24 * time.Hour,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var want time.Time
			var attempts []quizAttempt
			for i, score := range c.scores {
				at := start.Add(time.Duration(i) * time.Minute)
				attempts = append(attempts, quizAttempt{
					ConceptId: conceptId,
					CreatedAt: at,
					Score:     score,
				})
				want = at.Add(c.want)
			}
			attempts = append(attempts, quizAttempt{
				ConceptId: uuid.New(),
				CreatedAt: start.Add(time.Hour),
				Score:     40,
			})
			wantMastered := c.want > 0
			reversed := slices.Clone(attempts)
			slices.Reverse(reversed)
			orders := map[string][]quizAttempt{
				"sorted":   attempts,
				"reversed": reversed,
			}
			for name, as := range orders {
				if got := getConceptDueAt(as, conceptId); !got.Equal(want) {
					t.Errorf("%s due at = %v, want %v", name, got, want)
				}
				if got := isConceptMastered(as, conceptId); got !=
					wantMastered {
					t.Errorf("%s mastered = %v, want %v", name, got,
						wantMastered)
				}
			}
		})
	}
}

func TestNextDueConcept(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fresh := quizConcept{Id: uuid.New(), TopicId: uuid.New()}
	recent := quizConcept{Id: uuid.New(), TopicId: uuid.New()}
	stale := quizConcept{Id: uuid.New(), TopicId: uuid.New()}
	passedAgo := func(c quizConcept, ago time.Duration) quizAttempt {
		return quizAttempt{
			ConceptId: c.Id,
			CreatedAt: now.Add(-ago),
			Score:     90,
		}
	}

	concepts := []quizConcept{recent, stale}
	attempts := []quizAttempt{
		passedAgo(recent, 25*time.Hour),
		passedAgo(stale, 100*time.Hour),
	}
	if got := getNextDueConcept(concepts, attempts, now); got == nil ||
		got.Id != stale.Id {
		t.Errorf("next due concept is not the stale one %s", stale.Id)
	}

	concepts = append(concepts, fresh)
	if got := getNextDueConcept(concepts, attempts, now); got == nil ||
		got.Id != fresh.Id {
		t.Errorf("next due concept is not the new one %s", fresh.Id)
	}

	concepts = []quizConcept{recent}
	attempts = []quizAttempt{passedAgo(recent, 30*time.Second)}
	if got := getNextDueConcept(concepts, attempts, now); got != nil {
		t.Errorf("a concept is due before its interval passed")
	}
}

func TestTopicTools(t *testing.T) {
	t.Parallel()
	cs := connectTestMCP(t)
	topicId := createTestTopic(t, cs, "Interchange fees", "Issuers charge...")

	want := fmt.Sprintf(
		`{"topics":[{"topic_id":%q,"name":"Interchange fees"}]}`, topicId)
	if got := resultText(t, callTool(t, cs, "topic_list", nil)); got != want {
		t.Fatalf("topic list = %s, want %s", got, want)
	}

	want = fmt.Sprintf(
		`{"topic_id":%q,"name":"Interchange fees",`+
			`"content":"Issuers charge...","exhausted":false}`, topicId)
	if got := getTestTopic(t, cs, topicId); got != want {
		t.Fatalf("topic get = %s, want %s", got, want)
	}

	if got := resultText(t, callTool(t, cs, "topic_update", map[string]any{
		"topic_id":  topicId,
		"name":      "new name",
		"content":   "new content",
		"exhausted": true,
	})); got != "Updated." {
		t.Fatalf("topic update = %q", got)
	}

	want = fmt.Sprintf(
		`{"topic_id":%q,"name":"new name",`+
			`"content":"new content","exhausted":true}`, topicId)
	if got := getTestTopic(t, cs, topicId); got != want {
		t.Fatalf("topic get = %s, want %s", got, want)
	}
}

func TestConceptTools(t *testing.T) {
	t.Parallel()
	cs := connectTestMCP(t)
	topicId := createTestTopic(t, cs, "t", "c")
	conceptId := createTestConcept(t, cs, topicId, "Who pays the fee")

	want := fmt.Sprintf(
		`{"concepts":[{"concept_id":%q,"name":"Who pays the fee",`+
			`"mastered":false}]}`, conceptId)
	if got := resultText(t, callTool(t, cs, "concept_list",
		map[string]any{"topic_id": topicId})); got != want {
		t.Fatalf("concept list = %s, want %s", got, want)
	}

	want = fmt.Sprintf(
		`{"concept_id":%q,"topic_id":%q,"name":"Who pays the fee"}`,
		conceptId, topicId)
	if got := resultText(t, callTool(t, cs, "concept_get",
		map[string]any{"concept_id": conceptId})); got != want {
		t.Fatalf("concept get = %s, want %s", got, want)
	}

	if got := resultText(t, callTool(t, cs, "concept_update", map[string]any{
		"concept_id": conceptId,
		"name":       "new name",
	})); got != "Updated." {
		t.Fatalf("concept update = %q", got)
	}

	want = fmt.Sprintf(
		`{"concept_id":%q,"topic_id":%q,"name":"new name"}`,
		conceptId, topicId)
	if got := resultText(t, callTool(t, cs, "concept_get",
		map[string]any{"concept_id": conceptId})); got != want {
		t.Fatalf("concept get = %s, want %s", got, want)
	}
}

func TestConceptListReportsMastery(t *testing.T) {
	t.Parallel()
	cs := connectTestMCP(t)
	topicId := createTestTopic(t, cs, "t", "c")
	conceptId := createTestConcept(t, cs, topicId, "n")
	start := time.Now().Add(-time.Hour)

	attempt := func(i, score int) {
		attemptId := createTestAttempt(t, cs, conceptId, score)
		setAttemptTime(t, attemptId, start.Add(time.Duration(i)*time.Minute))
	}
	mastered := func() bool {
		got := resultText(t, callTool(t, cs, "concept_list",
			map[string]any{"topic_id": topicId}))
		return strings.Contains(got, `"mastered":true`)
	}

	if mastered() {
		t.Fatal("a concept with no attempts is mastered")
	}
	attempt(0, 90)
	if !mastered() {
		t.Fatal("a concept is not mastered after a pass")
	}
	attempt(1, 40)
	if mastered() {
		t.Fatal("a concept is still mastered after a failure")
	}
}

func TestAttemptTools(t *testing.T) {
	t.Parallel()
	cs := connectTestMCP(t)
	topicId := createTestTopic(t, cs, "t", "c")
	conceptId := createTestConcept(t, cs, topicId, "n")
	failedId := createTestAttempt(t, cs, conceptId, 40)
	passedId := createTestAttempt(t, cs, conceptId, 90)
	exhaustTopic(t, cs, topicId)

	want := fmt.Sprintf(
		`{"attempts":[{"attempt_id":%q,"question":"q40"},`+
			`{"attempt_id":%q,"question":"q90"}]}`, failedId, passedId)
	if got := resultText(t, callTool(t, cs, "attempt_list",
		map[string]any{"concept_id": conceptId})); got != want {
		t.Fatalf("attempt list = %s, want %s", got, want)
	}

	want = formatInstruction(instructionResting)
	if got := quizNext(t, cs); got != want {
		t.Fatalf("quiz next = %q, want %q", got, want)
	}

	if got := resultText(t, callTool(t, cs, "attempt_update", map[string]any{
		"attempt_id": passedId,
		"score":      30,
	})); got != "Updated." {
		t.Fatalf("attempt update = %q", got)
	}

	want = formatInstruction(instructionDueConcept,
		"$topic_id", topicId, "$concept_id", conceptId)
	if got := quizNext(t, cs); got != want {
		t.Fatalf("quiz next = %q, want the concept to fall due again", got)
	}
}

func TestTopicDeleteRemovesConceptsAndAttempts(t *testing.T) {
	t.Parallel()
	cs := connectTestMCP(t)
	topicId := createTestTopic(t, cs, "t", "c")
	conceptId := createTestConcept(t, cs, topicId, "n")
	attemptId := createTestAttempt(t, cs, conceptId, 90)

	if got := resultText(t, callTool(t, cs, "topic_delete",
		map[string]any{"topic_id": topicId})); got != "Deleted." {
		t.Fatalf("topic delete = %q", got)
	}
	got := resultText(t, callTool(t, cs, "topic_list", nil))
	if got != `{"topics":[]}` {
		t.Errorf("topic list = %s, want no topics", got)
	}
	if n := countRows(t, "concepts", "id", conceptId); n != 0 {
		t.Errorf("the topic left %d concept rows", n)
	}
	if n := countRows(t, "attempts", "id", attemptId); n != 0 {
		t.Errorf("the topic left %d attempt rows", n)
	}

	expectToolError(t, cs, toolCase{
		"topic_delete",
		map[string]any{"topic_id": topicId},
		"unknown topic",
	})
}

func TestConceptDeleteRemovesAttempts(t *testing.T) {
	t.Parallel()
	cs := connectTestMCP(t)
	topicId := createTestTopic(t, cs, "t", "c")
	conceptId := createTestConcept(t, cs, topicId, "n")
	attemptId := createTestAttempt(t, cs, conceptId, 90)

	if got := resultText(t, callTool(t, cs, "concept_delete",
		map[string]any{"concept_id": conceptId})); got != "Deleted." {
		t.Fatalf("concept delete = %q", got)
	}
	if got := resultText(t, callTool(t, cs, "concept_list",
		map[string]any{"topic_id": topicId})); got != `{"concepts":[]}` {
		t.Errorf("concept list = %s, want no concepts", got)
	}
	if n := countRows(t, "attempts", "id", attemptId); n != 0 {
		t.Errorf("the concept left %d attempt rows", n)
	}

	expectToolError(t, cs, toolCase{
		"concept_delete",
		map[string]any{"concept_id": conceptId},
		"unknown concept",
	})
}

func TestQuizNext(t *testing.T) {
	t.Parallel()
	cs := connectTestMCP(t)

	want := formatInstruction(instructionNoTopics)
	if got := quizNext(t, cs); got != want {
		t.Fatalf("quiz next = %q, want %q", got, want)
	}

	topicId := createTestTopic(t, cs, "t", "c")
	want = formatInstruction(instructionNewConcept, "$topic_id", topicId)
	if got := quizNext(t, cs); got != want {
		t.Fatalf("quiz next = %q, want %q", got, want)
	}

	conceptId := createTestConcept(t, cs, topicId, "n")
	due := formatInstruction(instructionDueConcept,
		"$topic_id", topicId, "$concept_id", conceptId)
	if got := quizNext(t, cs); got != due {
		t.Fatalf("quiz next = %q, want %q", got, due)
	}

	attemptId := createTestAttempt(t, cs, conceptId, 90)
	exhaustTopic(t, cs, topicId)
	want = formatInstruction(instructionResting)
	if got := quizNext(t, cs); got != want {
		t.Fatalf("quiz next = %q, want %q", got, want)
	}

	setAttemptTime(t, attemptId, time.Now().Add(-25*time.Hour))
	if got := quizNext(t, cs); got != due {
		t.Fatalf("quiz next = %q, want %q", got, due)
	}
}

func TestQuizNextSkipsExhaustedTopics(t *testing.T) {
	t.Parallel()
	cs := connectTestMCP(t)
	firstId := createTestTopic(t, cs, "t", "c")
	secondId := createTestTopic(t, cs, "t", "c")

	offered, other := firstId, secondId
	if !strings.Contains(quizNext(t, cs), firstId) {
		offered, other = secondId, firstId
	}
	exhaustTopic(t, cs, offered)

	want := formatInstruction(instructionNewConcept, "$topic_id", other)
	if got := quizNext(t, cs); got != want {
		t.Errorf("quiz next = %q, want the other topic %s", got, other)
	}
}

func TestToolsHideOtherUsersData(t *testing.T) {
	t.Parallel()
	owner := connectTestMCP(t)
	other := connectTestMCP(t)
	topicId := createTestTopic(t, owner, "t", "c")
	conceptId := createTestConcept(t, owner, topicId, "n")
	attemptId := createTestAttempt(t, owner, conceptId, 90)

	topics := resultText(t, callTool(t, other, "topic_list", nil))
	if topics != `{"topics":[]}` {
		t.Errorf("topic list = %s, want no topics", topics)
	}
	want := formatInstruction(instructionNoTopics)
	if got := quizNext(t, other); got != want {
		t.Errorf("quiz next = %q, want %q", got, want)
	}
	for _, c := range unknownIdCases(topicId, conceptId, attemptId) {
		expectToolError(t, other, c)
	}
}

func TestUnknownIds(t *testing.T) {
	t.Parallel()
	cs := connectTestMCP(t)
	missing := unknownIdCases(uuid.NewString(), uuid.NewString(), uuid.NewString())
	for _, c := range missing {
		expectToolError(t, cs, c)
	}
	for _, c := range unknownIdCases("nope", "nope", "nope") {
		expectToolError(t, cs, c)
	}
}

func TestScoreOutOfRange(t *testing.T) {
	t.Parallel()
	cs := connectTestMCP(t)
	topicId := createTestTopic(t, cs, "t", "c")
	conceptId := createTestConcept(t, cs, topicId, "n")
	attemptId := createTestAttempt(t, cs, conceptId, 50)

	for _, score := range []int{-1, 101} {
		res := callTool(t, cs, "attempt_create", map[string]any{
			"concept_id": conceptId,
			"question":   "q",
			"score":      score,
		})
		if !res.IsError {
			t.Errorf("attempt create took the score %d", score)
		}
		res = callTool(t, cs, "attempt_update", map[string]any{
			"attempt_id": attemptId,
			"score":      score,
		})
		if !res.IsError {
			t.Errorf("attempt update took the score %d", score)
		}
	}
}
