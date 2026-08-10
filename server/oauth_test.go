package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeCognito stands in for the hosted sign in page. It signs in whoever the
// `user` query parameter names, without asking anything.
func fakeCognito(t *testing.T, user string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth2/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		to, err := url.Parse(q.Get("redirect_uri"))
		if err != nil {
			t.Errorf("bad redirect_uri: %v", err)
			return
		}
		v := to.Query()
		v.Set("code", "cognito-code")
		v.Set("state", q.Get("state"))
		to.RawQuery = v.Encode()
		http.Redirect(w, r, to.String(), http.StatusFound)
	})
	mux.HandleFunc("/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		claims := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + user + `"}`))
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"id_token": "h." + claims + ".sig"})
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

// site is a running Cram server with auth turned on, plus a browser to drive it.
type site struct {
	t       *testing.T
	url     string
	browser *http.Client
	// clientRedirect is where the MCP client asked to be sent back to. The
	// browser stops rather than following it, since nothing is listening there.
	clientRedirect *url.URL
}

func newSite(t *testing.T, user string) *site {
	t.Helper()
	cognito := fakeCognito(t, user)

	// The server needs its own base URL to build the config, so it starts out
	// delegating to a mux that does not exist yet.
	var s site
	var mux http.Handler
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	s.t = t
	s.url = server.URL
	mux = newMux(&config{baseURL: server.URL, cognitoDomain: cognito.URL, cognitoClient: "cognito-client"})

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	s.browser = server.Client()
	s.browser.Jar = jar
	s.browser.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if strings.HasPrefix(req.URL.String(), "http://127.0.0.1:1/") {
			s.clientRedirect = req.URL
			return http.ErrUseLastResponse
		}
		return nil
	}
	return &s
}

func (s *site) get(path string) *http.Response {
	s.t.Helper()
	res, err := s.browser.Get(s.url + path)
	if err != nil {
		s.t.Fatalf("GET %s: %v", path, err)
	}
	return res
}

func (s *site) postForm(path string, form url.Values) *http.Response {
	s.t.Helper()
	res, err := s.browser.PostForm(s.url+path, form)
	if err != nil {
		s.t.Fatalf("POST %s: %v", path, err)
	}
	return res
}

func body(t *testing.T, res *http.Response) string {
	t.Helper()
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func decode(t *testing.T, res *http.Response) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(body(t, res)), &out); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	return out
}

// register registers an MCP client and returns its client id.
func (s *site) register(name string, redirects ...string) string {
	s.t.Helper()
	b, _ := json.Marshal(map[string]any{"client_name": name, "redirect_uris": redirects})
	res, err := s.browser.Post(s.url+"/register", "application/json", strings.NewReader(string(b)))
	if err != nil {
		s.t.Fatal(err)
	}
	if res.StatusCode != http.StatusCreated {
		s.t.Fatalf("register = %d %s", res.StatusCode, body(s.t, res))
	}
	id, _ := decode(s.t, res)["client_id"].(string)
	if id == "" {
		s.t.Fatal("register returned no client_id")
	}
	return id
}

const redirectURI = "http://127.0.0.1:1/callback"

func pkce() (verifier, challenge string) {
	verifier = token()
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func (s *site) authorizeURL(clientID, challenge string) string {
	return "/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"scope":                 {scopeCram},
		"state":                 {"client-state"},
	}.Encode()
}

var requestField = regexp.MustCompile(`name="request" value="([^"]+)"`)

// authorize walks the whole browser flow and returns the authorization code the
// client would have received.
func (s *site) authorize(clientID, challenge string) string {
	s.t.Helper()
	res := s.get(s.authorizeURL(clientID, challenge))
	page := body(s.t, res)
	if res.StatusCode != http.StatusOK || !strings.Contains(page, "Approve") {
		s.t.Fatalf("want the consent page, got %d %s", res.StatusCode, page)
	}
	m := requestField.FindStringSubmatch(page)
	if m == nil {
		s.t.Fatal("consent page has no request field")
	}
	res = s.postForm("/consent", url.Values{"request": {m[1]}, "action": {"approve"}})
	body(s.t, res)
	if s.clientRedirect == nil {
		s.t.Fatal("consent did not redirect back to the client")
	}
	q := s.clientRedirect.Query()
	s.clientRedirect = nil
	if got := q.Get("state"); got != "client-state" {
		s.t.Errorf("state = %q, want the client's own state back", got)
	}
	code := q.Get("code")
	if code == "" {
		s.t.Fatalf("no code in %s", q.Encode())
	}
	return code
}

// exchange redeems an authorization code.
func (s *site) exchange(clientID, code, verifier string) *http.Response {
	s.t.Helper()
	return s.postForm("/token", url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {clientID},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
	})
}

// connectMCP opens an MCP session carrying the access token.
func (s *site) connectMCP(accessToken string) *mcp.ClientSession {
	s.t.Helper()
	http := *s.browser
	http.Jar = nil
	http.CheckRedirect = nil
	http.Transport = bearer{accessToken, s.browser.Transport}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0.0.1"}, nil).
		Connect(context.Background(), &mcp.StreamableClientTransport{
			Endpoint:             s.url + "/mcp",
			HTTPClient:           &http,
			DisableStandaloneSSE: true,
		}, nil)
	if err != nil {
		s.t.Fatalf("connect: %v", err)
	}
	s.t.Cleanup(func() { cs.Close() })
	return cs
}

type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

// signIn runs the whole flow and returns an access token.
func (s *site) signIn() (clientID, accessToken, refreshToken string) {
	s.t.Helper()
	clientID = s.register("Test Client", redirectURI)
	verifier, challenge := pkce()
	code := s.authorize(clientID, challenge)
	res := s.exchange(clientID, code, verifier)
	if res.StatusCode != http.StatusOK {
		s.t.Fatalf("token = %d %s", res.StatusCode, body(s.t, res))
	}
	out := decode(s.t, res)
	access, _ := out["access_token"].(string)
	refresh, _ := out["refresh_token"].(string)
	if access == "" || refresh == "" {
		s.t.Fatalf("token response missing tokens: %v", out)
	}
	return clientID, access, refresh
}

func TestSignInAndCallTool(t *testing.T) {
	s := newSite(t, "user-a")
	_, access, _ := s.signIn()

	cs := s.connectMCP(access)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "cram_topic_upsert",
		Arguments: map[string]any{"id": "t", "content": "c"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Content[0].(*mcp.TextContent).Text; got != "Saved t." {
		t.Errorf("upsert = %q", got)
	}
}

func TestMCPNeedsAToken(t *testing.T) {
	s := newSite(t, "user-a")

	res, err := s.browser.Post(s.url+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token = %d, want 401", res.StatusCode)
	}
	// The client learns where to authorize from this header.
	want := s.url + "/.well-known/oauth-protected-resource"
	if got := res.Header.Get("WWW-Authenticate"); !strings.Contains(got, want) {
		t.Errorf("WWW-Authenticate = %q, want it to name %q", got, want)
	}
}

func TestKnowledgeBaseIsPerUser(t *testing.T) {
	a := newSite(t, "user-a")
	_, accessA, _ := a.signIn()
	if _, err := a.connectMCP(accessA).CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "cram_topic_upsert",
		Arguments: map[string]any{"id": "mine", "content": "c"},
	}); err != nil {
		t.Fatal(err)
	}

	// A second user of the same server sees none of the first user's topics.
	b := newSite(t, "user-b")
	_, accessB, _ := b.signIn()
	res, err := b.connectMCP(accessB).CallTool(context.Background(), &mcp.CallToolParams{Name: "cram_topic_list"})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Content[0].(*mcp.TextContent).Text; got != `{"topics":[]}` {
		t.Errorf("second user sees %s", got)
	}
}

func TestTokenForAnotherServerIsRejected(t *testing.T) {
	s := newSite(t, "user-a")
	a := newAuthServer(&config{baseURL: s.url})
	other := a.sign(&claims{Typ: "access", Aud: "https://example.com/mcp", Sub: "user-a",
		Scope: scopeCram, Exp: 1 << 40})
	if _, err := a.verifyToken(context.Background(), other, nil); err == nil {
		t.Error("want a token addressed elsewhere to be rejected")
	}
}

func TestAuthorizeRejectsBadRequests(t *testing.T) {
	s := newSite(t, "user-a")
	clientID := s.register("Test Client", redirectURI)
	_, challenge := pkce()

	// An unregistered redirect URI never gets an error redirected to it.
	res := s.get("/authorize?" + url.Values{
		"response_type": {"code"}, "client_id": {clientID},
		"redirect_uri":   {"http://evil.example/callback"},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"},
	}.Encode())
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("unregistered redirect_uri = %d, want 400", res.StatusCode)
	}
	if s.clientRedirect != nil {
		t.Error("an unregistered redirect URI was followed")
	}

	// A client that skips PKCE is turned away.
	s.browser.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		s.clientRedirect = req.URL
		return http.ErrUseLastResponse
	}
	res = s.get("/authorize?" + url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirectURI},
	}.Encode())
	body(t, res)
	if s.clientRedirect == nil || s.clientRedirect.Query().Get("error") != "invalid_request" {
		t.Errorf("missing PKCE = %v, want an invalid_request redirect", s.clientRedirect)
	}
}

func TestConsentIsPerClient(t *testing.T) {
	s := newSite(t, "user-a")
	s.signIn()

	// The user is signed in now, but a second client still has to be approved,
	// so a client someone else registered cannot ride the session.
	other := s.register("Another Client", redirectURI)
	_, challenge := pkce()
	res := s.get(s.authorizeURL(other, challenge))
	page := body(t, res)
	if s.clientRedirect != nil {
		t.Fatal("a new client got a code without consent")
	}
	if !strings.Contains(page, "Another Client") || !strings.Contains(page, "Approve") {
		t.Errorf("want a consent page for the new client, got %s", page)
	}
}

func TestCodeIsSingleUse(t *testing.T) {
	s := newSite(t, "user-a")
	clientID := s.register("Test Client", redirectURI)
	verifier, challenge := pkce()
	code := s.authorize(clientID, challenge)

	res := s.exchange(clientID, code, verifier)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("first exchange = %d", res.StatusCode)
	}
	refresh, _ := decode(t, res)["refresh_token"].(string)

	res = s.exchange(clientID, code, verifier)
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("second exchange = %d, want 400", res.StatusCode)
	}
	body(t, res)

	// Replaying the code revokes what the first exchange handed out.
	res = s.postForm("/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("refresh after a replayed code = %d, want 400", res.StatusCode)
	}
	body(t, res)
}

func TestWrongVerifierIsRejected(t *testing.T) {
	s := newSite(t, "user-a")
	clientID := s.register("Test Client", redirectURI)
	_, challenge := pkce()
	code := s.authorize(clientID, challenge)

	res := s.exchange(clientID, code, token())
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("wrong code_verifier = %d, want 400", res.StatusCode)
	}
	body(t, res)
}

func TestRefreshRotatesAndReuseRevokes(t *testing.T) {
	s := newSite(t, "user-a")
	_, _, refresh := s.signIn()

	res := s.postForm("/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("refresh = %d %s", res.StatusCode, body(t, res))
	}
	next, _ := decode(t, res)["refresh_token"].(string)
	if next == refresh {
		t.Error("refresh token was not rotated")
	}

	// Using the old token again means it leaked, so the new one dies too.
	res = s.postForm("/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("reused refresh token = %d, want 400", res.StatusCode)
	}
	body(t, res)

	res = s.postForm("/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {next}})
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("refresh token from a revoked family = %d, want 400", res.StatusCode)
	}
	body(t, res)
}

func TestRegisterChecksRedirectURIs(t *testing.T) {
	s := newSite(t, "user-a")
	for _, bad := range []string{"http://example.com/cb", "javascript:alert(1)", "not a uri"} {
		b, _ := json.Marshal(map[string]any{"redirect_uris": []string{bad}})
		res, err := s.browser.Post(s.url+"/register", "application/json", strings.NewReader(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusBadRequest {
			t.Errorf("register %q = %d, want 400", bad, res.StatusCode)
		}
		body(t, res)
	}
}

func TestMetadata(t *testing.T) {
	s := newSite(t, "user-a")

	got := decode(t, s.get("/.well-known/oauth-protected-resource"))
	if got["resource"] != s.url+"/mcp" {
		t.Errorf("resource = %v", got["resource"])
	}
	if servers, _ := got["authorization_servers"].([]any); len(servers) != 1 || servers[0] != s.url {
		t.Errorf("authorization_servers = %v", got["authorization_servers"])
	}

	got = decode(t, s.get("/.well-known/oauth-authorization-server"))
	for k, want := range map[string]string{
		"issuer":                 s.url,
		"authorization_endpoint": s.url + "/authorize",
		"token_endpoint":         s.url + "/token",
		"registration_endpoint":  s.url + "/register",
	} {
		if got[k] != want {
			t.Errorf("%s = %v, want %v", k, got[k], want)
		}
	}
}

func TestLocalRunNeedsNoToken(t *testing.T) {
	server := httptest.NewServer(newMux(nil))
	defer server.Close()

	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0.0.1"}, nil).
		Connect(context.Background(), &mcp.StreamableClientTransport{
			Endpoint:             server.URL + "/mcp",
			DisableStandaloneSSE: true,
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "cram_topic_list"})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Content[0].(*mcp.TextContent).Text; got != `{"topics":[]}` {
		t.Errorf("topic list = %s", got)
	}
}

func TestMatchRedirect(t *testing.T) {
	registered := []string{"https://app.example/cb", "http://127.0.0.1:8080/callback"}
	for _, tc := range []struct {
		want string
		ok   bool
	}{
		{"https://app.example/cb", true},
		{"https://app.example/cb2", false},
		{"https://evil.example/cb", false},
		// A loopback client only learns its port when it opens its listener.
		{"http://127.0.0.1:51234/callback", true},
		{"http://127.0.0.1:51234/other", false},
		{"https://127.0.0.1:51234/callback", false},
	} {
		if got := matchRedirect(registered, tc.want); got != tc.ok {
			t.Errorf("matchRedirect(%q) = %v, want %v", tc.want, got, tc.ok)
		}
	}
}
