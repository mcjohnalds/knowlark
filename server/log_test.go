package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *logSink) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(b)
}

func (s *logSink) lines(t *testing.T) []map[string]any {
	t.Helper()
	s.mu.Lock()
	text := strings.TrimSpace(s.buf.String())
	s.mu.Unlock()

	var out []map[string]any
	for line := range strings.SplitSeq(text, "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		out = append(out, m)
	}
	return out
}

func (s *logSink) last(t *testing.T, keys ...string) string {
	t.Helper()
	all := s.lines(t)
	if len(all) == 0 {
		t.Fatal("no log lines")
	}
	return summarizeLogs(all[len(all)-1:], keys...)[0]
}

func logField(l map[string]any, key string) string {
	switch v := l[key].(type) {
	case nil:
		return "<missing>"
	case string:
		return v
	default:
		return marshalJSON(v)
	}
}

func summarizeLogs(lines []map[string]any, keys ...string) []string {
	var out []string
	for _, l := range lines {
		parts := []string{logField(l, "msg")}
		for _, k := range keys {
			if _, ok := l[k]; ok {
				parts = append(parts, k+"="+logField(l, k))
			}
		}
		out = append(out, strings.Join(parts, " "))
	}
	return out
}

func TestRequestLogs(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	readBody(t, s.get("/"))
	readBody(t, s.get("/nope"))

	lines := s.logs.lines(t)
	got := summarizeLogs(
		lines, "requestMethod", "requestPath", "error", "requestStatus",
	)
	want := []string{
		"request requestMethod=GET requestPath=/ requestStatus=200",
		"request requestMethod=GET requestPath=/nope requestStatus=404",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, l := range lines {
		if _, ok := l[slog.TimeKey]; ok {
			t.Errorf("a log line carries a time field: %v", l)
		}
		if _, ok := l[slog.LevelKey]; ok {
			t.Errorf("a log line carries a level field: %v", l)
		}
	}
}

func TestRequestIdIsTheWholeLambdaRequestId(t *testing.T) {
	t.Parallel()
	const id = "7b284adb-e9f4-11e8-9739-2dfe598c3fcd"
	sink := &logSink{}
	log := newLogger(sink)
	h := withLogRequestMiddleware(
		log,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			addLog(r.Context(), "error", "boom")
		}),
	)

	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	ctx := lambdacontext.NewContext(
		r.Context(), &lambdacontext.LambdaContext{AwsRequestID: id},
	)
	h.ServeHTTP(httptest.NewRecorder(), r.WithContext(ctx))

	lines := sink.lines(t)
	if len(lines) != 1 {
		t.Fatalf("want one wide line, got %v", lines)
	}
	if got := logField(lines[0], "requestId"); got != id {
		t.Errorf("requestId = %q, want %q", got, id)
	}
}

func TestToolErrorLogs(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	access := s.signIn().accessToken

	if _, err := s.connectMCP(access).CallTool(
		context.Background(),
		&mcp.CallToolParams{
			Name:      "topic_get",
			Arguments: map[string]any{"topic_id": "missing"},
		},
	); err != nil {
		t.Fatal(err)
	}

	got := s.logs.last(t, "requestPath", "requestUserId", "mcpTool",
		"topicId", "error", "requestStatus")
	want := "request requestPath=/mcp requestUserId=" + s.userId() +
		" mcpTool=topic_get topicId=missing" +
		" error=unknown topic missing requestStatus=200"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
