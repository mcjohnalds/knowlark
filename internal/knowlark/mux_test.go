package knowlark

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func (s *testSite) options(path string) *http.Response {
	s.t.Helper()
	req, err := http.NewRequest(http.MethodOptions, s.url+path, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Origin", "https://client.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "authorization")
	res, err := s.browser.Do(req)
	if err != nil {
		s.t.Fatalf("OPTIONS %s: %v", path, err)
	}
	return res
}

func checkHeader(
	t *testing.T, res *http.Response, what, header, want string,
) {
	t.Helper()
	if got := res.Header.Get(header); got != want {
		t.Errorf("%s: %s = %q, want %q", what, header, got, want)
	}
}

func checkCorsHeaders(t *testing.T, res *http.Response, what string) {
	t.Helper()
	checkHeader(t, res, what, "Access-Control-Allow-Origin", "*")
	checkHeader(t, res, what, "Access-Control-Allow-Methods",
		"GET, POST, DELETE, OPTIONS")
	checkHeader(t, res, what, "Access-Control-Allow-Headers",
		"Authorization, Content-Type, Mcp-Session-Id, "+
			"Mcp-Protocol-Version, Last-Event-Id")
	checkHeader(t, res, what, "Access-Control-Expose-Headers",
		"Mcp-Session-Id, WWW-Authenticate")
	checkHeader(t, res, what, "Access-Control-Max-Age", "86400")
}

func TestPreflightNeedsNoToken(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)

	paths := []string{
		"/mcp",
		"/token",
		"/.well-known/oauth-authorization-server",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			what := "OPTIONS " + path
			res := s.options(path)
			wantStatus(t, res, http.StatusNoContent, what)
			checkCorsHeaders(t, res, what)
		})
	}
}

func TestTheMCPResponseCarriesCorsHeaders(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)

	res := s.postMCP("")
	wantStatus(t, res, http.StatusUnauthorized, "POST /mcp with no token")
	checkCorsHeaders(t, res, "POST /mcp")
}

func TestTheEdgeForwardsTheAuthorizationHeader(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	access := s.signIn().accessToken

	cs := s.connectMCPWithHeader(http.Header{
		"X-Forwarded-Authorization": {"Bearer " + access},
		"Authorization":             {"Basic ignore-me"},
	})
	callTool(t, cs, "topic_list", nil)

	res := s.postMCPWithHeader(http.Header{
		"X-Forwarded-Authorization": {"Bearer not-a-token"},
		"Authorization":             {"Bearer " + access},
	})
	wantStatus(t, res, http.StatusUnauthorized,
		"a bad forwarded header over a good Authorization header")
}

func TestSecurityHeaders(t *testing.T) {
	t.Parallel()
	h := withSecurityHeadersMiddleware(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {},
	))
	res := httptest.NewRecorder()
	h.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/", nil))

	cases := []struct {
		header string
		want   string
	}{
		{
			header: "Strict-Transport-Security",
			want:   "max-age=31536000; includeSubDomains",
		},
		{header: "X-Content-Type-Options", want: "nosniff"},
		{
			header: "Referrer-Policy",
			want:   "strict-origin-when-cross-origin",
		},
		{header: "Content-Security-Policy", want: contentSecurityPolicy},
	}
	for _, c := range cases {
		if got := res.Header().Get(c.header); got != c.want {
			t.Errorf("%s = %q, want %q", c.header, got, c.want)
		}
	}
}
