package knowlark

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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
	return connectTestMCPWithErrorLength(t, maxToolErrorLength)
}

func connectTestMCPWithErrorLength(
	t *testing.T, maxErrorLength int,
) (*mcp.ClientSession, *testClock) {
	t.Helper()
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	clock := newTestClock()
	server := newMCPServer(testDSQL(t), clock, maxErrorLength)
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

var testClientInfo = &mcp.Implementation{Name: "test", Version: "v0.0.1"}

func (s *testSite) connectMCP(
	accessToken string, impl *mcp.Implementation,
) *mcp.ClientSession {
	s.t.Helper()
	c := *s.browser
	c.Jar = nil
	c.CheckRedirect = nil
	c.Transport = headerTransport{
		header: http.Header{"Authorization": {"Bearer " + accessToken}},
		next:   s.browser.Transport,
	}
	cs, err := mcp.NewClient(impl, nil).
		Connect(context.Background(), &mcp.StreamableClientTransport{
			Endpoint:             s.url + "/mcp",
			HTTPClient:           &c,
			DisableStandaloneSSE: true,
		}, nil)
	if err != nil {
		s.t.Fatalf("connect: %v", err)
	}
	s.t.Cleanup(func() { cs.Close() })
	return cs
}

func (s *testSite) postMCP(accessToken string) *http.Response {
	s.t.Helper()
	return s.postMCPBody(accessToken, `{}`)
}

func (s *testSite) postMCPBody(accessToken, body string) *http.Response {
	s.t.Helper()
	header := http.Header{
		"Accept": {"application/json, text/event-stream"},
	}
	if accessToken != "" {
		header.Set("Authorization", "Bearer "+accessToken)
	}
	c := *s.browser
	c.Transport = headerTransport{
		header: header,
		next:   s.browser.Transport,
	}
	res, err := c.Post(
		s.url+"/mcp", "application/json", strings.NewReader(body),
	)
	if err != nil {
		s.t.Fatalf("POST /mcp: %v", err)
	}
	return res
}

type headerTransport struct {
	header http.Header
	next   http.RoundTripper
}

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for name, values := range h.header {
		r.Header[name] = values
	}
	return h.next.RoundTrip(r)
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
	var n int
	err := withDSQLTransaction(
		context.Background(), testDSQL(t),
		func(ctx context.Context, tx pgx.Tx) error {
			var err error
			n, err = queryExactlyOneRow[int](ctx, tx, sql,
				pgx.NamedArgs{"value": value})
			return err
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
	res := callTool(t, cs, "create_topic",
		map[string]any{"name": name, "content": content})
	return resultId(t, res, "topic_id"), resultId(t, res, "created_at")
}

func createTestConcept(
	t *testing.T, cs *mcp.ClientSession, topicId, name string,
) (string, string) {
	t.Helper()
	res := createTestConceptAnswer(t, cs, topicId, name, "a0", false)
	return resultId(t, res, "concept_id"), resultId(t, res, "created_at")
}

func createTestConceptAnswer(
	t *testing.T, cs *mcp.ClientSession, topicId, name, answer string,
	correct bool,
) *mcp.CallToolResult {
	t.Helper()
	return callTool(t, cs, "create_attempt", map[string]any{
		"new_concept": map[string]any{
			"topic_id":               topicId,
			"name":                   name,
			"integrated_concept_ids": []string{},
		},
		"question": "q0",
		"answer":   answer,
		"correct":  correct,
	})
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
	return callTool(t, cs, "create_attempt", map[string]any{
		"concept_id": conceptId,
		"question":   fmt.Sprintf("q%t", correct),
		"answer":     answer,
		"correct":    correct,
	})
}

func checkInstructions(
	t *testing.T, res *mcp.CallToolResult, topicId string, want ...string,
) {
	t.Helper()
	texts := resultTexts(t, res)
	if len(texts) < 2 {
		t.Fatalf("want an instruction block, got %d blocks", len(texts))
	}
	want = append(want,
		formatInstruction(disputeAttemptInstruction, nil),
		formatInstruction(attemptNextQuestionInstruction, map[string]any{
			"$start_quiz_args": map[string]any{"topic_id": topicId},
		}))
	if got := texts[1:]; !slices.Equal(got, want) {
		t.Fatalf("attempt create = %q, want %q", got, want)
	}
}

func attemptOtherConcepts(
	t *testing.T, cs *mcp.ClientSession, topicId string, count int,
) {
	t.Helper()
	for range count {
		createTestConcept(t, cs, topicId, uuid.NewString())
	}
}

func deleteOtherConcepts(
	t *testing.T, cs *mcp.ClientSession, topicId, keepId string,
) {
	t.Helper()
	body := resultText(t, callTool(t, cs, "list_concepts",
		map[string]any{"topic_id": topicId}))
	var list listConceptsOut
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("concept list = %s: %v", body, err)
	}
	for _, c := range list.Concepts {
		if c.ConceptId == keepId {
			continue
		}
		callTool(t, cs, "delete_concept",
			map[string]any{"concept_id": c.ConceptId})
	}
}

func getTestTopic(
	t *testing.T, cs *mcp.ClientSession, topicId string,
) string {
	t.Helper()
	return resultText(t, callTool(t, cs, "get_topic",
		map[string]any{"id": topicId}))
}

func exhaustTopic(t *testing.T, cs *mcp.ClientSession, topicId string) {
	t.Helper()
	callTool(t, cs, "update_topic", map[string]any{
		"topic_id":  topicId,
		"exhausted": true,
	})
}

func deleteTopic(
	t *testing.T, cs *mcp.ClientSession, topicId string, deleted bool,
) {
	t.Helper()
	callTool(t, cs, "update_topic", map[string]any{
		"topic_id": topicId,
		"deleted":  deleted,
	})
}

func startQuiz(t *testing.T, cs *mcp.ClientSession, topicId string) string {
	t.Helper()
	got := resultText(t, callTool(t, cs, "start_quiz",
		map[string]any{"topic_id": topicId}))
	if strings.ContainsAny(got, "$~") {
		t.Fatalf("quiz next did not format the instruction: %q", got)
	}
	return got
}

func unknownIdCases(topicId, conceptId, attemptId string) []toolCase {
	return []toolCase{
		{
			tool: "start_quiz",
			args: map[string]any{"topic_id": topicId},
			want: "get quiz state",
		},
		{
			tool: "get_topic",
			args: map[string]any{"id": topicId},
			want: "get topic",
		},
		{
			tool: "update_topic",
			args: map[string]any{
				"topic_id":  topicId,
				"name":      "n",
				"content":   "c",
				"exhausted": false,
			},
			want: "update topic",
		},
		{
			tool: "create_attempt",
			args: map[string]any{
				"new_concept": map[string]any{
					"topic_id":               topicId,
					"name":                   "n",
					"integrated_concept_ids": []string{},
				},
				"question": "q",
				"answer":   "a",
				"correct":  true,
			},
			want: "create attempt",
		},
		{
			tool: "list_concepts",
			args: map[string]any{"topic_id": topicId},
			want: "list concepts",
		},
		{
			tool: "delete_concept",
			args: map[string]any{"concept_id": conceptId},
			want: "delete concept",
		},
		{
			tool: "create_attempt",
			args: map[string]any{
				"concept_id": conceptId,
				"question":   "q",
				"answer":     "a",
				"correct":    true,
			},
			want: "create attempt",
		},
		{
			tool: "list_attempts",
			args: map[string]any{"concept_id": conceptId},
			want: "list attempts",
		},
		{
			tool: "update_attempt",
			args: map[string]any{"attempt_id": attemptId, "correct": true},
			want: "update attempt",
		},
	}
}

func TestFormatInstruction(t *testing.T) {
	t.Parallel()
	in := "\n  Call ~list_attempts($args)~.\n"
	want := "Call `list_attempts({\"concept_id\":\"a\\\"b\"})`."
	got := formatInstruction(in, map[string]any{
		"$args": map[string]any{"concept_id": `a"b`},
	})
	if got != want {
		t.Errorf("format instruction = %q, want %q", got, want)
	}
}

var quizStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func buildQuizAttempts(
	conceptId uuid.UUID, corrects []bool,
) (attempts []quizAttempt, last time.Time) {
	attempts, last = buildConceptAttempts(conceptId, corrects)
	return append(attempts, buildOtherConceptAttempts(last, 4)...), last
}

func buildConceptAttempts(
	conceptId uuid.UUID, corrects []bool,
) (attempts []quizAttempt, last time.Time) {
	for i, correct := range corrects {
		last = quizStart.Add(time.Duration(i) * time.Minute)
		attempts = append(attempts, quizAttempt{
			ConceptId: conceptId,
			CreatedAt: last,
			Correct:   correct,
		})
	}
	return attempts, last
}

func buildOtherConceptAttempts(
	after time.Time, count int,
) []quizAttempt {
	var attempts []quizAttempt
	for i := range count {
		attempts = append(attempts, quizAttempt{
			ConceptId: uuid.New(),
			CreatedAt: after.Add(time.Duration(i+1) * time.Second),
			Correct:   false,
		})
	}
	return attempts
}

func TestAFreshConceptIsDue(t *testing.T) {
	t.Parallel()
	conceptId := uuid.New()
	if !isConceptDue(isConceptDueOptions{
		ConceptId: conceptId,
		Now:       quizStart,
	}) {
		t.Error("a concept with no attempts is not due")
	}
}

func TestALearningConceptWaitsForOtherQuestions(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		corrects []bool
	}{
		{name: "failed", corrects: []bool{false}},
		{name: "passed once", corrects: []bool{true}},
		{name: "passed twice", corrects: []bool{true, true}},
		{
			name:     "failure resets the streak",
			corrects: []bool{true, true, true, false},
		},
		{
			name:     "streak restarts after a failure",
			corrects: []bool{false, true},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			conceptId := uuid.New()
			as, last := buildConceptAttempts(conceptId, c.corrects)
			due := func(others int) bool {
				return isConceptDue(isConceptDueOptions{
					Attempts: append(slices.Clone(as),
						buildOtherConceptAttempts(last, others)...),
					ConceptId: conceptId,
					Now:       last.Add(365 * 24 * time.Hour),
				})
			}

			if due(2) {
				t.Error("the concept is due after two other questions, " +
					"want it to wait for three")
			}
			if !due(3) {
				t.Error("the concept is not due after three other questions")
			}
		})
	}
}

func TestAReviewConceptWaitsForItsGap(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		corrects []bool
		want     time.Duration
	}{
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
			name:     "passed five times",
			corrects: []bool{true, true, true, true, true},
			want:     15 * 24 * time.Hour,
		},
		{
			name:     "passed six times",
			corrects: []bool{true, true, true, true, true, true},
			want:     37 * 24 * time.Hour,
		},
		{
			name: "long streak stops at the last step",
			corrects: []bool{
				true, true, true, true, true, true, true, true, true,
			},
			want: 92 * 24 * time.Hour,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			conceptId := uuid.New()
			attempts, last := buildQuizAttempts(conceptId, c.corrects)
			due := func(now time.Time) bool {
				return isConceptDue(isConceptDueOptions{
					Attempts:  attempts,
					ConceptId: conceptId,
					Now:       now,
				})
			}

			early := last.Add(c.want)
			if due(early) {
				t.Errorf("the concept is due %v after the last attempt, "+
					"want it to wait longer", c.want)
			}
			if !due(early.Add(time.Second)) {
				t.Errorf("the concept is not due %v after the last attempt",
					c.want+time.Second)
			}
		})
	}
}

func TestAnExhaustedTopicRestsAConceptForAMinute(t *testing.T) {
	t.Parallel()
	due := func(corrects []bool, after time.Duration) bool {
		conceptId := uuid.New()
		as, last := buildConceptAttempts(conceptId, corrects)
		return isConceptDue(isConceptDueOptions{
			Attempts:       as,
			ConceptId:      conceptId,
			TopicExhausted: true,
			Now:            last.Add(after),
		})
	}
	learning := []bool{true}
	review := []bool{true, true, true}

	if due(learning, 0) {
		t.Error("the concept is due at the time of its last attempt")
	}
	if due(learning, time.Minute) {
		t.Error("the concept is due one minute after its last attempt")
	}
	if !due(learning, time.Minute+time.Second) {
		t.Error("the concept is not due just over a minute after its last " +
			"attempt")
	}
	if due(review, time.Minute+time.Second) {
		t.Error("a concept on a review step skips its gap")
	}
	if !due(review, 24*time.Hour+time.Second) {
		t.Error("a concept on a review step is not due after a day")
	}
}

func TestIsConceptPassing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		corrects []bool
		want     bool
	}{
		{name: "never attempted", corrects: nil, want: false},
		{name: "failed", corrects: []bool{false}, want: false},
		{name: "passed once", corrects: []bool{true}, want: true},
		{
			name:     "failure ends the streak",
			corrects: []bool{true, true, false},
			want:     false,
		},
		{
			name:     "a pass after a failure",
			corrects: []bool{false, true},
			want:     true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			conceptId := uuid.New()
			attempts, _ := buildQuizAttempts(conceptId, c.corrects)
			if got := isConceptPassing(attempts, conceptId); got != c.want {
				t.Errorf("passing = %v, want %v", got, c.want)
			}
		})
	}
}

func TestQuizReadsAttemptsInAnyOrder(t *testing.T) {
	t.Parallel()
	conceptId := uuid.New()
	attempts, last := buildQuizAttempts(conceptId, []bool{true, true, true})
	slices.Reverse(attempts)
	due := func(now time.Time) bool {
		return isConceptDue(isConceptDueOptions{
			Attempts:  attempts,
			ConceptId: conceptId,
			Now:       now,
		})
	}

	if !due(last.Add(24*time.Hour + time.Second)) {
		t.Error("the concept is not due a day after the last attempt")
	}
	if due(last) {
		t.Error("the concept is due at the time of its last attempt")
	}
	if !isConceptPassing(attempts, conceptId) {
		t.Error("the concept is not passing after three passes")
	}
}

func passAgo(c quizConcept, ago time.Duration) quizAttempt {
	return quizAttempt{
		ConceptId: c.Id,
		CreatedAt: quizStart.Add(-ago),
		Correct:   true,
	}
}

func passDailyUntil(c quizConcept, ago time.Duration) []quizAttempt {
	return []quizAttempt{
		passAgo(c, ago+2*time.Hour),
		passAgo(c, ago+time.Hour),
		passAgo(c, ago),
	}
}

func checkNextDueConcept(
	t *testing.T, concepts []quizConcept, attempts []quizAttempt,
	topicExhausted bool, want *quizConcept,
) {
	t.Helper()
	got := getNextDueConcept(concepts, attempts, topicExhausted, quizStart)
	if want == nil {
		if got != nil {
			t.Errorf("concept %s is due, want no concept due", got.Id)
		}
		return
	}
	if got == nil {
		t.Errorf("no concept is due, want the concept %s", want.Id)
		return
	}
	if got.Id != want.Id {
		t.Errorf("the concept %s is due, want the concept %s",
			got.Id, want.Id)
	}
}

func TestNextDueConceptIsTheStaleOne(t *testing.T) {
	t.Parallel()
	recent := quizConcept{Id: uuid.New()}
	stale := quizConcept{Id: uuid.New()}

	concepts := []quizConcept{recent, stale}
	attempts := slices.Concat(
		passDailyUntil(recent, 28*time.Hour),
		passDailyUntil(stale, 298*time.Hour),
	)
	checkNextDueConcept(t, concepts, attempts, false, &stale)
}

func TestNextDueConceptIsTheNewOne(t *testing.T) {
	t.Parallel()
	fresh := quizConcept{Id: uuid.New()}
	recent := quizConcept{Id: uuid.New()}
	stale := quizConcept{Id: uuid.New()}

	concepts := []quizConcept{recent, stale, fresh}
	attempts := slices.Concat(
		passDailyUntil(recent, 28*time.Hour),
		passDailyUntil(stale, 298*time.Hour),
	)
	checkNextDueConcept(t, concepts, attempts, false, &fresh)
}

func TestNextDueConceptWaitsForItsStep(t *testing.T) {
	t.Parallel()
	recent := quizConcept{Id: uuid.New()}

	concepts := []quizConcept{recent}
	attempts := []quizAttempt{passAgo(recent, 30*time.Second)}
	checkNextDueConcept(t, concepts, attempts, false, nil)
}

func TestNextDueConceptWaitsForOtherAttempts(t *testing.T) {
	t.Parallel()
	justAsked := quizConcept{Id: uuid.New()}
	waiting := quizConcept{Id: uuid.New()}
	filler := quizConcept{Id: uuid.New()}
	attempts := []quizAttempt{
		passAgo(waiting, 20*time.Minute),
		passAgo(justAsked, 19*time.Minute),
		passAgo(filler, 2*time.Minute),
		passAgo(filler, time.Minute),
	}

	t.Run("the rested concept comes first", func(t *testing.T) {
		concepts := []quizConcept{justAsked, waiting}
		checkNextDueConcept(t, concepts, attempts, false, &waiting)
	})

	t.Run("two other attempts are not enough", func(t *testing.T) {
		concepts := []quizConcept{justAsked}
		checkNextDueConcept(t, concepts, attempts, false, nil)
	})

	t.Run("three other attempts are enough", func(t *testing.T) {
		concepts := []quizConcept{justAsked}
		rested := append(slices.Clone(attempts),
			passAgo(filler, 30*time.Second))
		checkNextDueConcept(t, concepts, rested, false, &justAsked)
	})

	t.Run("an exhausted topic does not wait", func(t *testing.T) {
		concepts := []quizConcept{justAsked}
		checkNextDueConcept(t, concepts, attempts, true, &justAsked)
	})
}

func TestTopicTools(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, createdAt := createTestTopic(
		t, cs, "Interchange fees", "Issuers charge...")

	want := marshalJSON(listTopicsOut{Topics: []listTopicsOutTopic{
		{TopicId: topicId, CreatedAt: createdAt, Name: "Interchange fees"},
	}})
	if got := resultText(t, callTool(t, cs, "list_topics", nil)); got != want {
		t.Fatalf("topic list = %s, want %s", got, want)
	}

	want = marshalJSON(getTopicOut{
		TopicId:   topicId,
		CreatedAt: createdAt,
		Name:      "Interchange fees",
		Content:   "Issuers charge...",
		Exhausted: false,
	})
	if got := getTestTopic(t, cs, topicId); got != want {
		t.Fatalf("topic get = %s, want %s", got, want)
	}

	if got := resultTexts(t, callTool(t, cs, "update_topic", map[string]any{
		"topic_id":  topicId,
		"name":      "new name",
		"content":   "new content",
		"exhausted": true,
	}))[0]; got != "Updated topic." {
		t.Fatalf("topic update = %q", got)
	}

	want = marshalJSON(getTopicOut{
		TopicId:   topicId,
		CreatedAt: createdAt,
		Name:      "new name",
		Content:   "new content",
		Exhausted: false,
	})
	if got := getTestTopic(t, cs, topicId); got != want {
		t.Fatalf("topic get = %s, want %s", got, want)
	}

	callTool(t, cs, "update_topic", map[string]any{
		"topic_id":  topicId,
		"name":      "new name",
		"content":   "new content",
		"exhausted": true,
	})

	want = marshalJSON(getTopicOut{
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

	want := marshalJSON(listConceptsOut{Concepts: []conceptOut{
		{
			ConceptId: conceptId,
			CreatedAt: createdAt,
			Name:      "Who pays the fee",
			Passing:   false,
		},
	}})
	got := resultText(t, callTool(t, cs, "list_concepts",
		map[string]any{"topic_id": topicId}))
	if got != want {
		t.Fatalf("concept list = %s, want %s", got, want)
	}

	expectToolError(t, cs, toolCase{
		tool: "create_attempt",
		args: map[string]any{
			"new_concept": map[string]any{
				"topic_id":               topicId,
				"name":                   "n",
				"integrated_concept_ids": []string{conceptId, "nope"},
			},
			"question": "q",
			"answer":   "a",
			"correct":  true,
		},
		want: "parse integrated concept id",
	})
}

func TestCreateAttemptCreatesAConcept(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")

	res := callTool(t, cs, "create_attempt", map[string]any{
		"new_concept": map[string]any{
			"topic_id":               topicId,
			"name":                   "Who pays the fee",
			"integrated_concept_ids": []string{},
		},
		"question": "Who pays the interchange fee?",
		"answer":   "The acquirer.",
		"correct":  true,
	})
	if res.IsError {
		t.Fatalf("concept create = %q", resultText(t, res))
	}
	checkInstructions(t, res, topicId, soonLine)

	conceptId := resultId(t, res, "concept_id")
	want := marshalJSON(listAttemptsOut{Attempts: []attemptOut{{
		AttemptId: resultId(t, res, "attempt_id"),
		CreatedAt: resultId(t, res, "created_at"),
		Question:  "Who pays the interchange fee?",
		Answer:    "The acquirer.",
		Correct:   true,
	}}})
	if got := resultText(t, callTool(t, cs, "list_attempts",
		map[string]any{"concept_id": conceptId})); got != want {
		t.Fatalf("attempt list = %s, want %s", got, want)
	}
}

func TestCreateAttemptNeedsOneConcept(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, _ := createTestConcept(t, cs, topicId, "n")
	newConcept := map[string]any{
		"topic_id":               topicId,
		"name":                   "other",
		"integrated_concept_ids": []string{},
	}
	want := "pass either concept_id or new_concept"

	expectToolError(t, cs, toolCase{
		tool: "create_attempt",
		args: map[string]any{
			"question": "q",
			"answer":   "a",
			"correct":  true,
		},
		want: want,
	})
	expectToolError(t, cs, toolCase{
		tool: "create_attempt",
		args: map[string]any{
			"concept_id":  conceptId,
			"new_concept": newConcept,
			"question":    "q",
			"answer":      "a",
			"correct":     true,
		},
		want: want,
	})
	if n := countRows(t, "concepts", "topic_id", topicId); n != 1 {
		t.Errorf("the topic has %d concepts, want 1", n)
	}
}

func TestCreateAttemptKeepsNoRowsWhenTheTopicIsUnknown(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	question := "Who pays the fee? " + uuid.NewString()

	expectToolError(t, cs, toolCase{
		tool: "create_attempt",
		args: map[string]any{
			"new_concept": map[string]any{
				"topic_id":               uuid.NewString(),
				"name":                   "n",
				"integrated_concept_ids": []string{},
			},
			"question": question,
			"answer":   "a",
			"correct":  true,
		},
		want: "unknown topic",
	})
	if n := countRows(t, "attempts", "question", question); n != 0 {
		t.Errorf("the failed create left %d attempt rows, want 0", n)
	}
}

func TestDuplicateNames(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "Interchange fees", "c")
	createTestConcept(t, cs, topicId, "Who pays the fee")

	expectToolError(t, cs, toolCase{
		tool: "create_topic",
		args: map[string]any{"name": "Interchange fees", "content": "c"},
		want: "create topic",
	})
	expectToolError(t, cs, toolCase{
		tool: "create_attempt",
		args: map[string]any{
			"new_concept": map[string]any{
				"topic_id":               topicId,
				"name":                   "Who pays the fee",
				"integrated_concept_ids": []string{},
			},
			"question": "q",
			"answer":   "a",
			"correct":  true,
		},
		want: "create attempt",
	})

	other, _ := connectTestMCP(t)
	otherId, _ := createTestTopic(t, other, "Interchange fees", "c")
	createTestConcept(t, other, otherId, "Who pays the fee")
}

func TestUpdateTopicRejectsADuplicateName(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	createTestTopic(t, cs, "Interchange fees", "c")
	secondId, secondAt := createTestTopic(t, cs, "Chargebacks", "c")

	expectToolError(t, cs, toolCase{
		tool: "update_topic",
		args: map[string]any{
			"topic_id":  secondId,
			"name":      "Interchange fees",
			"content":   "c",
			"exhausted": false,
		},
		want: "update topic",
	})

	want := marshalJSON(getTopicOut{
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
	res := callTool(t, other, "update_topic", map[string]any{
		"topic_id":  otherId,
		"name":      "Interchange fees",
		"content":   "c",
		"exhausted": false,
	})
	if res.IsError {
		t.Errorf("another user cannot take the name: %q",
			resultText(t, res))
	}
}

func TestCreateAttemptOnlyLogsIntegratedConceptIds(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	firstId, _ := createTestConcept(t, cs, topicId, "first")

	res := callTool(t, cs, "create_attempt", map[string]any{
		"new_concept": map[string]any{
			"topic_id":               topicId,
			"name":                   "second",
			"integrated_concept_ids": []string{firstId, uuid.NewString()},
		},
		"question": "q",
		"answer":   "a",
		"correct":  true,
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

func TestListConceptsReportsPassing(t *testing.T) {
	t.Parallel()
	cs, clock := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, createdAt := createTestConcept(t, cs, topicId, "n")

	passing := func() bool {
		got := resultText(t, callTool(t, cs, "list_concepts",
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
		t.Fatal("a concept is passing after a failed first attempt")
	}
	clock.advance(time.Minute + time.Second)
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
	created := createTestConceptAnswer(t, cs, topicId, "n", "a0", false)
	conceptId := resultId(t, created, "concept_id")
	conceptAt := resultId(t, created, "created_at")
	clock.advance(time.Minute + time.Second)
	failedId, failedAt := createTestAttempt(t, cs, conceptId, false)
	clock.advance(time.Minute + time.Second)
	attemptOtherConcepts(t, cs, topicId, 3)
	passedId, passedAt := createTestAttempt(t, cs, conceptId, true)
	exhaustTopic(t, cs, topicId)

	want := marshalJSON(listAttemptsOut{Attempts: []attemptOut{
		{
			AttemptId: resultId(t, created, "attempt_id"),
			CreatedAt: conceptAt,
			Question:  "q0",
			Answer:    "a0",
			Correct:   false,
		},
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
	if got := resultText(t, callTool(t, cs, "list_attempts",
		map[string]any{"concept_id": conceptId})); got != want {
		t.Fatalf("attempt list = %s, want %s", got, want)
	}

	if got := startQuiz(t, cs, topicId); !strings.Contains(
		got, "nothing left to study in this topic") {
		t.Fatalf("quiz next = %q, want the user told to rest", got)
	}

	if got := resultText(t, callTool(t, cs, "update_attempt", map[string]any{
		"attempt_id": passedId,
		"correct":    false,
	})); got != "Updated." {
		t.Fatalf("attempt update = %q", got)
	}

	got := resultText(t, callTool(t, cs, "list_concepts",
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

func TestTopicDeleteKeepsConceptsAndAttempts(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, createdAt := createTestTopic(t, cs, "t", "c")
	conceptId, _ := createTestConcept(t, cs, topicId, "n")
	attemptId, _ := createTestAttempt(t, cs, conceptId, true)

	deleteTopic(t, cs, topicId, true)

	if n := countRows(t, "concepts", "id", conceptId); n != 1 {
		t.Errorf("deleting left %d concept rows, want 1", n)
	}
	if n := countRows(t, "attempts", "id", attemptId); n != 1 {
		t.Errorf("deleting left %d attempt rows, want 1", n)
	}

	got := resultText(t, callTool(t, cs, "list_topics", nil))
	want := marshalJSON(listTopicsOut{Topics: []listTopicsOutTopic{}})
	if got != want {
		t.Errorf("topic list = %s, want no active topics", got)
	}

	got = resultText(t, callTool(t, cs, "list_topics",
		map[string]any{"deleted": true}))
	want = marshalJSON(listTopicsOut{Topics: []listTopicsOutTopic{
		{TopicId: topicId, CreatedAt: createdAt, Name: "t"},
	}})
	if got != want {
		t.Errorf("deleted topic list = %s, want %s", got, want)
	}
}

func TestUpdateTopicChangesOnlyTheFieldsYouPass(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, createdAt := createTestTopic(t, cs, "Chargebacks", "Issuers...")
	exhaustTopic(t, cs, topicId)
	deleteTopic(t, cs, topicId, true)

	callTool(t, cs, "update_topic", map[string]any{
		"topic_id": topicId,
		"name":     "Chargeback fees",
	})

	want := marshalJSON(getTopicOut{
		TopicId:   topicId,
		CreatedAt: createdAt,
		Name:      "Chargeback fees",
		Content:   "Issuers...",
		Exhausted: true,
		Deleted:   true,
	})
	if got := getTestTopic(t, cs, topicId); got != want {
		t.Fatalf("topic get = %s, want %s", got, want)
	}
}

func TestDeleteConceptRemovesAttempts(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, _ := createTestConcept(t, cs, topicId, "n")
	createTestAttempt(t, cs, conceptId, true)

	if got := resultText(t, callTool(t, cs, "delete_concept",
		map[string]any{"concept_id": conceptId})); got != "Deleted." {
		t.Fatalf("concept delete = %q", got)
	}
	got := resultText(t, callTool(t, cs, "list_concepts",
		map[string]any{"topic_id": topicId}))
	want := marshalJSON(listConceptsOut{Concepts: []conceptOut{}})
	if got != want {
		t.Errorf("concept list = %s, want no concepts", got)
	}
	if n := countRows(t, "attempts", "concept_id", conceptId); n != 0 {
		t.Errorf("the concept left %d attempt rows", n)
	}

	expectToolError(t, cs, toolCase{
		tool: "delete_concept",
		args: map[string]any{"concept_id": conceptId},
		want: "delete concept",
	})
}

func TestStartQuiz(t *testing.T) {
	t.Parallel()
	cs, clock := connectTestMCP(t)

	topicId, _ := createTestTopic(t, cs, "t", "c")
	newConcept := fmt.Sprintf(`list_concepts({"topic_id":%q})`, topicId)
	if got := startQuiz(t, cs, topicId); !strings.Contains(got, newConcept) {
		t.Fatalf("quiz next = %q, want a new concept for topic %s",
			got, topicId)
	}

	conceptId, _ := createTestConcept(t, cs, topicId, "n")
	due := fmt.Sprintf(`list_attempts({"concept_id":%q})`, conceptId)
	if got := startQuiz(t, cs, topicId); strings.Contains(got, due) {
		t.Fatalf("quiz next = %q, want concept %s to rest", got, conceptId)
	}

	clock.advance(time.Minute + time.Second)
	attemptOtherConcepts(t, cs, topicId, 3)
	if got := startQuiz(t, cs, topicId); !strings.Contains(got, due) {
		t.Fatalf("quiz next = %q, want a question on concept %s",
			got, conceptId)
	}

	createTestAttempt(t, cs, conceptId, true)
	exhaustTopic(t, cs, topicId)
	if got := startQuiz(t, cs, topicId); !strings.Contains(
		got, "nothing left to study in this topic") {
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
	if got := startQuiz(t, cs, topicId); !strings.Contains(
		got, "nothing left to study in this topic") {
		t.Fatalf("quiz next = %q, want concept %s to rest a full day",
			got, conceptId)
	}

	clock.advance(time.Hour + time.Second)
	if got := startQuiz(t, cs, topicId); !strings.Contains(got, due) {
		t.Fatalf("quiz next = %q, want concept %s due a day later",
			got, conceptId)
	}
}

func TestStartQuizRestsRecentConcepts(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, _ := createTestConcept(t, cs, topicId, "n")

	newConcept := fmt.Sprintf(`list_concepts({"topic_id":%q})`, topicId)
	if got := startQuiz(t, cs, topicId); !strings.Contains(got, newConcept) {
		t.Fatalf("quiz next = %q, want a new concept, not concept %s",
			got, conceptId)
	}

	exhaustTopic(t, cs, topicId)
	if got := startQuiz(t, cs, topicId); !strings.Contains(
		got, "nothing left to study in this topic") {
		t.Fatalf("quiz next = %q, want the user told to rest", got)
	}
}

func TestStartQuizQuizzesTheOnlyConceptOfAnExhaustedTopic(t *testing.T) {
	t.Parallel()
	cs, clock := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, _ := createTestConcept(t, cs, topicId, "n")
	exhaustTopic(t, cs, topicId)

	clock.advance(time.Minute + time.Second)
	due := fmt.Sprintf(`list_attempts({"concept_id":%q})`, conceptId)
	if got := startQuiz(t, cs, topicId); !strings.Contains(got, due) {
		t.Fatalf("quiz next = %q, want a question on concept %s",
			got, conceptId)
	}
	createTestAttempt(t, cs, conceptId, true)
}

func TestStartQuizSkipsDeletedConcepts(t *testing.T) {
	t.Parallel()
	cs, clock := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, _ := createTestConcept(t, cs, topicId, "n")
	clock.advance(time.Minute + time.Second)
	attemptOtherConcepts(t, cs, topicId, 3)

	due := fmt.Sprintf(`list_attempts({"concept_id":%q})`, conceptId)
	if got := startQuiz(t, cs, topicId); !strings.Contains(got, due) {
		t.Fatalf("quiz next = %q, want a question on concept %s",
			got, conceptId)
	}

	callTool(t, cs, "delete_concept",
		map[string]any{"concept_id": conceptId})

	newConcept := fmt.Sprintf(`list_concepts({"topic_id":%q})`, topicId)
	if got := startQuiz(t, cs, topicId); !strings.Contains(got, newConcept) {
		t.Fatalf("quiz next = %q, want the deleted concept %s skipped",
			got, conceptId)
	}
}

func TestStartQuizIgnoresOtherTopics(t *testing.T) {
	t.Parallel()
	cs, clock := connectTestMCP(t)
	firstId, _ := createTestTopic(t, cs, "first", "c")
	secondId, _ := createTestTopic(t, cs, "second", "c")
	conceptId, _ := createTestConcept(t, cs, firstId, "n")
	clock.advance(time.Minute + time.Second)
	attemptOtherConcepts(t, cs, firstId, 3)

	due := fmt.Sprintf(`list_attempts({"concept_id":%q})`, conceptId)
	if got := startQuiz(t, cs, firstId); !strings.Contains(got, due) {
		t.Fatalf("quiz next = %q, want a question on concept %s",
			got, conceptId)
	}

	want := fmt.Sprintf(`list_concepts({"topic_id":%q})`, secondId)
	if got := startQuiz(t, cs, secondId); !strings.Contains(got, want) {
		t.Errorf("quiz next = %q, want a new concept for topic %s",
			got, secondId)
	}
}

func TestToolsHideOtherUsersData(t *testing.T) {
	t.Parallel()
	owner, _ := connectTestMCP(t)
	other, _ := connectTestMCP(t)
	topicId, _ := createTestTopic(t, owner, "t", "c")
	conceptId, _ := createTestConcept(t, owner, topicId, "n")
	attemptId, _ := createTestAttempt(t, owner, conceptId, true)

	topics := resultText(t, callTool(t, other, "list_topics", nil))
	want := marshalJSON(listTopicsOut{Topics: []listTopicsOutTopic{}})
	if topics != want {
		t.Errorf("topic list = %s, want no topics", topics)
	}
	for _, c := range unknownIdCases(topicId, conceptId, attemptId) {
		t.Run(c.tool, func(t *testing.T) {
			expectToolError(t, other, c)
		})
	}
}

func TestIdsThatBelongToNobody(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	cases := unknownIdCases(
		uuid.NewString(), uuid.NewString(), uuid.NewString())
	for _, c := range cases {
		t.Run(c.tool, func(t *testing.T) {
			expectToolError(t, cs, c)
		})
	}
}

func TestIdsThatAreNotUUIDs(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	for _, c := range unknownIdCases("nope", "nope", "nope") {
		t.Run(c.tool, func(t *testing.T) {
			c.want = "parse "
			expectToolError(t, cs, c)
		})
	}
}

func TestAnOversizedArgumentGivesAShortError(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCPWithErrorLength(t, 20)
	res := callTool(t, cs, "create_topic", map[string]any{
		"name":    "n",
		"content": strings.Repeat("x", maxTopicContentLength+1),
	})
	got := resultText(t, res)
	want := `validating "argument...`
	if !res.IsError || got != want {
		t.Errorf("create_topic = %q, want the error %q", got, want)
	}
}

func TestShortenText(t *testing.T) {
	t.Parallel()
	cases := []struct {
		text      string
		maxLength int
		want      string
	}{
		{"", 5, ""},
		{"abc", 5, "abc"},
		{"abcde", 5, "abcde"},
		{"abcdef", 5, "abcde..."},
		{"abcdefghij", 5, "abcde..."},
		{"héllo wörld", 5, "héllo..."},
	}
	for _, c := range cases {
		got := shortenText(c.text, c.maxLength)
		if got != c.want {
			t.Errorf("shortenText(%q, %d) = %q, want %q",
				c.text, c.maxLength, got, c.want)
		}
	}
}

func TestCreateAttemptLogsAnEarlyAttempt(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	cs := s.connectMCP(s.signIn().accessToken, testClientInfo)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, _ := createTestConcept(t, cs, topicId, "n")

	createTestAttempt(t, cs, conceptId, true)
	checkLogField(t, s.logs.lastLine(t), "concept_due", "false")

	s.clock.advance(time.Minute + time.Second)
	attemptOtherConcepts(t, cs, topicId, 3)
	createTestAttempt(t, cs, conceptId, true)
	checkLogField(t, s.logs.lastLine(t), "concept_due", "true")

	got := resultText(t, callTool(t, cs, "list_attempts",
		map[string]any{"concept_id": conceptId}))
	var list listAttemptsOut
	if err := json.Unmarshal([]byte(got), &list); err != nil {
		t.Fatalf("attempt list = %s: %v", got, err)
	}
	if len(list.Attempts) != 3 {
		t.Errorf("attempt count = %d, want 3", len(list.Attempts))
	}
}

func TestFormatReviewGap(t *testing.T) {
	t.Parallel()
	cases := []struct {
		gap  time.Duration
		want string
	}{
		{gap: 24 * time.Hour, want: "1 day"},
		{gap: 6 * 24 * time.Hour, want: "6 days"},
		{gap: 15 * 24 * time.Hour, want: "15 days"},
		{gap: 37 * 24 * time.Hour, want: "37 days"},
		{gap: 92 * 24 * time.Hour, want: "92 days"},
	}
	for _, c := range cases {
		t.Run(c.want, func(t *testing.T) {
			t.Parallel()
			if got := formatReviewGap(c.gap); got != c.want {
				t.Errorf("gap = %q, want %q", got, c.want)
			}
		})
	}
}

func TestEveryReviewStepUsesOneGate(t *testing.T) {
	t.Parallel()
	for i, step := range reviewSteps {
		if (step.Attempts > 0) == (step.Time > 0) {
			t.Errorf("step %d = %+v, want either attempts or time", i, step)
		}
	}
}

const soonLine = "Tell the user that you will ask about this concept " +
	"again soon."

func nextReviewLine(gap string) string {
	return "Tell the user that you will ask about this concept again in " +
		gap + "."
}

func previousAnswerLine(answer string) string {
	return fmt.Sprintf("Tell the user that they answered %q the last time "+
		"you asked about this concept.", answer)
}

func TestCreateAttemptReportsProgress(t *testing.T) {
	t.Parallel()
	cs, clock := connectTestMCP(t)
	topicId, _ := createTestTopic(t, cs, "t", "c")
	conceptId, _ := createTestConcept(t, cs, topicId, "n")

	rest := func() {
		t.Helper()
		clock.advance(time.Minute + time.Second)
		attemptOtherConcepts(t, cs, topicId, 3)
	}

	rest()
	res := createTestAnswer(t, cs, conceptId, "Sunlight, directly.", false)
	checkInstructions(t, res, topicId, soonLine)

	rest()
	res = createTestAnswer(t, cs, conceptId, "Water, maybe.", false)
	checkInstructions(t, res, topicId, soonLine)

	rest()
	res = createTestAnswer(t, cs, conceptId, "ATP and NADPH.", true)
	checkInstructions(
		t, res, topicId, previousAnswerLine("Water, maybe."), soonLine)

	rest()
	res = createTestAnswer(t, cs, conceptId, "ATP and NADPH.", true)
	checkInstructions(t, res, topicId, soonLine)

	rest()
	res = createTestAnswer(t, cs, conceptId, "ATP and NADPH.", true)
	checkInstructions(t, res, topicId, nextReviewLine("1 day"))

	clock.advance(24*time.Hour + time.Second)
	res = createTestAnswer(t, cs, conceptId, "ATP and NADPH.", true)
	checkInstructions(t, res, topicId, nextReviewLine("6 days"))

	res = createTestConceptAnswer(
		t, cs, topicId, "fresh", "A first answer.", true)
	checkInstructions(t, res, topicId, soonLine)

	res = createTestConceptAnswer(t, cs, topicId, "empty", "", false)
	checkInstructions(t, res, topicId, soonLine)
	emptyId := resultId(t, res, "concept_id")

	rest()
	res = createTestAnswer(t, cs, emptyId, "A late answer.", true)
	checkInstructions(t, res, topicId, previousAnswerLine(""), soonLine)

	got := resultText(t, callTool(t, cs, "list_attempts",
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

	res := callTool(t, cs, "create_attempt", map[string]any{
		"concept_id": conceptId,
		"question":   "q",
		"answer":     "a",
		"correct":    90,
	})
	if !res.IsError {
		t.Error("attempt create took a number for correct")
	}
	res = callTool(t, cs, "create_attempt", map[string]any{
		"new_concept": map[string]any{
			"topic_id":               topicId,
			"name":                   "other",
			"integrated_concept_ids": []string{},
		},
		"question": "q",
		"answer":   "a",
		"correct":  90,
	})
	if !res.IsError {
		t.Error("concept create took a number for correct")
	}
	res = callTool(t, cs, "update_attempt", map[string]any{
		"attempt_id": attemptId,
		"correct":    90,
	})
	if !res.IsError {
		t.Error("attempt update took a number for correct")
	}
}

func TestCreateIssue(t *testing.T) {
	t.Parallel()
	cs, _ := connectTestMCP(t)
	content := "The quiz asked the same question twice. " +
		uuid.NewString()

	got := resultText(t, callTool(t, cs, "create_issue",
		map[string]any{"content": content}))
	want := formatInstruction(createIssueInstruction, nil)
	if got != want {
		t.Fatalf("issue create = %q, want %q", got, want)
	}
	if n := countRows(t, "issues", "content", content); n != 1 {
		t.Errorf("issues holds %d rows, want 1", n)
	}

	res := callTool(t, cs, "create_issue", map[string]any{})
	if !res.IsError {
		t.Error("issue create took an empty argument list")
	}
}
