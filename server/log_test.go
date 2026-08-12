package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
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

func newLogSink() *logSink { return &logSink{} }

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

func (s *logSink) from(t *testing.T, msg string, keys ...string) []string {
	t.Helper()
	all := s.lines(t)
	for i, l := range all {
		if l["msg"] == msg {
			return summary(all[i:], keys...)
		}
	}
	t.Fatalf("no %q line in %v", msg, all)
	return nil
}

func field(l map[string]any, key string) string {
	switch v := l[key].(type) {
	case nil:
		return "<missing>"
	case string:
		return v
	default:
		return marshal(v)
	}
}

func summary(lines []map[string]any, keys ...string) []string {
	var out []string
	for _, l := range lines {
		parts := []string{field(l, "level"), field(l, "msg")}
		for _, k := range keys {
			if _, ok := l[k]; ok {
				parts = append(parts, k+"="+field(l, k))
			}
		}
		out = append(out, strings.Join(parts, " "))
	}
	return out
}

func TestRequestStartLogs(t *testing.T) {
	s := newSite(t)
	body(t, s.get("/"))

	got := s.logs.from(t, "request start", "method", "path", "status")
	want := []string{"INFO request start method=GET path=/", "INFO request end status=200"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestRequestIDIsTheWholeLambdaRequestID(t *testing.T) {
	const id = "7b284adb-e9f4-11e8-9739-2dfe598c3fcd"
	sink := newLogSink()
	log := newLogger(sink)
	h := logRequests(log, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.ErrorContext(r.Context(), "boom")
	}))

	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	ctx := lambdacontext.NewContext(r.Context(), &lambdacontext.LambdaContext{AwsRequestID: id})
	h.ServeHTTP(httptest.NewRecorder(), r.WithContext(ctx))

	for _, l := range sink.lines(t) {
		if got := field(l, "requestId"); got != id {
			t.Errorf("requestId = %q, want %q", got, id)
		}
	}
}

func TestToolCallLogs(t *testing.T) {
	s := newSite(t)
	_, access, _ := s.signIn()

	if _, err := s.connectMCP(access).CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "cram_topic_upsert",
		Arguments: map[string]any{"id": "t", "content": "c"},
	}); err != nil {
		t.Fatal(err)
	}

	got := s.logs.from(t, "tool call start", "tool", "err", "status")
	want := []string{
		"INFO tool call start tool=cram_topic_upsert",
		"INFO tool call end",
		"INFO request end status=200",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestToolErrorLogs(t *testing.T) {
	s := newSite(t)
	_, access, _ := s.signIn()

	if _, err := s.connectMCP(access).CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "cram_topic_get",
		Arguments: map[string]any{"id": "missing"},
	}); err != nil {
		t.Fatal(err)
	}

	got := s.logs.from(t, "tool call start", "tool", "err", "status")
	want := []string{
		"INFO tool call start tool=cram_topic_get",
		"WARN tool call error err=Unknown topic `missing`.",
		"INFO tool call end",
		"INFO request end status=200",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestSchemaRejectionLogs(t *testing.T) {
	s := newSite(t)
	_, access, _ := s.signIn()

	if _, err := s.connectMCP(access).CallTool(context.Background(), &mcp.CallToolParams{
		Name: "cram_quiz_record_attempt",
		Arguments: map[string]any{"topic_id": "t", "concept_id": "c", "concept_content": "x",
			"question": "q", "answer": "a", "score": 101},
	}); err != nil {
		t.Fatal(err)
	}

	got := s.logs.from(t, "tool call start", "tool", "err", "status")
	if len(got) != 4 || !strings.Contains(got[1], "WARN") || !strings.Contains(got[1], "greater than 100") {
		t.Errorf("got %q, want an error between tool start and tool end", got)
	}
}

func TestHandlerErrorsLogOnce(t *testing.T) {
	s := newSite(t)
	body(t, s.get("/nowhere"))
	body(t, s.postForm("/token", url.Values{"grant_type": {"password"}}))

	var got []string
	for _, l := range s.logs.lines(t) {
		if field(l, "level") == "WARN" {
			got = append(got, field(l, "err"))
		}
	}
	want := []string{
		"no route for /nowhere",
		"unsupported_grant_type: Use authorization_code or refresh_token.",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestFailuresOutsideAHandlerWarn(t *testing.T) {
	s := newSite(t)
	res, err := s.browser.Post(s.url+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	got := s.logs.from(t, "request error", "err", "status")
	want := []string{
		"WARN request error err=the request failed with status 401",
		"INFO request end status=401",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestFailuresUseTheLevelTheRouteChose(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelWarn, slog.LevelError} {
		sink := newLogSink()
		log := newLogger(sink)
		h := logRequests(log, logFailures(log, level, http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
			})))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/mcp", nil))

		got := sink.from(t, "request error", "err", "status")
		want := []string{
			level.String() + " request error err=the request failed with status 401",
			"INFO request end status=401",
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %q, want %q", level, got, want)
		}
	}
}

func TestBadTokenLogs(t *testing.T) {
	s := newSite(t)
	req, err := http.NewRequest(http.MethodPost, s.url+"/mcp", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer not-a-token")
	res, err := s.browser.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	got := s.logs.from(t, "request error", "err", "status")
	want := []string{
		"WARN request error err=invalid token: malformed token",
		"WARN request error err=the request failed with status 401",
		"INFO request end status=401",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
