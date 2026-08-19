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

func (s *logSink) since(t *testing.T, msg string, keys ...string) []string {
	t.Helper()
	all := s.lines(t)
	for i, l := range all {
		if l["msg"] == msg {
			return summarizeLogs(all[i:], keys...)
		}
	}
	t.Fatalf("no %q line in %v", msg, all)
	return nil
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
		parts := []string{logField(l, "level"), logField(l, "msg")}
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
	got := summarizeLogs(lines, "method", "path", "err", "status")
	want := []string{
		"INFO request start method=GET path=/",
		"INFO request end status=200",
		"INFO request start method=GET path=/nope",
		"ERROR error err=no route for /nope",
		"INFO request end status=404",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, l := range lines {
		if _, ok := l[slog.TimeKey]; ok {
			t.Errorf("a log line carries a time field: %v", l)
		}
	}
}

func TestRequestIdIsTheWholeLambdaRequestId(t *testing.T) {
	t.Parallel()
	const id = "7b284adb-e9f4-11e8-9739-2dfe598c3fcd"
	sink := &logSink{}
	log := newLogger(sink)
	h := logRequests(
		log,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.ErrorContext(r.Context(), "boom")
		}),
	)

	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	ctx := lambdacontext.NewContext(
		r.Context(), &lambdacontext.LambdaContext{AwsRequestID: id},
	)
	h.ServeHTTP(httptest.NewRecorder(), r.WithContext(ctx))

	lines := sink.lines(t)
	if len(lines) != 3 {
		t.Fatalf("want a start, a boom and an end line, got %v", lines)
	}
	for _, l := range lines {
		if got := logField(l, "requestId"); got != id {
			t.Errorf("requestId = %q, want %q", got, id)
		}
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

	got := s.logs.since(t, "tool call start", "tool", "err", "status")
	want := []string{
		"INFO tool call start tool=topic_get",
		"ERROR error err=unknown topic missing",
		"INFO tool call end",
		"INFO request end status=200",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
