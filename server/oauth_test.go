package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	idptypes "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeIdp stands in for the Cognito user pool. It keeps one code and one
// session per user, and spends both when the user signs in.
type fakeIdp struct {
	mu      sync.Mutex
	users   map[string]*fakeUser
	nextSub string
	sends   int
}

type fakeUser struct {
	sub       string
	confirmed bool
	code      string
	session   string
}

// newFakeIdp hands the given subject to the first user that signs up.
func newFakeIdp(sub string) *fakeIdp {
	return &fakeIdp{users: map[string]*fakeUser{}, nextSub: sub}
}

// code returns the last code that the pool emailed to an address.
func (f *fakeIdp) code(email string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u := f.users[email]; u != nil {
		return u.code
	}
	return ""
}

// sub returns the Cognito subject of a user, or an empty string.
func (f *fakeIdp) sub(email string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u := f.users[email]; u != nil {
		return u.sub
	}
	return ""
}

// send stores a fresh code and session. The caller holds the lock.
func (f *fakeIdp) send(u *fakeUser, kind string) string {
	f.sends++
	u.code = fmt.Sprintf("%06d", f.sends)
	u.session = kind + "-" + token()
	return u.session
}

func (f *fakeIdp) tokens(u *fakeUser) *idptypes.AuthenticationResultType {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + u.sub + `"}`))
	return &idptypes.AuthenticationResultType{IdToken: aws.String("h." + payload + ".sig")}
}

func (f *fakeIdp) SignUp(
	_ context.Context, in *cognitoidentityprovider.SignUpInput,
	_ ...func(*cognitoidentityprovider.Options),
) (*cognitoidentityprovider.SignUpOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	email := aws.ToString(in.Username)
	u := f.users[email]
	if u != nil && u.confirmed {
		return nil, &idptypes.UsernameExistsException{}
	}
	if u == nil {
		u = &fakeUser{sub: f.nextSub}
		if u.sub == "" {
			u.sub = uuid.NewString()
		}
		f.nextSub = ""
		f.users[email] = u
	}
	return &cognitoidentityprovider.SignUpOutput{
		UserSub: aws.String(u.sub),
		Session: aws.String(f.send(u, "signup")),
	}, nil
}

func (f *fakeIdp) ConfirmSignUp(
	_ context.Context, in *cognitoidentityprovider.ConfirmSignUpInput,
	_ ...func(*cognitoidentityprovider.Options),
) (*cognitoidentityprovider.ConfirmSignUpOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.users[aws.ToString(in.Username)]
	if u == nil || u.session == "" || aws.ToString(in.Session) != u.session {
		return nil, &idptypes.NotAuthorizedException{}
	}
	if aws.ToString(in.ConfirmationCode) != u.code {
		return nil, &idptypes.CodeMismatchException{}
	}
	u.confirmed = true
	u.session = "confirmed-" + token()
	return &cognitoidentityprovider.ConfirmSignUpOutput{
		Session: aws.String(u.session),
	}, nil
}

func (f *fakeIdp) InitiateAuth(
	_ context.Context, in *cognitoidentityprovider.InitiateAuthInput,
	_ ...func(*cognitoidentityprovider.Options),
) (*cognitoidentityprovider.InitiateAuthOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.users[in.AuthParameters["USERNAME"]]
	if u == nil {
		return nil, &idptypes.UserNotFoundException{}
	}
	if in.Session != nil {
		if u.session == "" || aws.ToString(in.Session) != u.session {
			return nil, &idptypes.NotAuthorizedException{}
		}
		u.session = ""
		return &cognitoidentityprovider.InitiateAuthOutput{
			AuthenticationResult: f.tokens(u),
		}, nil
	}
	return &cognitoidentityprovider.InitiateAuthOutput{
		ChallengeName: idptypes.ChallengeNameTypeEmailOtp,
		Session:       aws.String(f.send(u, "signin")),
	}, nil
}

func (f *fakeIdp) RespondToAuthChallenge(
	_ context.Context, in *cognitoidentityprovider.RespondToAuthChallengeInput,
	_ ...func(*cognitoidentityprovider.Options),
) (*cognitoidentityprovider.RespondToAuthChallengeOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.users[in.ChallengeResponses["USERNAME"]]
	if u == nil || u.session == "" || aws.ToString(in.Session) != u.session {
		return nil, &idptypes.NotAuthorizedException{}
	}
	if in.ChallengeResponses["EMAIL_OTP_CODE"] != u.code {
		return nil, &idptypes.CodeMismatchException{}
	}
	u.session = ""
	return &cognitoidentityprovider.RespondToAuthChallengeOutput{
		AuthenticationResult: f.tokens(u),
	}, nil
}

type docHost struct {
	t     *testing.T
	url   string
	fetch *http.Client

	mu   sync.Mutex
	docs map[string]string
}

func newDocHost(t *testing.T) *docHost {
	t.Helper()
	h := &docHost{t: t, docs: map[string]string{}}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		doc, ok := h.docs[r.URL.Path]
		h.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, doc)
	}))
	t.Cleanup(server.Close)
	h.url = server.URL
	h.fetch = &http.Client{
		Transport: server.Client().Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("a client_id document must not redirect")
		},
	}
	return h
}

func (h *docHost) put(path string, doc map[string]any) string {
	h.t.Helper()
	id := h.url + path
	if _, ok := doc["client_id"]; !ok {
		doc["client_id"] = id
	}
	b, err := json.Marshal(doc)
	if err != nil {
		h.t.Fatal(err)
	}
	h.mu.Lock()
	h.docs[path] = string(b)
	h.mu.Unlock()
	return id
}

func (h *docHost) client(name string, redirects ...string) string {
	h.t.Helper()
	path := "/" + strings.ReplaceAll(strings.ToLower(name), " ", "-") + ".json"
	return h.put(path, map[string]any{"client_name": name, "redirect_uris": redirects})
}

type site struct {
	t              *testing.T
	url            string
	sub            string
	email          string
	idp            *fakeIdp
	cfg            *config
	pool           *pgxpool.Pool
	browser        *http.Client
	docs           *docHost
	clientRedirect *url.URL
	logs           *logSink
	start          func()
}

func newSite(t *testing.T) *site {
	t.Helper()
	pool := testDB(t)
	sub := uuid.NewString()

	var s site
	var mux http.Handler
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	s.t = t
	s.url = server.URL
	s.sub = sub
	s.email = uuid.NewString() + "@example.com"
	s.idp = newFakeIdp(sub)
	s.pool = pool
	s.docs = newDocHost(t)
	s.logs = &logSink{}
	cfg := &config{
		baseURL:       server.URL,
		cognitoClient: "cognito-client",
		signingKey:    []byte(token()),
		fetch:         s.docs.fetch,
	}
	s.cfg = cfg
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("logs: %v", s.logs.lines(t))
		}
	})
	s.start = func() { mux = newMux(cfg, pool, s.idp, newLogger(s.logs)) }
	s.start()
	t.Cleanup(s.wipe)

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

func (s *site) wipe() {
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	ids := []string{s.sub}
	var userId string
	err := s.pool.QueryRow(ctx,
		"SELECT id FROM users WHERE cognito_sub = $1", s.sub).Scan(&userId)
	if err == nil {
		ids = append(ids, userId)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		s.t.Errorf("cannot read the user: %v", err)
	}

	for _, table := range []string{"authorization_codes", "refresh_grants", "authorized_clients", "topics"} {
		for _, id := range ids {
			if _, err := s.pool.Exec(ctx, "DELETE FROM "+table+" WHERE user_id = $1", id); err != nil {
				s.t.Errorf("cannot clean %s: %v", table, err)
			}
		}
	}
	if _, err := s.pool.Exec(ctx, "DELETE FROM users WHERE cognito_sub = $1", s.sub); err != nil {
		s.t.Errorf("cannot clean users: %v", err)
	}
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

const redirectURI = "http://127.0.0.1:1/callback"

func pkce() (verifier, challenge string) {
	verifier = token()
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func (s *site) authorizeURL(clientId, challenge string) string {
	return "/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {clientId},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"client-state"},
	}.Encode()
}

var requestField = regexp.MustCompile(`name="request" value="([^"]+)"`)

var codeFormRe = regexp.MustCompile(
	`action="(/login/[^"]+)">\s*<input type="hidden" name="request" value="([^"]+)"`)

// sendCode asks for a code. It returns where the code page posts, and the
// hidden field that carries the Cognito session there.
func (s *site) sendCode(next string) (action, request string) {
	s.t.Helper()
	res := s.postForm("/login", url.Values{"email": {s.email}, "next": {next}})
	page := body(s.t, res)
	if res.StatusCode != http.StatusOK {
		s.t.Fatalf("POST /login = %d %s", res.StatusCode, page)
	}
	m := codeFormRe.FindStringSubmatch(page)
	if m == nil {
		s.t.Fatalf("the code page has no code form: %s", page)
	}
	return m[1], m[2]
}

// signInBrowser walks the two sign in pages and leaves a session cookie in the
// jar.
func (s *site) signInBrowser() {
	s.t.Helper()
	action, request := s.sendCode("/")
	res := s.postForm(action, url.Values{
		"request": {request}, "code": {s.idp.code(s.email)},
	})
	page := body(s.t, res)
	if res.StatusCode != http.StatusOK {
		s.t.Fatalf("POST %s = %d %s", action, res.StatusCode, page)
	}
	if !s.hasSession() {
		s.t.Fatalf("sign in set no session cookie: %s", page)
	}
}

func (s *site) hasSession() bool {
	s.t.Helper()
	u, err := url.Parse(s.url)
	if err != nil {
		s.t.Fatal(err)
	}
	for _, c := range s.browser.Jar.Cookies(u) {
		if c.Name == sessionCookie {
			return true
		}
	}
	return false
}

func (s *site) authorize(clientId, challenge string) string {
	s.t.Helper()
	if !s.hasSession() {
		s.signInBrowser()
	}
	res := s.get(s.authorizeURL(clientId, challenge))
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

func (s *site) exchange(clientId, code, verifier string) *http.Response {
	s.t.Helper()
	return s.postForm("/token", url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {clientId},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
	})
}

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

func (s *site) signer() *authServer {
	s.t.Helper()
	return newAuthServer(s.cfg, s.pool, s.idp, newLogger(io.Discard))
}

func (s *site) accessTokenFor(user string) string {
	s.t.Helper()
	return s.signer().sign(&claims{
		Typ: "access",
		Aud: s.url + "/mcp",
		Sub: user,
		Exp: time.Now().Add(accessLife).Unix(),
	})
}

func (s *site) mcpStatus(accessToken string) int {
	s.t.Helper()
	req, err := http.NewRequest(http.MethodPost, s.url+"/mcp", strings.NewReader(`{}`))
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	res, err := s.browser.Do(req)
	if err != nil {
		s.t.Fatalf("POST /mcp: %v", err)
	}
	body(s.t, res)
	return res.StatusCode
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

type signInResult struct {
	clientId     string
	accessToken  string
	refreshToken string
}

func (s *site) signIn() signInResult {
	s.t.Helper()
	clientId := s.docs.client("Test Client", redirectURI)
	verifier, challenge := pkce()
	code := s.authorize(clientId, challenge)
	res := s.exchange(clientId, code, verifier)
	if res.StatusCode != http.StatusOK {
		s.t.Fatalf("token = %d %s", res.StatusCode, body(s.t, res))
	}
	out := decode(s.t, res)
	access, _ := out["access_token"].(string)
	refresh, _ := out["refresh_token"].(string)
	if access == "" || refresh == "" {
		s.t.Fatalf("token response missing tokens: %v", out)
	}
	return signInResult{
		clientId:     clientId,
		accessToken:  access,
		refreshToken: refresh,
	}
}

func TestMCPNeedsAToken(t *testing.T) {
	t.Parallel()
	s := newSite(t)

	res, err := s.browser.Post(s.url+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token = %d, want 401", res.StatusCode)
	}
	want := s.url + "/.well-known/oauth-protected-resource"
	if got := res.Header.Get("WWW-Authenticate"); !strings.Contains(got, want) {
		t.Errorf("WWW-Authenticate = %q, want it to name %q", got, want)
	}
}

func TestKnowledgeBaseIsPerUser(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	access := s.signIn().accessToken
	res, err := s.connectMCP(access).CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "topic_create",
		Arguments: map[string]any{"content": "c"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("create topic = %q", res.Content[0].(*mcp.TextContent).Text)
	}

	other := s.connectMCP(s.accessTokenFor(uuid.NewString()))
	res, err = other.CallTool(context.Background(), &mcp.CallToolParams{Name: "topic_list"})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Content[0].(*mcp.TextContent).Text; got != `{"topics":[]}` {
		t.Errorf("second user sees %s", got)
	}
}

func TestSignInMapsTheCognitoSubToOneUser(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	access := s.signIn().accessToken

	a := s.signer()
	c, err := a.unsign(access, "access")
	if err != nil {
		t.Fatal(err)
	}
	if c.Sub == s.sub {
		t.Error("the access token carries the cognito sub")
	}

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	var userId string
	err = s.pool.QueryRow(ctx,
		"SELECT id FROM users WHERE cognito_sub = $1", s.sub).Scan(&userId)
	if err != nil {
		t.Fatalf("sign in stored no user: %v", err)
	}
	if c.Sub != userId {
		t.Errorf("token subject = %q, want the user id %q", c.Sub, userId)
	}

	s.signInBrowser()
	var users int
	err = s.pool.QueryRow(ctx,
		"SELECT count(*) FROM users WHERE cognito_sub = $1", s.sub).Scan(&users)
	if err != nil {
		t.Fatal(err)
	}
	if users != 1 {
		t.Errorf("a second sign in left %d user rows, want 1", users)
	}
}

func TestANewUserSignsUpAndSignsIn(t *testing.T) {
	t.Parallel()
	s := newSite(t)

	page := body(t, s.get("/login"))
	if !strings.Contains(page, `name="email"`) {
		t.Fatalf("want an email form, got %s", page)
	}

	action, request := s.sendCode("/")
	if action != "/login/signup" {
		t.Errorf("a new user posts to %q, want /login/signup", action)
	}
	if s.idp.code(s.email) == "" {
		t.Fatal("the pool emailed no code")
	}
	res := s.postForm(action, url.Values{
		"request": {request}, "code": {s.idp.code(s.email)},
	})
	body(t, res)
	if !s.hasSession() {
		t.Error("a new user got no session cookie")
	}

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	var users int
	err := s.pool.QueryRow(ctx,
		"SELECT count(*) FROM users WHERE cognito_sub = $1", s.sub).Scan(&users)
	if err != nil {
		t.Fatal(err)
	}
	if users != 1 {
		t.Errorf("sign up left %d user rows, want 1", users)
	}
}

func TestAReturningUserSignsInWithASecondCode(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.signInBrowser()
	first := s.idp.code(s.email)

	body(t, s.get("/logout"))
	if s.hasSession() {
		t.Fatal("logout kept the session cookie")
	}

	action, request := s.sendCode("/")
	if action != "/login/signin" {
		t.Errorf("a returning user posts to %q, want /login/signin", action)
	}
	second := s.idp.code(s.email)
	if second == first {
		t.Error("the returning user got the same code again")
	}
	body(t, s.postForm(action, url.Values{
		"request": {request}, "code": {second},
	}))
	if !s.hasSession() {
		t.Error("the returning user got no session cookie")
	}
	if got := s.idp.sub(s.email); got != s.sub {
		t.Errorf("the returning user has subject %q, want %q", got, s.sub)
	}
}

func TestAWrongCodeIsRejected(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	action, request := s.sendCode("/")

	res := s.postForm(action, url.Values{
		"request": {request}, "code": {"000000"},
	})
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("a wrong code = %d, want 400", res.StatusCode)
	}
	body(t, res)
	if s.hasSession() {
		t.Error("a wrong code signed the user in")
	}
}

func TestAnExpiredSignInIsRejected(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.sendCode("/")

	expired := s.signer().sign(&claims{
		Typ:     "signup",
		Exp:     time.Now().Add(-time.Minute).Unix(),
		Nonce:   token(),
		Return:  "/",
		Email:   s.email,
		Session: "stale",
	})
	res := s.postForm("/login/signup", url.Values{
		"request": {expired}, "code": {s.idp.code(s.email)},
	})
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("an expired sign in = %d, want 400", res.StatusCode)
	}
	body(t, res)
	if s.hasSession() {
		t.Error("an expired sign in set a session cookie")
	}
}

func TestASignInFromAnotherBrowserIsRejected(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	action, request := s.sendCode("/")
	code := s.idp.code(s.email)

	// The nonce lives in a cookie, so a jar without it stands in for another
	// browser.
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	s.browser.Jar = jar

	res := s.postForm(action, url.Values{"request": {request}, "code": {code}})
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("a sign in from another browser = %d, want 400", res.StatusCode)
	}
	body(t, res)
	if s.hasSession() {
		t.Error("a sign in from another browser set a session cookie")
	}
}

func TestResendReplacesTheCode(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	staleAction, stale := s.sendCode("/")
	first := s.idp.code(s.email)

	freshAction, fresh := s.sendCode("/")
	second := s.idp.code(s.email)
	if second == first {
		t.Fatal("the resent code matches the first one")
	}

	res := s.postForm(staleAction, url.Values{"request": {stale}, "code": {first}})
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("the code from before a resend = %d, want 400", res.StatusCode)
	}
	body(t, res)

	res = s.postForm(freshAction, url.Values{"request": {fresh}, "code": {second}})
	body(t, res)
	if !s.hasSession() {
		t.Error("the resent code did not sign the user in")
	}
}

func TestSignInReturnsToTheAuthorizeRequest(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	clientId := s.docs.client("Test Client", redirectURI)
	_, challenge := pkce()
	next := s.authorizeURL(clientId, challenge)

	action, request := s.sendCode(next)
	page := body(t, s.postForm(action, url.Values{
		"request": {request}, "code": {s.idp.code(s.email)},
	}))
	if !strings.Contains(page, "Approve") {
		t.Errorf("want the consent page after sign in, got %s", page)
	}
}

func TestSignInIgnoresAnOffsiteNext(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	action, request := s.sendCode("//evil.example/")

	res := s.postForm(action, url.Values{
		"request": {request}, "code": {s.idp.code(s.email)},
	})
	body(t, res)
	if got := res.Request.URL.Path; got != "/" {
		t.Errorf("sign in landed on %q, want /", got)
	}
}

func TestTokenForAnotherServerIsRejected(t *testing.T) {
	t.Parallel()
	a := newAuthServer(&config{baseURL: "https://cram.example"}, nil, nil, newLogger(io.Discard))
	other := a.sign(&claims{Typ: "access", Aud: "https://example.com/mcp",
		Sub: "user-a", Exp: 1 << 40})
	if _, err := a.verifyToken(context.Background(), other, nil); err == nil {
		t.Error("want a token addressed elsewhere to be rejected")
	}
}

func TestAuthorizeRejectsBadRequests(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	clientId := s.docs.client("Test Client", redirectURI)
	_, challenge := pkce()

	res := s.get("/authorize?" + url.Values{
		"response_type": {"code"}, "client_id": {clientId},
		"redirect_uri":   {"http://evil.example/callback"},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"},
	}.Encode())
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("unregistered redirect_uri = %d, want 400", res.StatusCode)
	}
	if s.clientRedirect != nil {
		t.Error("an unregistered redirect URI was followed")
	}

	s.browser.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		s.clientRedirect = req.URL
		return http.ErrUseLastResponse
	}
	res = s.get("/authorize?" + url.Values{
		"response_type": {"code"}, "client_id": {clientId}, "redirect_uri": {redirectURI},
	}.Encode())
	body(t, res)
	if s.clientRedirect == nil || s.clientRedirect.Query().Get("error") != "invalid_request" {
		t.Errorf("missing PKCE = %v, want an invalid_request redirect", s.clientRedirect)
	}
}

func TestConsentIsPerClient(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.signIn()

	other := s.docs.client("Another Client", redirectURI)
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
	t.Parallel()
	s := newSite(t)
	clientId := s.docs.client("Test Client", redirectURI)
	verifier, challenge := pkce()
	code := s.authorize(clientId, challenge)

	res := s.exchange(clientId, code, verifier)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("first exchange = %d", res.StatusCode)
	}
	refresh, _ := decode(t, res)["refresh_token"].(string)

	res = s.exchange(clientId, code, verifier)
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("second exchange = %d, want 400", res.StatusCode)
	}
	body(t, res)

	res = s.postForm("/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("refresh after a replayed code = %d, want 400", res.StatusCode)
	}
	body(t, res)
}

func TestWrongVerifierIsRejected(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	clientId := s.docs.client("Test Client", redirectURI)
	verifier, challenge := pkce()
	code := s.authorize(clientId, challenge)

	res := s.exchange(clientId, code, token())
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("wrong code_verifier = %d, want 400", res.StatusCode)
	}
	body(t, res)

	res = s.exchange(clientId, code, verifier)
	if res.StatusCode != http.StatusOK {
		t.Errorf("retry after a wrong code_verifier = %d, want 200", res.StatusCode)
	}
	body(t, res)
}

func TestRefreshRotatesAndReuseRevokes(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	refresh := s.signIn().refreshToken

	res := s.postForm("/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("refresh = %d %s", res.StatusCode, body(t, res))
	}
	next, _ := decode(t, res)["refresh_token"].(string)
	if next == refresh {
		t.Error("refresh token was not rotated")
	}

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

func TestExpiredCodeIsRejected(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	clientId := s.docs.client("Test Client", redirectURI)
	verifier, challenge := pkce()

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	code := token()
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO authorization_codes (
			id, code_hash, grant_id, user_id, client_id,
			redirect_uri, code_challenge, used, expires_at
		) VALUES (
			@id, @code_hash, @grant_id, @user_id, @client_id,
			@redirect_uri, @code_challenge, false, @expires_at
		)
	`, pgx.NamedArgs{
		"id":             uuid.NewString(),
		"code_hash":      codeHash(code),
		"grant_id":       uuid.NewString(),
		"user_id":        s.sub,
		"client_id":      clientId,
		"redirect_uri":   redirectURI,
		"code_challenge": challenge,
		"expires_at":     time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	res := s.exchange(clientId, code, verifier)
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("expired code = %d, want 400", res.StatusCode)
	}
	body(t, res)
}

func TestCodeIsBoundToItsClient(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	clientId := s.docs.client("Test Client", redirectURI)
	thief := s.docs.client("Thief", redirectURI)
	verifier, challenge := pkce()
	code := s.authorize(clientId, challenge)

	res := s.exchange(thief, code, verifier)
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("another client redeemed the code = %d, want 400", res.StatusCode)
	}
	body(t, res)

	res = s.exchange(clientId, code, verifier)
	if res.StatusCode != http.StatusOK {
		t.Errorf("the client that earned the code = %d, want 200", res.StatusCode)
	}
	body(t, res)
}

func TestCodeIsBoundToOneRedirectURI(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	const other = "http://127.0.0.1:1/other"
	clientId := s.docs.client("Test Client", redirectURI, other)
	verifier, challenge := pkce()
	code := s.authorize(clientId, challenge)

	res := s.postForm("/token", url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {clientId},
		"redirect_uri":  {other},
		"code_verifier": {verifier},
	})
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("a different registered redirect_uri = %d, want 400", res.StatusCode)
	}
	body(t, res)
}

func TestTokensAreNotInterchangeable(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	signedIn := s.signIn()

	if got := s.mcpStatus(signedIn.refreshToken); got != http.StatusUnauthorized {
		t.Errorf("a refresh token at /mcp = %d, want 401", got)
	}

	session := s.signer().sign(&claims{
		Typ: "session",
		Sub: uuid.NewString(),
		Exp: time.Now().Add(sessionLife).Unix(),
	})
	if got := s.mcpStatus(session); got != http.StatusUnauthorized {
		t.Errorf("a session token at /mcp = %d, want 401", got)
	}

	res := s.postForm("/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {signedIn.accessToken},
	})
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("an access token used to refresh = %d, want 400", res.StatusCode)
	}
	body(t, res)
}

func TestAccessTokenClaimsCannotBeEdited(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	access := s.signIn().accessToken

	parts := strings.Split(access, ".")
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var c claims
	if err := json.Unmarshal(payload, &c); err != nil {
		t.Fatal(err)
	}
	c.Sub = uuid.NewString()
	forged := parts[0] + "." +
		base64.RawURLEncoding.EncodeToString([]byte(marshal(&c))) + "." + parts[2]

	if got := s.mcpStatus(forged); got != http.StatusUnauthorized {
		t.Errorf("a token with someone else's subject = %d, want 401", got)
	}
}

func TestExpiredAccessTokenIsRejected(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	expired := s.signer().sign(&claims{
		Typ: "access",
		Aud: s.url + "/mcp",
		Sub: uuid.NewString(),
		Exp: time.Now().Add(-time.Minute).Unix(),
	})
	if got := s.mcpStatus(expired); got != http.StatusUnauthorized {
		t.Errorf("an expired access token = %d, want 401", got)
	}
}

func TestConsentBelongsToTheSignedInUser(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	signedIn := s.signIn()

	forged := s.signer().sign(&claims{
		Typ:    "consent",
		Exp:    time.Now().Add(redirectLife).Unix(),
		Sub:    uuid.NewString(),
		Client: signedIn.clientId,
		Return: redirectURI,
	})
	res := s.postForm("/consent", url.Values{"request": {forged}, "action": {"approve"}})
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("a consent form issued to another user = %d, want 400", res.StatusCode)
	}
	body(t, res)
	if s.clientRedirect != nil {
		t.Error("the forged consent form reached the client")
	}
}

func TestGrantsSurviveARestart(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	signedIn := s.signIn()
	s.start()

	res := s.postForm("/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {signedIn.refreshToken}})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("refresh after a restart = %d %s", res.StatusCode, body(t, res))
	}
	body(t, res)

	_, challenge := pkce()
	body(t, s.get(s.authorizeURL(signedIn.clientId, challenge)))
	if s.clientRedirect == nil {
		t.Fatal("the client had to consent again after a restart")
	}
	s.clientRedirect = nil
}

func (s *site) authorizeStatus(clientId string) int {
	s.t.Helper()
	_, challenge := pkce()
	res := s.get(s.authorizeURL(clientId, challenge))
	body(s.t, res)
	if s.clientRedirect != nil {
		s.clientRedirect = nil
		s.t.Error("a rejected client was redirected to anyway")
	}
	return res.StatusCode
}

func TestBadClientDocumentsAreRejected(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	for _, tc := range []struct {
		name string
		path string
		doc  map[string]any
	}{{
		name: "a redirect URI on another host",
		path: "/bad-host.json",
		doc:  map[string]any{"client_name": "Bad Client", "redirect_uris": []string{"http://example.com/cb"}},
	}, {
		name: "a redirect URI that is not a URI",
		path: "/bad-uri.json",
		doc:  map[string]any{"client_name": "Bad Client", "redirect_uris": []string{"not a uri"}},
	}, {
		name: "a document naming someone else's client_id",
		path: "/liar.json",
		doc: map[string]any{
			"client_id":     "https://someone.else.example/client.json",
			"client_name":   "Liar",
			"redirect_uris": []string{redirectURI},
		},
	}, {
		name: "no document at that URL",
		path: "/missing.json",
	}} {
		id := s.docs.url + tc.path
		if tc.doc != nil {
			id = s.docs.put(tc.path, tc.doc)
		}
		if got := s.authorizeStatus(id); got != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", tc.name, got)
		}
	}
}

func TestCheckClientId(t *testing.T) {
	for _, tc := range []struct {
		id string
		ok bool
	}{
		{"https://app.example/client.json", true},
		{"https://app.example/a/b/client.json", true},
		{"http://app.example/client.json", false},
		{"https://app.example", false},
		{"https://app.example/", false},
		{"https://user:pw@app.example/client.json", false},
		{"https://app.example/client.json#frag", false},
		{"not a url", false},
		{"", false},
	} {
		if err := checkClientId(tc.id); (err == nil) != tc.ok {
			t.Errorf("checkClientId(%q) = %v, want ok=%v", tc.id, err, tc.ok)
		}
	}
}

func TestBlockedAddresses(t *testing.T) {
	for _, tc := range []struct {
		address string
		ok      bool
	}{
		{"93.184.216.34:443", true},
		{"[2606:2800:220:1:248:1893:25c8:1946]:443", true},
		{"127.0.0.1:443", false},
		{"[::1]:443", false},
		{"10.0.0.1:443", false},
		{"192.168.1.1:443", false},
		{"172.16.0.1:443", false},
		{"169.254.169.254:443", false},
		{"0.0.0.0:443", false},
		{"[fd00::1]:443", false},
		{"224.0.0.1:443", false},
	} {
		if err := blockPrivate("tcp", tc.address, nil); (err == nil) != tc.ok {
			t.Errorf("blockPrivate(%q) = %v, want ok=%v", tc.address, err, tc.ok)
		}
	}
}

func TestMetadata(t *testing.T) {
	t.Parallel()
	s := newSite(t)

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
	} {
		if got[k] != want {
			t.Errorf("%s = %v, want %v", k, got[k], want)
		}
	}
	if got["client_id_metadata_document_supported"] != true {
		t.Error("metadata does not advertise Client Id Metadata Document support")
	}
	if _, ok := got["registration_endpoint"]; ok {
		t.Error("metadata still advertises a registration endpoint")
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
		{"http://127.0.0.1:51234/callback", true},
		{"http://127.0.0.1:51234/other", false},
		{"https://127.0.0.1:51234/callback", false},
	} {
		if got := matchRedirect(registered, tc.want); got != tc.ok {
			t.Errorf("matchRedirect(%q) = %v, want %v", tc.want, got, tc.ok)
		}
	}
}
