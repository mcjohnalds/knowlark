package knowlark

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/google/uuid"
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

func (s *logSink) lastLine(t *testing.T) map[string]any {
	t.Helper()
	lines := s.lines(t)
	if len(lines) == 0 {
		t.Fatal("no log lines")
	}
	return lines[len(lines)-1]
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

func checkLogField(
	t *testing.T, l map[string]any, key, want string,
) {
	t.Helper()
	if got := logField(l, key); got != want {
		t.Errorf("%s = %q, want %q", key, got, want)
	}
}

func TestRequestLogs(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	readBody(t, s.get("/sign-in"))
	readBody(t, s.get("/sign-in/nope"))

	lines := s.logs.lines(t)
	if len(lines) != 2 {
		t.Fatalf("want one wide line per request, got %v", lines)
	}

	checkLogField(t, lines[0], "msg", "request")
	checkLogField(t, lines[0], "request_method", "GET")
	checkLogField(t, lines[0], "request_path", "/sign-in")
	checkLogField(t, lines[0], "request_status", "200")
	if _, ok := lines[0]["error"]; ok {
		t.Errorf("the page that worked logged an error: %v", lines[0])
	}

	checkLogField(t, lines[1], "msg", "request")
	checkLogField(t, lines[1], "request_method", "GET")
	checkLogField(t, lines[1], "request_path", "/sign-in/nope")
	checkLogField(t, lines[1], "request_status", "404")
	checkLogField(t, lines[1], "error", "page not found")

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
	log := NewLogger(sink)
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
	checkLogField(t, lines[0], "request_id", id)
}

func TestRequestLogsTheUserAgent(t *testing.T) {
	t.Parallel()
	sink := &logSink{}
	h := withLogRequestMiddleware(
		NewLogger(sink),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)

	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("User-Agent", "claude-code/1.2.3")
	h.ServeHTTP(httptest.NewRecorder(), r)

	checkLogField(
		t, sink.lastLine(t), "request_user_agent", "claude-code/1.2.3")
}

func TestRequestWithoutUserAgentOmitsTheField(t *testing.T) {
	t.Parallel()
	sink := &logSink{}
	h := withLogRequestMiddleware(
		NewLogger(sink),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)

	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Del("User-Agent")
	h.ServeHTTP(httptest.NewRecorder(), r)

	line := sink.lastLine(t)
	if _, ok := line["request_user_agent"]; ok {
		t.Errorf("want no user agent field, got %v", line)
	}
}

func TestEveryCallLogsTheClient(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	cs := s.connectMCP(s.signIn().accessToken,
		&mcp.Implementation{Name: "claude-code", Version: "1.2.3"})
	callTool(t, cs, "topic_list", nil)

	line := s.logs.lastLine(t)
	checkLogField(t, line, "mcp_tool", "topic_list")
	checkLogField(t, line, "mcp_client_name", "claude-code")
	checkLogField(t, line, "mcp_client_version", "1.2.3")
	if logField(line, "mcp_protocol_version") == "<missing>" {
		t.Errorf("want a protocol version, got %v", line)
	}
}

func TestAnOversizedClientIsShortened(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	long := strings.Repeat("x", maxLogFieldLength+1)
	cs := s.connectMCP(s.signIn().accessToken,
		&mcp.Implementation{Name: long, Version: long})
	callTool(t, cs, "topic_list", nil)

	want := strings.Repeat("x", maxLogFieldLength) + "..."
	line := s.logs.lastLine(t)
	checkLogField(t, line, "mcp_client_name", want)
	checkLogField(t, line, "mcp_client_version", want)
}

func TestALegacyInitializeLogsTheClient(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	wantStatus(t, s.postMCPBody(s.signIn().accessToken, `{
		"jsonrpc": "2.0",
		"id": 1,
		"method": "initialize",
		"params": {
			"protocolVersion": "2025-11-25",
			"capabilities": {},
			"clientInfo": {"name": "cursor", "version": "0.9"}
		}
	}`), http.StatusOK, "POST /mcp")

	line := s.logs.lastLine(t)
	checkLogField(t, line, "mcp_method", "initialize")
	checkLogField(t, line, "mcp_client_name", "cursor")
	checkLogField(t, line, "mcp_client_version", "0.9")
	checkLogField(t, line, "mcp_protocol_version", "2025-11-25")
}

func TestToolErrorLogs(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	access := s.signIn().accessToken

	if _, err := s.connectMCP(access, testClientInfo).CallTool(
		context.Background(),
		&mcp.CallToolParams{
			Name:      "topic_get",
			Arguments: map[string]any{"topic_id": "missing"},
		},
	); err != nil {
		t.Fatal(err)
	}

	line := s.logs.lastLine(t)
	checkLogField(t, line, "msg", "request")
	checkLogField(t, line, "request_path", "/mcp")
	checkLogField(t, line, "request_user_id", s.userId())
	checkLogField(t, line, "mcp_tool", "topic_get")
	checkLogField(t, line, "topic_id", "missing")
	checkLogField(t, line, "error",
		"parse topic id: invalid UUID length: 7")
	checkLogField(t, line, "request_status", "200")
	checkLogField(t, line, "test", "false")
}

func TestTokenLogsWhetherTheUserIsATestUser(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	s.signIn()

	line := s.logs.lastLine(t)
	checkLogField(t, line, "request_path", "/token")
	checkLogField(t, line, "test", "false")
}

func TestATestUserLogsTheTestField(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	s.emailAddress = uuid.NewString() + "@adowen.com"
	access := s.signIn().accessToken

	checkLogField(t, s.logs.lastLine(t), "test", "true")

	if _, err := s.connectMCP(access).CallTool(
		context.Background(),
		&mcp.CallToolParams{Name: "topic_list"},
	); err != nil {
		t.Fatal(err)
	}

	line := s.logs.lastLine(t)
	checkLogField(t, line, "request_path", "/mcp")
	checkLogField(t, line, "request_user_id", s.userId())
	checkLogField(t, line, "test", "true")
}
