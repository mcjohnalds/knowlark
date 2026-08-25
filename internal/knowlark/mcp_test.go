package knowlark

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type toolCase struct {
	tool string
	args map[string]any
	want string
}

func withUserMiddleware(userId uuid.UUID) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(
			ctx context.Context, method string, req mcp.Request,
		) (mcp.Result, error) {
			return next(context.WithValue(ctx, credentialKey{},
				credential{userId: userId, kind: "access"}), method, req)
		}
	}
}

func connectTestMCP(t *testing.T) (*mcp.ClientSession, *testClock) {
	t.Helper()
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	clock := newTestClock()
	server := newMCPServer(testDSQL(t), clock)
	server.AddReceivingMiddleware(withUserMiddleware(uuid.New()))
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
	return cs, clock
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

func resultTexts(t *testing.T, res *mcp.CallToolResult) []string {
	t.Helper()
	texts := []string{}
	for _, c := range res.Content {
		tc, ok := c.(*mcp.TextContent)
		if !ok {
			t.Fatalf("want text content, got %T", c)
		}
		texts = append(texts, tc.Text)
	}
	return texts
}

func resultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	texts := resultTexts(t, res)
	if len(texts) != 1 {
		t.Fatalf("want one content block, got %d", len(texts))
	}
	return texts[0]
}

func resultId(t *testing.T, res *mcp.CallToolResult, key string) string {
	t.Helper()
	texts := resultTexts(t, res)
	for _, body := range texts {
		var m map[string]string
		if json.Unmarshal([]byte(body), &m) != nil {
			continue
		}
		if m[key] != "" {
			return m[key]
		}
	}
	t.Fatalf("no content block in %q has %s", texts, key)
	return ""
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
) (string, string) {
	t.Helper()
	res := callTool(t, cs, "topic_create",
		map[string]any{"name": name, "content": content})
	return resultId(t, res, "topic_id"), resultId(t, res, "created_at")
}

func createTestConcept(
	t *testing.T, cs *mcp.ClientSession, topicId, name string,
) (string, string) {
	t.Helper()
	res := callTool(t, cs, "concept_create", map[string]any{
		"topic_id":               topicId,
		"name":                   name,
		"integrated_concept_ids": []string{},
	})
	return resultId(t, res, "concept_id"), resultId(t, res, "created_at")
}

func createTestAttempt(
	t *testing.T, cs *mcp.ClientSession, conceptId string, correct bool,
) (string, string) {
	t.Helper()
	res := createTestAnswer(
		t, cs, conceptId, fmt.Sprintf("a%t", correct), correct)
	return resultId(t, res, "attempt_id"), resultId(t, res, "created_at")
}

func createTestAnswer(
	t *testing.T, cs *mcp.ClientSession, conceptId, answer string,
	correct bool,
) *mcp.CallToolResult {
	t.Helper()
	return callTool(t, cs, "attempt_create", map[string]any{
		"concept_id": conceptId,
		"question":   fmt.Sprintf("q%t", correct),
		"answer":     answer,
		"correct":    correct,
	})
}

func attemptInstructions(t *testing.T, res *mcp.CallToolResult) []string {
	t.Helper()
	texts := resultTexts(t, res)
	if len(texts) < 2 {
		t.Fatalf("want an instruction block, got %d blocks", len(texts))
	}
	return texts[1:]
}

func attemptOtherConcepts(
	t *testing.T, cs *mcp.ClientSession, topicId string, count int,
) {
	t.Helper()
	for range count {
		conceptId, _ := createTestConcept(t, cs, topicId, uuid.NewString())
		createTestAttempt(t, cs, conceptId, true)
	}
}

func deleteOtherConcepts(
	t *testing.T, cs *mcp.ClientSession, topicId, keepId string,
) {
	t.Helper()
	body := resultText(t, callTool(t, cs, "concept_list",
		map[string]any{"topic_id": topicId}))
	var list conceptListOut
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("concept list = %s: %v", body, err)
	}
	for _, c := range list.Concepts {
		if c.ConceptId == keepId {
			continue
		}
		callTool(t, cs, "concept_delete",
			map[string]any{"concept_id": c.ConceptId})
	}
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
	var topic struct {
		Name    string `json:"name"`
		Content string `json:"content"`
	}
	body := getTestTopic(t, cs, topicId)
	if err := json.Unmarshal([]byte(body), &topic); err != nil {
		t.Fatalf("topic get = %s: %v", body, err)
	}
	callTool(t, cs, "topic_update", map[string]any{
		"topic_id":  topicId,
		"name":      topic.Name,
		"content":   topic.Content,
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

func unknownIdCases(topicId, conceptId, attemptId string) []toolCase {
	return []toolCase{
		{
			tool: "topic_get",
			args: map[string]any{"topic_id": topicId},
			want: "get topic",
		},
		{
			tool: "topic_update",
			args: map[string]any{
				"topic_id":  topicId,
				"name":      "n",
				"content":   "c",
				"exhausted": false,
			},
			want: "update topic",
		},
		{
			tool: "topic_delete",
			args: map[string]any{"topic_id": topicId},
			want: "delete topic",
		},
		{
			tool: "concept_create",
			args: map[string]any{
				"topic_id":               topicId,
				"name":                   "n",
				"integrated_concept_ids": []string{},
			},
			want: "create concept",
		},
		{
			tool: "concept_list",
			args: map[string]any{"topic_id": topicId},
			want: "list concepts",
		},
		{
			tool: "concept_delete",
			args: map[string]any{"concept_id": conceptId},
			want: "delete concept",
		},
		{
			tool: "attempt_create",
			args: map[string]any{
				"concept_id": conceptId,
				"question":   "q",
				"answer":     "a",
				"correct":    true,
			},
			want: "create attempt",
		},
		{
			tool: "attempt_list",
			args: map[string]any{"concept_id": conceptId},
			want: "list attempts",
		},
		{
			tool: "attempt_update",
			args: map[string]any{"attempt_id": attemptId, "correct": true},
			want: "update attempt",
		},
	}
}

func TestFormatInstruction(t *testing.T) {
	t.Parallel()
	in := "\n  Call ~attempt_list($args)~.\n"
	want := "Call `attempt_list({\"concept_id\":\"a\\\"b\"})`."
	got := formatInstruction(in, map[string]any{
		"$args": map[string]any{"concept_id": `a"b`},
	})
	if got != want {
		t.Errorf("format instruction = %q, want %q", got, want)
	}
}

func TestConceptIsDue(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	conceptId := uuid.New()
	cases := []struct {
		name     string
		corrects []bool
		want     time.Duration
	}{
		{name: "never attempted", corrects: nil, want: 0},
		{name: "failed", corrects: []bool{false}, want: time.Minute},
		{name: "passed once", corrects: []bool{true}, want: time.Minute},
		{
			name:     "passed twice",
			corrects: []bool{true, true},
			want:     10 * time.Minute,
		},
		{
			name:     "passed three times",
			corrects: []bool{true, true, true},
			want:     24 * time.Hour,
		},
		{
			name:     "passed four times",
			corrects: []bool{true, true, true, true},
			want:     6 * 24 * time.Hour,
		},
		{
			name:     "failure resets the streak",
			corrects: []bool{true, true, false},
			want:     time.Minute,
		},
		{
			name:     "streak restarts after a failure",
			corrects: []bool{false, true},
			want:     time.Minute,
		},
		{
			name: "long streak stops at the last interval",
			corrects: []bool{
				true, true, true, true, true, true, true, true, true,
			},
			want: 92 * 24 * time.Hour,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var last time.Time
			var attempts []quizAttempt
			for i, correct := range c.corrects {
				last = start.Add(time.Duration(i) * time.Minute)
				attempts = append(attempts, quizAttempt{
					ConceptId: conceptId,
					CreatedAt: last,
					Correct:   correct,
				})
			}
			for i := range 4 {
				attempts = append(attempts, quizAttempt{
					ConceptId: uuid.New(),
					CreatedAt: last.Add(time.Duration(i+1) * time.Second),
					Correct:   false,
				})
			}
			want := last.Add(c.want)
			wantPassing := len(c.corrects) > 0 &&
				c.corrects[len(c.corrects)-1]
			reversed := slices.Clone(attempts)
			slices.Reverse(reversed)
			orders := map[string][]quizAttempt{
				"sorted":   attempts,
				"reversed": reversed,
			}
			for name, as := range orders {
				if len(c.corrects) > 0 &&
					isConceptDue(as, conceptId, want) {
					t.Errorf("%s concept is due at %v, want due after %v",
						name, want, want)
				}
				late := want.Add(time.Second)
				if !isConceptDue(as, conceptId, late) {
					t.Errorf("%s concept is not due at %v", name, late)
				}
				if got := isConceptPassing(as, conceptId); got !=
					wantPassing {
					t.Errorf("%s passing = %v, want %v", name, got,
						wantPassing)
				}
			}
		})
	}
}

func passAgo(
	c quizConcept, now time.Time, ago time.Duration,
) quizAttempt {
	return quizAttempt{
		ConceptId: c.Id,
		CreatedAt: now.Add(-ago),
		Correct:   true,
	}
}

func TestNextDueConcept(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fresh := quizConcept{Id: uuid.New(), TopicId: uuid.New()}
	recent := quizConcept{Id: uuid.New(), TopicId: uuid.New()}
	stale := quizConcept{Id: uuid.New(), TopicId: uuid.New()}
	daily := func(c quizConcept, ago time.Duration) []quizAttempt {
		return []quizAttempt{
			passAgo(c, now, ago+2*time.Hour),
			passAgo(c, now, ago+time.Hour),
			passAgo(c, now, ago),
		}
	}

	concepts := []quizConcept{recent, stale}
	attempts := slices.Concat(daily(recent, 28*time.Hour),
		daily(stale, 298*time.Hour))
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
	attempts = []quizAttempt{passAgo(recent, now, 30*time.Second)}
	if got := getNextDueConcept(concepts, attempts, now); got != nil {
		t.Errorf("a concept is due before its time interval passed")
	}
}

func TestNextDueConceptWaitsForOtherAttempts(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	justAsked := quizConcept{Id: uuid.New(), TopicId: uuid.New()}
	waiting := quizConcept{Id: uuid.New(), TopicId: uuid.New()}
	filler := quizConcept{Id: uuid.New(), TopicId: uuid.New()}

	concepts := []quizConcept{justAsked, waiting}
	attempts := []quizAttempt{
		passAgo(waiting, now, 20*time.Minute),
		passAgo(justAsked, now, 19*time.Minute),
		passAgo(filler, now, 2*time.Minute),
		passAgo(filler, now, time.Minute),
	}
	if got := getNextDueConcept(concepts, attempts, now); got == nil ||
		got.Id != waiting.Id {
		t.Errorf("next due concept is not the rested one %s", waiting.Id)
	}

	concepts = []quizConcept{justAsked}
	if got := getNextDueConcept(concepts, attempts, now); got != nil {
		t.Errorf("a concept is due before its attempt interval passed")
	}

	attempts = append(attempts, passAgo(filler, now, 30*time.Second))
	if got := getNextDueConcept(concepts, attempts, now); got == nil ||
		got.Id != justAsked.Id {
		t.Errorf("a concept is not due after its attempt interval passed")
	}
}

func TestTopicTools(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, createdAt := createTestTopic(
		t, cs, "Interchange fees", "Issuers charge...")

	want := marshalJSON(topicListOut{Topics: []topicListOutTopic{
		{TopicId: topicId, CreatedAt: createdAt, Name: "Interchange fees"},
	}})
	if got := resultText(t, callTool(t, cs, "topic_list", nil)); got != want {
		t.Fatalf("topic list = %s, want %s", got, want)
	}

	want = marshalJSON(topicGetOut{
		TopicId:   topicId,
		CreatedAt: createdAt,
		Name:      "Interchange fees",
		Content:   "Issuers charge...",
		Exhausted: false,
	})
	if got := getTestTopic(t, cs, topicId); got != want {
		t.Fatalf("topic get = %s, want %s", got, want)
	}

	if got := resultTexts(t, callTool(t, cs, "topic_update", map[string]any{
		"topic_id":  topicId,
		"name":      "new name",
		"content":   "new content",
		"exhausted": true,
	}))[0]; got != "Updated topic." {
		t.Fatalf("topic update = %q", got)
	}

	want = marshalJSON(topicGetOut{
		TopicId:   topicId,
		CreatedAt: createdAt,
		Name:      "new name",
		Content:   "new content",
		Exhausted: false,
	})
	if got := getTestTopic(t, cs, topicId); got != want {
		t.Fatalf("topic get = %s, want %s", got, want)
	}

	callTool(t, cs, "topic_update", map[string]any{
		"topic_id":  topicId,
		"name":      "new name",
		"content":   "new content",
		"exhausted": true,
	})

	want = marshalJSON(topicGetOut{
		TopicId:   topicId,
		CreatedAt: createdAt,
		Name:      "new name",
		Content:   "new content",
		Exhausted: true,
	})
	if got := getTestTopic(t, cs, topicId); got != want {
		t.Fatalf("topic get = %s, want %s", got, want)
	}
}

func TestConceptTools(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, createdAt := createTestConcept(t, cs, topicId, "Who pays the fee")

	want := marshalJSON(conceptListOut{Concepts: []conceptOut{
		{
			ConceptId: conceptId,
			CreatedAt: createdAt,
			Name:      "Who pays the fee",
			Passing:   false,
		},
	}})
	got := resultText(t, callTool(t, cs, "concept_list",
		map[string]any{"topic_id": topicId}))
	if got != want {
		t.Fatalf("concept list = %s, want %s", got, want)
	}

	expectToolError(t, cs, toolCase{
		tool: "concept_create",
		args: map[string]any{
			"topic_id":               topicId,
			"name":                   "n",
			"integrated_concept_ids": []string{conceptId, "nope"},
		},
		want: "parse integrated concept id",
	})
}

func TestDuplicateNames(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "Interchange fees", "c")
	createTestConcept(t, cs, topicId, "Who pays the fee")

	expectToolError(t, cs, toolCase{
		tool: "topic_create",
		args: map[string]any{"name": "Interchange fees", "content": "c"},
		want: "create topic",
	})
	expectToolError(t, cs, toolCase{
		tool: "concept_create",
		args: map[string]any{
			"topic_id":               topicId,
			"name":                   "Who pays the fee",
			"integrated_concept_ids": []string{},
		},
		want: "create concept",
	})

	other, _ := connectTestMCP(t)
	otherId, _ := createTestTopic(t, other, "Interchange fees", "c")
	createTestConcept(t, other, otherId, "Who pays the fee")
}

func TestTopicUpdateRejectsADuplicateName(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	createTestTopic(t, cs, "Interchange fees", "c")
	secondId, secondAt := createTestTopic(t, cs, "Chargebacks", "c")

	expectToolError(t, cs, toolCase{
		tool: "topic_update",
		args: map[string]any{
			"topic_id":  secondId,
			"name":      "Interchange fees",
			"content":   "c",
			"exhausted": false,
		},
		want: "update topic",
	})

	want := marshalJSON(topicGetOut{
		TopicId:   secondId,
		CreatedAt: secondAt,
		Name:      "Chargebacks",
		Content:   "c",
		Exhausted: false,
	})
	if got := getTestTopic(t, cs, secondId); got != want {
		t.Fatalf("topic get = %s, want %s", got, want)
	}

	other, _ := connectTestMCP(t)
	otherId, _ := createTestTopic(t, other, "Chargebacks", "c")
	callTool(t, other, "topic_update", map[string]any{
		"topic_id":  otherId,
		"name":      "Interchange fees",
		"content":   "c",
		"exhausted": false,
	})
}

func TestConceptCreateOnlyLogsIntegratedConceptIds(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	firstId, _ := createTestConcept(t, cs, topicId, "first")

	res := callTool(t, cs, "concept_create", map[string]any{
		"topic_id":               topicId,
		"name":                   "second",
		"integrated_concept_ids": []string{firstId, uuid.NewString()},
	})
	if res.IsError {
		t.Fatalf("concept create = %q", resultText(t, res))
	}
	if id := resultId(t, res, "concept_id"); id == "" {
		t.Error("concept create returned no concept id")
	}
	if n := countRows(t, "concepts", "topic_id", topicId); n != 2 {
		t.Errorf("the topic has %d concepts, want 2", n)
	}
}

func TestFirstTextResult(t *testing.T) {
	t.Parallel()
	empty := &mcp.CallToolResult{}
	if got := getFirstTextResult(empty); got != "empty error" {
		t.Errorf("an empty result = %q, want %q", got, "empty error")
	}

	res := &mcp.CallToolResult{Content: []mcp.Content{
		&mcp.ImageContent{MIMEType: "image/png"},
		&mcp.TextContent{Text: "first"},
		&mcp.TextContent{Text: "second"},
	}}
	if got := getFirstTextResult(res); got != "first" {
		t.Errorf("first text result = %q, want %q", got, "first")
	}
}

func TestConceptListReportsPassing(t *testing.T) {
	t.Parallel()
	cs, clock := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, createdAt := createTestConcept(t, cs, topicId, "n")

	passing := func() bool {
		got := resultText(t, callTool(t, cs, "concept_list",
			map[string]any{"topic_id": topicId}))
		want := marshalJSON(conceptOut{
			ConceptId: conceptId,
			CreatedAt: createdAt,
			Name:      "n",
			Passing:   true,
		})
		return strings.Contains(got, want)
	}

	if passing() {
		t.Fatal("a concept with no attempts is passing")
	}
	createTestAttempt(t, cs, conceptId, true)
	if !passing() {
		t.Fatal("a concept is not passing after a pass")
	}

	clock.advance(time.Minute + time.Second)
	attemptOtherConcepts(t, cs, topicId, 3)
	createTestAttempt(t, cs, conceptId, false)
	if passing() {
		t.Fatal("a concept is still passing after a failure")
	}
}

func TestAttemptTools(t *testing.T) {
	t.Parallel()
	cs, clock := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, conceptAt := createTestConcept(t, cs, topicId, "n")
	failedId, failedAt := createTestAttempt(t, cs, conceptId, false)
	clock.advance(time.Minute + time.Second)
	attemptOtherConcepts(t, cs, topicId, 3)
	passedId, passedAt := createTestAttempt(t, cs, conceptId, true)
	exhaustTopic(t, cs, topicId)

	want := marshalJSON(attemptListOut{Attempts: []attemptOut{
		{
			AttemptId: failedId,
			CreatedAt: failedAt,
			Question:  "qfalse",
			Answer:    "afalse",
			Correct:   false,
		},
		{
			AttemptId: passedId,
			CreatedAt: passedAt,
			Question:  "qtrue",
			Answer:    "atrue",
			Correct:   true,
		},
	}})
	if got := resultText(t, callTool(t, cs, "attempt_list",
		map[string]any{"concept_id": conceptId})); got != want {
		t.Fatalf("attempt list = %s, want %s", got, want)
	}

	if got := quizNext(t, cs); !strings.Contains(
		got, "every topic is exhausted") {
		t.Fatalf("quiz next = %q, want the user told to rest", got)
	}

	if got := resultText(t, callTool(t, cs, "attempt_update", map[string]any{
		"attempt_id": passedId,
		"correct":    false,
	})); got != "Updated." {
		t.Fatalf("attempt update = %q", got)
	}

	got := resultText(t, callTool(t, cs, "concept_list",
		map[string]any{"topic_id": topicId}))
	want = marshalJSON(conceptOut{
		ConceptId: conceptId,
		CreatedAt: conceptAt,
		Name:      "n",
		Passing:   false,
	})
	if !strings.Contains(got, want) {
		t.Fatalf("concept list = %s, want %s", got, want)
	}
}

func TestTopicDeleteRemovesConceptsAndAttempts(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, _ := createTestConcept(t, cs, topicId, "n")
	attemptId, _ := createTestAttempt(t, cs, conceptId, true)

	if got := resultText(t, callTool(t, cs, "topic_delete",
		map[string]any{"topic_id": topicId})); got != "Deleted." {
		t.Fatalf("topic delete = %q", got)
	}
	got := resultText(t, callTool(t, cs, "topic_list", nil))
	want := marshalJSON(topicListOut{Topics: []topicListOutTopic{}})
	if got != want {
		t.Errorf("topic list = %s, want no topics", got)
	}
	if n := countRows(t, "concepts", "id", conceptId); n != 0 {
		t.Errorf("the topic left %d concept rows", n)
	}
	if n := countRows(t, "attempts", "id", attemptId); n != 0 {
		t.Errorf("the topic left %d attempt rows", n)
	}

	expectToolError(t, cs, toolCase{
		tool: "topic_delete",
		args: map[string]any{"topic_id": topicId},
		want: "delete topic",
	})
}

func TestConceptDeleteRemovesAttempts(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, _ := createTestConcept(t, cs, topicId, "n")
	attemptId, _ := createTestAttempt(t, cs, conceptId, true)

	if got := resultText(t, callTool(t, cs, "concept_delete",
		map[string]any{"concept_id": conceptId})); got != "Deleted." {
		t.Fatalf("concept delete = %q", got)
	}
	got := resultText(t, callTool(t, cs, "concept_list",
		map[string]any{"topic_id": topicId}))
	want := marshalJSON(conceptListOut{Concepts: []conceptOut{}})
	if got != want {
		t.Errorf("concept list = %s, want no concepts", got)
	}
	if n := countRows(t, "attempts", "id", attemptId); n != 0 {
		t.Errorf("the concept left %d attempt rows", n)
	}

	expectToolError(t, cs, toolCase{
		tool: "concept_delete",
		args: map[string]any{"concept_id": conceptId},
		want: "delete concept",
	})
}

func TestQuizNext(t *testing.T) {
	t.Parallel()
	cs, clock := connectTestMCP(t)

	got := quizNext(t, cs)
	if !strings.Contains(got, "The user has no learning material.") {
		t.Fatalf("quiz next = %q, want a request for learning material", got)
	}

	topicId, _ := createTestTopic(t, cs, "t", "c")
	newConcept := fmt.Sprintf(`concept_list({"topic_id":%q})`, topicId)
	if got := quizNext(t, cs); !strings.Contains(got, newConcept) {
		t.Fatalf("quiz next = %q, want a new concept for topic %s",
			got, topicId)
	}

	conceptId, _ := createTestConcept(t, cs, topicId, "n")
	due := fmt.Sprintf(`attempt_list({"concept_id":%q})`, conceptId)
	if got := quizNext(t, cs); !strings.Contains(got, due) {
		t.Fatalf("quiz next = %q, want a question on concept %s",
			got, conceptId)
	}

	createTestAttempt(t, cs, conceptId, true)
	exhaustTopic(t, cs, topicId)
	if got := quizNext(t, cs); !strings.Contains(
		got, "every topic is exhausted") {
		t.Fatalf("quiz next = %q, want the user told to rest", got)
	}

	clock.advance(time.Minute + time.Second)
	attemptOtherConcepts(t, cs, topicId, 3)
	createTestAttempt(t, cs, conceptId, true)

	clock.advance(10*time.Minute + time.Second)
	attemptOtherConcepts(t, cs, topicId, 3)
	createTestAttempt(t, cs, conceptId, true)
	deleteOtherConcepts(t, cs, topicId, conceptId)

	clock.advance(23 * time.Hour)
	if got := quizNext(t, cs); !strings.Contains(
		got, "every topic is exhausted") {
		t.Fatalf("quiz next = %q, want concept %s to rest a full day",
			got, conceptId)
	}

	clock.advance(time.Hour + time.Second)
	if got := quizNext(t, cs); !strings.Contains(got, due) {
		t.Fatalf("quiz next = %q, want concept %s due a day later",
			got, conceptId)
	}
}

func TestQuizNextRestsRecentConcepts(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, _ := createTestConcept(t, cs, topicId, "n")
	createTestAttempt(t, cs, conceptId, false)

	newConcept := fmt.Sprintf(`concept_list({"topic_id":%q})`, topicId)
	if got := quizNext(t, cs); !strings.Contains(got, newConcept) {
		t.Fatalf("quiz next = %q, want a new concept, not concept %s",
			got, conceptId)
	}

	exhaustTopic(t, cs, topicId)
	if got := quizNext(t, cs); !strings.Contains(
		got, "every topic is exhausted") {
		t.Fatalf("quiz next = %q, want the user told to rest", got)
	}
}

func TestQuizNextSkipsExhaustedTopics(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	firstId, _ := createTestTopic(t, cs, "first", "c")
	secondId, _ := createTestTopic(t, cs, "second", "c")

	offered, other := firstId, secondId
	if !strings.Contains(quizNext(t, cs), firstId) {
		offered, other = secondId, firstId
	}
	exhaustTopic(t, cs, offered)

	want := fmt.Sprintf(`concept_list({"topic_id":%q})`, other)
	if got := quizNext(t, cs); !strings.Contains(got, want) {
		t.Errorf("quiz next = %q, want the topic %s that is still open",
			got, other)
	}
}

func TestToolsHideOtherUsersData(t *testing.T) {
	t.Parallel()
	owner, _ := connectTestMCP(t)
	other, _ := connectTestMCP(t)
	topicId, _ := createTestTopic(t, owner, "t", "c")
	conceptId, _ := createTestConcept(t, owner, topicId, "n")
	attemptId, _ := createTestAttempt(t, owner, conceptId, true)

	topics := resultText(t, callTool(t, other, "topic_list", nil))
	want := marshalJSON(topicListOut{Topics: []topicListOutTopic{}})
	if topics != want {
		t.Errorf("topic list = %s, want no topics", topics)
	}
	got := quizNext(t, other)
	if !strings.Contains(got, "The user has no learning material.") {
		t.Errorf("quiz next = %q, want a request for learning material", got)
	}
	for _, c := range unknownIdCases(topicId, conceptId, attemptId) {
		expectToolError(t, other, c)
	}
}

func TestUnknownIds(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	missing := unknownIdCases(uuid.NewString(), uuid.NewString(), uuid.NewString())
	for _, c := range missing {
		expectToolError(t, cs, c)
	}
	for _, c := range unknownIdCases("nope", "nope", "nope") {
		c.want = "parse "
		expectToolError(t, cs, c)
	}
}

func TestAttemptCreateRejectsAnEarlyAttempt(t *testing.T) {
	t.Parallel()
	cs, clock := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, _ := createTestConcept(t, cs, topicId, "n")
	createTestAttempt(t, cs, conceptId, true)

	early := toolCase{
		tool: "attempt_create",
		args: map[string]any{
			"concept_id": conceptId,
			"question":   "q",
			"answer":     "a",
			"correct":    true,
		},
		want: "concept is not due",
	}
	expectToolError(t, cs, early)

	clock.advance(time.Minute + time.Second)
	expectToolError(t, cs, early)

	attemptOtherConcepts(t, cs, topicId, 3)
	createTestAttempt(t, cs, conceptId, true)
}

func TestReviewGapWording(t *testing.T) {
	t.Parallel()
	want := []string{
		"1 minute", "1 minute", "10 minutes", "1 day", "6 days", "15 days",
		"37 days", "92 days",
	}
	if len(want) != len(reviewIntervals) {
		t.Fatalf("want %d intervals, got %d", len(want), len(reviewIntervals))
	}
	for i, l := range reviewIntervals {
		if got := formatReviewGap(l.Time); got != want[i] {
			t.Errorf("gap %d = %q, want %q", i, got, want[i])
		}
	}
	if got := formatReviewGap(2 * time.Hour); got != "2 hours" {
		t.Errorf("gap = %q, want %q", got, "2 hours")
	}
}

func nextReviewLine(gap string) string {
	return "Tell the user that you will ask about this concept again in " +
		gap + "."
}

func previousAnswerLine(answer string) string {
	return fmt.Sprintf("Tell the user that they answered %q the last time "+
		"you asked about this concept.", answer)
}

func TestAttemptCreateReportsProgress(t *testing.T) {
	t.Parallel()
	cs, clock := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, _ := createTestConcept(t, cs, topicId, "n")

	rest := func() {
		t.Helper()
		clock.advance(time.Minute + time.Second)
		attemptOtherConcepts(t, cs, topicId, 3)
	}
	check := func(res *mcp.CallToolResult, want ...string) {
		t.Helper()
		got := attemptInstructions(t, res)
		if !slices.Equal(got, want) {
			t.Fatalf("attempt create = %q, want %q", got, want)
		}
	}

	res := createTestAnswer(t, cs, conceptId, "Sunlight, directly.", false)
	check(res, nextReviewLine("1 minute"))

	rest()
	res = createTestAnswer(t, cs, conceptId, "Water, maybe.", false)
	check(res, nextReviewLine("1 minute"))

	rest()
	res = createTestAnswer(t, cs, conceptId, "ATP and NADPH.", true)
	check(res, previousAnswerLine("Water, maybe."),
		nextReviewLine("1 minute"))

	rest()
	res = createTestAnswer(t, cs, conceptId, "ATP and NADPH.", true)
	check(res, nextReviewLine("10 minutes"))

	freshId, _ := createTestConcept(t, cs, topicId, "fresh")
	res = createTestAnswer(t, cs, freshId, "A first answer.", true)
	check(res, nextReviewLine("1 minute"))

	emptyId, _ := createTestConcept(t, cs, topicId, "empty")
	res = createTestAnswer(t, cs, emptyId, "", false)
	check(res, nextReviewLine("1 minute"))

	rest()
	res = createTestAnswer(t, cs, emptyId, "A late answer.", true)
	check(res, previousAnswerLine(""), nextReviewLine("1 minute"))

	got := resultText(t, callTool(t, cs, "attempt_list",
		map[string]any{"concept_id": conceptId}))
	for _, answer := range []string{
		"Sunlight, directly.", "Water, maybe.", "ATP and NADPH.",
	} {
		want := fmt.Sprintf("%q:%q", "answer", answer)
		if !strings.Contains(got, want) {
			t.Errorf("attempt list = %s, want %s", got, want)
		}
	}
}

func TestAttemptRejectsNonBooleanMark(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, _ := createTestConcept(t, cs, topicId, "n")
	attemptId, _ := createTestAttempt(t, cs, conceptId, true)

	res := callTool(t, cs, "attempt_create", map[string]any{
		"concept_id": conceptId,
		"question":   "q",
		"answer":     "a",
		"correct":    90,
	})
	if !res.IsError {
		t.Error("attempt create took a number for correct")
	}
	res = callTool(t, cs, "attempt_update", map[string]any{
		"attempt_id": attemptId,
		"correct":    90,
	})
	if !res.IsError {
		t.Error("attempt update took a number for correct")
	}
}
