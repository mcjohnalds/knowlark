package knowlark

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type fakeMailer struct {
	mu   sync.Mutex
	sent map[string][]string
	err  error
}

func newFakeMailer() *fakeMailer {
	return &fakeMailer{sent: map[string][]string{}}
}

func (f *fakeMailer) SendEmail(
	_ context.Context, in *sesv2.SendEmailInput,
	_ ...func(*sesv2.Options),
) (*sesv2.SendEmailOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	body := aws.ToString(in.Content.Simple.Body.Text.Data)
	for _, to := range in.Destination.ToAddresses {
		f.sent[to] = append(f.sent[to], body)
	}
	return &sesv2.SendEmailOutput{}, nil
}

func (f *fakeMailer) failEverySend(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

var sixDigits = regexp.MustCompile(`\b\d{6}\b`)

func (f *fakeMailer) readOneTimePassword(emailAddress string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	sent := f.sent[emailAddress]
	if len(sent) == 0 {
		return ""
	}
	return sixDigits.FindString(sent[len(sent)-1])
}

func (f *fakeMailer) countSends(emailAddress string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent[emailAddress])
}

func (f *fakeMailer) countAddresses() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

type docHost struct {
	url   string
	fetch *http.Client

	mu    sync.Mutex
	docs  map[string]string
	moved map[string]string
}

func newDocHost(t *testing.T) *docHost {
	t.Helper()
	h := &docHost{docs: map[string]string{}, moved: map[string]string{}}
	server := httptest.NewTLSServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.mu.Lock()
			to, moved := h.moved[r.URL.Path]
			doc, ok := h.docs[r.URL.Path]
			h.mu.Unlock()
			if moved {
				http.Redirect(w, r, to, http.StatusFound)
				return
			}
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, doc)
		}),
	)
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

func (h *docHost) putRaw(path, doc string) string {
	h.mu.Lock()
	h.docs[path] = doc
	h.mu.Unlock()
	return h.url + path
}

func (h *docHost) move(path, to string) string {
	h.mu.Lock()
	h.moved[path] = to
	h.mu.Unlock()
	return h.url + path
}

func (h *docHost) put(path string, doc map[string]any) string {
	if _, ok := doc["client_id"]; !ok {
		doc["client_id"] = h.url + path
	}
	return h.putRaw(path, marshalJSON(doc))
}

func (h *docHost) client(name string, redirects ...string) string {
	path := "/" + strings.ReplaceAll(strings.ToLower(name), " ", "-") + ".json"
	return h.put(path, map[string]any{
		"client_name":   name,
		"redirect_uris": redirects,
	})
}

type testSite struct {
	t              *testing.T
	url            string
	origin         *url.URL
	emailAddress   string
	mail           *fakeMailer
	cfg            *ServerConfig
	auth           *authServer
	pool           *pgxpool.Pool
	browser        *http.Client
	docs           *docHost
	clientRedirect *url.URL
	logs           *logSink
	clock          *testClock
	start          func()
}

func newTestSite(t *testing.T) *testSite {
	t.Helper()
	pool := testDSQL(t)

	var s testSite
	var mux atomic.Pointer[http.Handler]
	server := httptest.NewTLSServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			(*mux.Load()).ServeHTTP(w, r)
		}),
	)
	t.Cleanup(server.Close)

	origin, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}

	s.t = t
	s.url = server.URL
	s.origin = origin
	s.emailAddress = uuid.NewString() + "@example.com"
	s.mail = newFakeMailer()
	s.pool = pool
	s.docs = newDocHost(t)
	s.logs = &logSink{}
	s.clock = newTestClock()
	s.cfg = &ServerConfig{
		baseURL:          server.URL,
		fromEmailAddress: uuid.NewString() + "@example.com",
		maxEmailSends:    defaultMaxEmailSends,
		enableIndexing:   true,
		signingKey:       []byte(randomToken()),
		fetch:            s.docs.fetch,
		clock:            s.clock,
	}
	s.auth = newAuthServer(s.cfg, pool, s.mail)
	s.start = func() {
		h := NewMux(s.cfg, pool, s.mail, NewLogger(s.logs))
		mux.Store(&h)
	}
	s.start()

	s.browser = server.Client()
	s.browser.Jar = jar
	s.browser.CheckRedirect = func(
		req *http.Request, via []*http.Request,
	) error {
		if strings.HasPrefix(req.URL.String(), s.url+"/") {
			return nil
		}
		s.clientRedirect = req.URL
		return http.ErrUseLastResponse
	}

	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("logs: %v", s.logs.lines(t))
		}
	})
	t.Cleanup(s.wipe)
	return &s
}

func (s *testSite) userId() string {
	s.t.Helper()
	userId, err := withDSQLTransactionResult(
		context.Background(), s.pool,
		func(ctx context.Context, tx pgx.Tx) (string, error) {
			return queryExactlyOneRow[string](ctx, tx,
				"SELECT id FROM users WHERE email_address = @email_address",
				pgx.NamedArgs{"email_address": s.emailAddress})
		})
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	if err != nil {
		s.t.Fatalf("cannot read the user: %v", err)
	}
	return userId
}

func (s *testSite) countUsers() int {
	s.t.Helper()
	n, err := withDSQLTransactionResult(
		context.Background(), s.pool,
		func(ctx context.Context, tx pgx.Tx) (int, error) {
			return queryExactlyOneRow[int](ctx, tx,
				"SELECT count(*) FROM users "+
					"WHERE email_address = @email_address",
				pgx.NamedArgs{"email_address": s.emailAddress})
		})
	if err != nil {
		s.t.Fatal(err)
	}
	return n
}

func (s *testSite) wipe() {
	userId, err := uuid.Parse(s.userId())
	if err != nil {
		return
	}
	if err := deleteUser(context.Background(), s.pool, userId); err != nil {
		s.t.Errorf("cannot clean the test user: %v", err)
	}
}

func (s *testSite) get(path string) *http.Response {
	s.t.Helper()
	res, err := s.browser.Get(s.url + path)
	if err != nil {
		s.t.Fatalf("GET %s: %v", path, err)
	}
	return res
}

func (s *testSite) postForm(path string, form url.Values) *http.Response {
	s.t.Helper()
	res, err := s.browser.PostForm(s.url+path, form)
	if err != nil {
		s.t.Fatalf("POST %s: %v", path, err)
	}
	return res
}

func readBody(t *testing.T, res *http.Response) string {
	t.Helper()
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func wantStatus(
	t *testing.T, res *http.Response, want int, what string,
) string {
	t.Helper()
	page := readBody(t, res)
	if res.StatusCode != want {
		t.Errorf("%s = %d, want %d: %s", what, res.StatusCode, want, page)
	}
	return page
}

func decodeJSON(t *testing.T, page string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(page), &out); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	return out
}

const (
	redirectURI      = "http://127.0.0.1:1/callback"
	otherRedirectURI = "http://127.0.0.1:1/other"
)

func pkce() (verifier, challenge string) {
	verifier = randomToken()
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func (s *testSite) authorizeURL(clientId, challenge string) string {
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

var challengeField = regexp.MustCompile(`name="challenge" value="([^"]+)"`)

func solveProofOfWork(nonce string, want int) string {
	for i := range 1 << 24 {
		solution := strconv.Itoa(i)
		if hashHasLeadingZeroBits(nonce, solution, want) {
			return solution
		}
	}
	return ""
}

func (s *testSite) signInForm(next string) url.Values {
	s.t.Helper()
	work := s.auth.newProofOfWork()
	return url.Values{
		"email_address": {s.emailAddress},
		"next":          {next},
		"challenge":     {work.Challenge},
		"solution":      {solveProofOfWork(work.Nonce, work.Bits)},
	}
}

func (s *testSite) askForOneTimePassword(next string) string {
	s.t.Helper()
	page := wantStatus(s.t, s.postForm("/sign-in", s.signInForm(next)),
		http.StatusOK, "POST /sign-in")
	m := requestField.FindStringSubmatch(page)
	if m == nil {
		s.t.Fatalf("the page has no sign in form: %s", page)
	}
	return m[1]
}

func (s *testSite) verify(request, password string) *http.Response {
	s.t.Helper()
	return s.postForm("/sign-in/verify", url.Values{
		"request":           {request},
		"one_time_password": {password},
	})
}

func (s *testSite) verifyFails(request, password, what string) string {
	s.t.Helper()
	page := wantStatus(
		s.t, s.verify(request, password), http.StatusBadRequest, what)
	if s.hasSession() {
		s.t.Errorf("%s set a session cookie", what)
	}
	return page
}

func (s *testSite) signInBrowser() {
	s.t.Helper()
	request := s.askForOneTimePassword("/")
	page := wantStatus(s.t,
		s.verify(request, s.mail.readOneTimePassword(s.emailAddress)),
		http.StatusOK, "POST /sign-in/verify")
	if !s.hasSession() {
		s.t.Fatalf("sign in set no session cookie: %s", page)
	}
}

func (s *testSite) hasSession() bool {
	s.t.Helper()
	for _, c := range s.browser.Jar.Cookies(s.origin) {
		if c.Name == sessionCookieName {
			return true
		}
	}
	return false
}

func (s *testSite) authorize(clientId, challenge string) string {
	s.t.Helper()
	if !s.hasSession() {
		s.signInBrowser()
	}
	page := readBody(s.t, s.get(s.authorizeURL(clientId, challenge)))
	if s.clientRedirect == nil {
		m := requestField.FindStringSubmatch(page)
		if m == nil || !strings.Contains(page, "Approve") {
			s.t.Fatalf("want the consent page, got %s", page)
		}
		readBody(s.t, s.postForm("/consent", url.Values{
			"request": {m[1]},
			"action":  {"approve"},
		}))
	}
	if s.clientRedirect == nil {
		s.t.Fatal("authorize did not redirect back to the client")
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

func (s *testSite) authorizeForResource(clientId, resource string) string {
	s.t.Helper()
	_, challenge := pkce()
	path := s.authorizeURL(clientId, challenge) +
		"&resource=" + url.QueryEscape(resource)
	readBody(s.t, s.get(path))
	back := s.clientRedirect
	s.clientRedirect = nil
	if back == nil {
		return ""
	}
	return back.Query().Get("code")
}

func (s *testSite) authorizeStatus(clientId string) int {
	s.t.Helper()
	_, challenge := pkce()
	res := s.get(s.authorizeURL(clientId, challenge))
	readBody(s.t, res)
	if s.clientRedirect != nil {
		s.clientRedirect = nil
		s.t.Error("a rejected client was redirected to anyway")
	}
	return res.StatusCode
}

func (s *testSite) exchange(clientId, code, verifier string) *http.Response {
	s.t.Helper()
	return s.postForm("/token", url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {clientId},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
	})
}

func (s *testSite) refresh(refreshToken, clientId string) *http.Response {
	s.t.Helper()
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	}
	if clientId != "" {
		form.Set("client_id", clientId)
	}
	return s.postForm("/token", form)
}

func (s *testSite) connectMCP(accessToken string) *mcp.ClientSession {
	s.t.Helper()
	return s.connectMCPWithHeader(http.Header{
		"Authorization": {"Bearer " + accessToken},
	})
}

func (s *testSite) connectMCPWithHeader(
	header http.Header,
) *mcp.ClientSession {
	s.t.Helper()
	c := *s.browser
	c.Jar = nil
	c.CheckRedirect = nil
	c.Transport = headerTransport{
		header: header,
		next:   s.browser.Transport,
	}
	impl := &mcp.Implementation{Name: "test", Version: "v0.0.1"}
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
	header := http.Header{}
	if accessToken != "" {
		header.Set("Authorization", "Bearer "+accessToken)
	}
	return s.postMCPWithHeader(header)
}

func (s *testSite) postMCPWithHeader(header http.Header) *http.Response {
	s.t.Helper()
	c := *s.browser
	c.Transport = headerTransport{
		header: header,
		next:   s.browser.Transport,
	}
	res, err := c.Post(
		s.url+"/mcp", "application/json", strings.NewReader(`{}`),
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

type signInResult struct {
	clientId     string
	accessToken  string
	refreshToken string
}

func (s *testSite) signIn() signInResult {
	s.t.Helper()
	clientId := s.docs.client("Test Client", redirectURI)
	verifier, challenge := pkce()
	code := s.authorize(clientId, challenge)
	out := decodeJSON(s.t, wantStatus(s.t, s.exchange(clientId, code, verifier),
		http.StatusOK, "POST /token"))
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
	s := newTestSite(t)

	res := s.postMCP("")
	want := s.url + "/.well-known/oauth-protected-resource"
	got := res.Header.Get("WWW-Authenticate")
	wantStatus(t, res, http.StatusUnauthorized, "POST /mcp with no token")
	if !strings.Contains(got, want) {
		t.Errorf("WWW-Authenticate = %q, want it to name %q", got, want)
	}
}

func TestTheAccessTokenPicksTheUser(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	cs := s.connectMCP(s.signIn().accessToken)

	topicId, _ := createTestTopic(t, cs, "n", "c")
	if n := countRows(t, "topics", "user_id", s.userId()); n != 1 {
		t.Errorf("the signed in user owns %d topics, want 1", n)
	}
	if n := countRows(t, "topics", "id", topicId); n != 1 {
		t.Errorf("the topic %s is missing", topicId)
	}
}

func TestSignInMapsTheEmailAddressToOneUser(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	access := s.signIn().accessToken

	c, err := s.auth.parseClaims(access, "access")
	if err != nil {
		t.Fatal(err)
	}
	if c.Sub == s.emailAddress {
		t.Error("the access token carries the email address")
	}
	if userId := s.userId(); c.Sub != userId {
		t.Errorf("token subject = %q, want the user id %q", c.Sub, userId)
	}

	s.signInBrowser()
	if n := s.countUsers(); n != 1 {
		t.Errorf("a second sign in left %d user rows, want 1", n)
	}
}

func TestANewUserSignsIn(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)

	page := readBody(t, s.get("/sign-in"))
	if !strings.Contains(page, `name="email_address"`) {
		t.Fatalf("want an email address form, got %s", page)
	}
	if !challengeField.MatchString(page) {
		t.Errorf("the sign in page carries no proof of work challenge: %s",
			page)
	}
	if !strings.Contains(page, `name="`+honeypotField+`"`) {
		t.Errorf("the sign in page carries no honeypot field: %s", page)
	}
	if !strings.Contains(page, `src="/proof-of-work.js"`) {
		t.Errorf("the sign in page loads no proof of work script: %s", page)
	}

	request := s.askForOneTimePassword("/")
	password := s.mail.readOneTimePassword(s.emailAddress)
	if password == "" {
		t.Fatal("Knowlark emailed no one-time password")
	}
	readBody(t, s.verify(request, password))
	if !s.hasSession() {
		t.Error("a new user got no session cookie")
	}
	if n := s.countUsers(); n != 1 {
		t.Errorf("sign up left %d user rows, want 1", n)
	}
}

func TestTheSessionCookieIsLocked(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	request := s.askForOneTimePassword("/")

	res := s.verify(request, s.mail.readOneTimePassword(s.emailAddress))
	readBody(t, res)
	if res.Request.Response == nil {
		t.Fatal("sign in did not redirect")
	}

	var session, nonce *http.Cookie
	for _, c := range res.Request.Response.Cookies() {
		switch c.Name {
		case sessionCookieName:
			session = c
		case nonceCookieName:
			nonce = c
		}
	}
	if session == nil {
		t.Fatal("sign in set no session cookie")
	}
	if !strings.HasPrefix(session.Name, "__Host-") {
		t.Errorf("session cookie %q has no __Host- prefix", session.Name)
	}
	if !session.Secure || !session.HttpOnly || session.Path != "/" ||
		session.Domain != "" || session.SameSite != http.SameSiteLaxMode {
		t.Errorf("session cookie = %+v", session)
	}
	if nonce == nil || nonce.MaxAge >= 0 {
		t.Errorf("sign in did not clear the nonce cookie: %+v", nonce)
	}
}

func TestAReturningUserSignsInWithASecondPassword(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	s.signInBrowser()
	first := s.mail.readOneTimePassword(s.emailAddress)
	userId := s.userId()

	readBody(t, s.get("/sign-out"))
	if s.hasSession() {
		t.Fatal("sign out kept the session cookie")
	}

	request := s.askForOneTimePassword("/")
	second := s.mail.readOneTimePassword(s.emailAddress)
	if second == first {
		t.Error("the returning user got the same one-time password again")
	}
	readBody(t, s.verify(request, second))
	if !s.hasSession() {
		t.Error("the returning user got no session cookie")
	}
	if got := s.userId(); got != userId {
		t.Errorf("the returning user is %q, want %q", got, userId)
	}
}

func TestAWrongOneTimePasswordIsRejected(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	request := s.askForOneTimePassword("/")
	password := s.mail.readOneTimePassword(s.emailAddress)

	page := s.verifyFails(request, differentPassword(password),
		"a wrong one-time password")
	if !strings.Contains(page, `name="one_time_password"`) {
		t.Errorf("a wrong guess dropped the sign in form: %s", page)
	}

	readBody(t, s.verify(request, password))
	if !s.hasSession() {
		t.Error("one wrong guess killed the one-time password")
	}
}

func differentPassword(password string) string {
	if password == "000000" {
		return "111111"
	}
	return "000000"
}

func TestGuessingStopsAfterFiveTries(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	request := s.askForOneTimePassword("/")
	password := s.mail.readOneTimePassword(s.emailAddress)

	for range maxOneTimePasswordAttempts {
		s.verifyFails(request, differentPassword(password), "a wrong guess")
	}
	s.verifyFails(request, password, "the right password after five guesses")
}

func TestTheLastGuessStillSignsTheUserIn(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	request := s.askForOneTimePassword("/")
	password := s.mail.readOneTimePassword(s.emailAddress)

	wrong := differentPassword(password)
	s.verifyFails(request, wrong, "the first guess")
	s.verifyFails(request, wrong, "the second guess")
	s.verifyFails(request, wrong, "the third guess")
	s.verifyFails(request, wrong, "the fourth guess")

	page := readBody(t, s.verify(request, password))
	if !s.hasSession() {
		t.Fatalf("the fifth guess did not sign the user in: %s", page)
	}
}

func TestAFailedSendStopsTheSignIn(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	s.mail.failEverySend(errors.New("SES is down"))

	page := wantStatus(t, s.postForm("/sign-in", s.signInForm("/")),
		http.StatusServiceUnavailable, "a failed send")
	if strings.Contains(page, `name="one_time_password"`) {
		t.Error("the sign in page came up without a message")
	}
	if s.hasSession() {
		t.Error("a failed send signed the user in")
	}
}

func TestAnExpiredSignInIsRejected(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	request := s.askForOneTimePassword("/")
	password := s.mail.readOneTimePassword(s.emailAddress)

	s.clock.advance(oneTimePasswordLifetime + time.Second)
	s.verifyFails(request, password, "an expired sign in")
}

func TestAnExpiredOneTimePasswordIsRejected(t *testing.T) {
	t.Parallel()
	pool := testDSQL(t)
	ctx := context.Background()
	emailAddress := uuid.NewString() + "@example.com"
	expiresAt := newTestClock().Now().Add(oneTimePasswordLifetime)

	redeem := func(now time.Time) error {
		err := saveOneTimePassword(ctx, pool, saveOneTimePasswordOptions{
			EmailAddress: emailAddress,
			Hash:         "hash",
			ExpiresAt:    expiresAt,
		})
		if err != nil {
			t.Fatal(err)
		}
		return redeemOneTimePassword(ctx, pool,
			redeemOneTimePasswordOptions{
				EmailAddress: emailAddress,
				Hash:         "hash",
				MaxAttempts:  maxOneTimePasswordAttempts,
				Now:          now,
			})
	}

	if err := redeem(expiresAt.Add(-time.Second)); err != nil {
		t.Errorf("a live one-time password = %v, want it accepted", err)
	}
	if err := redeem(expiresAt); !errors.Is(err, errInvalidOneTimePassword) {
		t.Errorf("an expired one-time password = %v, want it rejected", err)
	}
}

func TestASignInFromAnotherBrowserIsRejected(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	request := s.askForOneTimePassword("/")
	password := s.mail.readOneTimePassword(s.emailAddress)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	s.browser.Jar = jar

	s.verifyFails(request, password, "a sign in from another browser")
}

func TestResendReplacesTheOneTimePassword(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	stale := s.askForOneTimePassword("/")
	first := s.mail.readOneTimePassword(s.emailAddress)

	fresh := s.askForOneTimePassword("/")
	second := s.mail.readOneTimePassword(s.emailAddress)
	if got := s.mail.countSends(s.emailAddress); got != 2 {
		t.Fatalf("Knowlark sent %d emails, want 2", got)
	}
	if second == first {
		t.Fatal("the resent one-time password matches the first one")
	}

	s.verifyFails(stale, first, "the one-time password from before a resend")

	readBody(t, s.verify(fresh, second))
	if !s.hasSession() {
		t.Error("the resent one-time password did not sign the user in")
	}
}

func TestTooManySendsToOneAddressAreStopped(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	var request string
	for range maxOneTimePasswordSends {
		request = s.askForOneTimePassword("/")
	}
	password := s.mail.readOneTimePassword(s.emailAddress)

	page := wantStatus(t, s.postForm("/sign-in", s.signInForm("/")),
		http.StatusTooManyRequests, "a send over the limit")
	if strings.Contains(page, `name="one_time_password"`) {
		t.Errorf("a blocked send still asked for a password: %s", page)
	}
	if got := s.mail.countSends(s.emailAddress); got !=
		maxOneTimePasswordSends {
		t.Errorf("Knowlark sent %d emails, want %d",
			got, maxOneTimePasswordSends)
	}

	readBody(t, s.verify(request, password))
	if !s.hasSession() {
		t.Error("a blocked send killed the live one-time password")
	}
}

func TestTheSendLimitCountsOneAddressAtATime(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	for range maxOneTimePasswordSends {
		s.askForOneTimePassword("/")
	}

	other := uuid.NewString() + "@example.com"
	form := s.signInForm("/")
	form.Set("email_address", other)
	wantStatus(t, s.postForm("/sign-in", form),
		http.StatusOK, "a send to another address")
	if got := s.mail.countSends(other); got != 1 {
		t.Errorf("Knowlark sent %d emails to the other address, want 1", got)
	}
}

func TestTheSendLimitLiftsAfterTheWindow(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	for range maxOneTimePasswordSends {
		s.askForOneTimePassword("/")
	}
	wantStatus(t, s.postForm("/sign-in", s.signInForm("/")),
		http.StatusTooManyRequests, "a send over the limit")

	s.clock.advance(oneTimePasswordSendWindow)
	request := s.askForOneTimePassword("/")
	readBody(t, s.verify(request, s.mail.readOneTimePassword(s.emailAddress)))
	if !s.hasSession() {
		t.Error("the send limit did not lift after the window")
	}
}

func (s *testSite) askFromAnotherAddress(want int, what string) string {
	s.t.Helper()
	form := s.signInForm("/")
	form.Set("email_address", uuid.NewString()+"@example.com")
	return wantStatus(s.t, s.postForm("/sign-in", form), want, what)
}

func TestTooManySendsOverallAreStopped(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	s.cfg.maxEmailSends = 2
	s.askForOneTimePassword("/")
	s.askFromAnotherAddress(http.StatusOK, "a send under the overall limit")

	page := s.askFromAnotherAddress(
		http.StatusTooManyRequests, "a send over the overall limit")
	if strings.Contains(page, `name="one_time_password"`) {
		t.Errorf("a blocked send still asked for a password: %s", page)
	}
	if got := s.mail.countAddresses(); got != 2 {
		t.Errorf("Knowlark mailed %d addresses, want 2", got)
	}
}

func TestTheOverallSendLimitLiftsAfterTheWindow(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	s.cfg.maxEmailSends = 1
	s.askForOneTimePassword("/")
	s.askFromAnotherAddress(
		http.StatusTooManyRequests, "a send over the overall limit")

	s.clock.advance(emailSendWindow)
	request := s.askForOneTimePassword("/")
	readBody(t, s.verify(request, s.mail.readOneTimePassword(s.emailAddress)))
	if !s.hasSession() {
		t.Error("the overall send limit did not lift after the window")
	}
}

func TestSignInReturnsToTheAuthorizeRequest(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	clientId := s.docs.client("Test Client", redirectURI)
	_, challenge := pkce()

	request := s.askForOneTimePassword(s.authorizeURL(clientId, challenge))
	page := readBody(t, s.verify(
		request, s.mail.readOneTimePassword(s.emailAddress)))
	if !strings.Contains(page, "Approve") {
		t.Errorf("want the consent page after sign in, got %s", page)
	}
}

func TestSignInIgnoresAnOffsiteNext(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	request := s.askForOneTimePassword(`/\evil.example/`)

	res := s.verify(request, s.mail.readOneTimePassword(s.emailAddress))
	readBody(t, res)
	if got := res.Request.URL.Host; got != s.origin.Host {
		t.Errorf("sign in landed on host %q, want %q", got, s.origin.Host)
	}
	if got := res.Request.URL.Path; got != accountPath {
		t.Errorf("sign in landed on %q, want %q", got, accountPath)
	}
}

func TestSignInLandsOnTheAccountPage(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	request := s.askForOneTimePassword("")

	res := s.verify(request, s.mail.readOneTimePassword(s.emailAddress))
	page := wantStatus(t, res, http.StatusOK, "POST /sign-in/verify")
	if got := res.Request.URL.Path; got != accountPath {
		t.Errorf("sign in landed on %q, want %q", got, accountPath)
	}
	if !strings.Contains(page, s.emailAddress) {
		t.Errorf("the account page does not name %s: %s",
			s.emailAddress, page)
	}
	if !strings.Contains(page, `href="/sign-out"`) {
		t.Errorf("the account page has no sign out link: %s", page)
	}
	if strings.Contains(page, `href="/sign-in"`) {
		t.Errorf("the account page still offers a sign in link: %s", page)
	}
}

func TestSignedInUserSkipsTheSignInPage(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	s.signInBrowser()

	res := s.get("/sign-in")
	page := wantStatus(t, res, http.StatusOK, "GET /sign-in signed in")
	if got := res.Request.URL.Path; got != accountPath {
		t.Errorf("a signed in visitor landed on %q, want %q",
			got, accountPath)
	}
	if !strings.Contains(page, s.emailAddress) {
		t.Errorf("want the account page, got %s", page)
	}
}

func TestTheAccountPageNeedsASession(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)

	res := s.get(accountPath)
	page := wantStatus(t, res, http.StatusOK, "GET /account signed out")
	if got := res.Request.URL.Path; got != "/sign-in" {
		t.Errorf("a signed out visitor landed on %q, want /sign-in", got)
	}
	if !strings.Contains(page, `name="email_address"`) {
		t.Errorf("want the sign in form, got %s", page)
	}
}

func TestCleanNextPath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		next string
		want string
	}{
		{next: "/", want: "/"},
		{next: "/sign-in", want: "/sign-in"},
		{
			next: "/authorize?client_id=a&state=b",
			want: "/authorize?client_id=a&state=b",
		},
		{next: "", want: ""},
		{next: "//evil.example/", want: ""},
		{next: `/\evil.example/`, want: ""},
		{next: `/\/evil.example/`, want: ""},
		{next: `\\evil.example\`, want: ""},
		{next: "https://evil.example/", want: ""},
		{next: "javascript:alert(1)", want: ""},
		{next: "authorize", want: ""},
		{next: "../authorize", want: ""},
	}
	for _, c := range cases {
		t.Run(c.next, func(t *testing.T) {
			t.Parallel()
			if got := cleanNextPath(c.next); got != c.want {
				t.Errorf("cleanNextPath(%q) = %q, want %q",
					c.next, got, c.want)
			}
		})
	}
}

func TestCheckEmailAddress(t *testing.T) {
	t.Parallel()
	const domain = "@example.com"
	longest := strings.Repeat("a", 254-len(domain)) + domain
	cases := []struct {
		address string
		ok      bool
	}{
		{address: "someone@example.com", ok: true},
		{address: "someone+tag@mail.example.com", ok: true},
		{address: longest, ok: true},
		{address: "a" + longest, ok: false},
		{address: "", ok: false},
		{address: "nope", ok: false},
		{address: "a@b@c.example", ok: false},
		{address: "Someone <someone@example.com>", ok: false},
		{address: " someone@example.com", ok: false},
	}
	for _, c := range cases {
		t.Run(c.address, func(t *testing.T) {
			t.Parallel()
			err := checkEmailAddress(c.address)
			if (err == nil) != c.ok {
				t.Errorf("checkEmailAddress(%q) = %v, want ok=%v",
					c.address, err, c.ok)
			}
		})
	}
}

func TestAnAddressThatIsNotAnAddressGetsNothing(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	addresses := []string{
		"",
		"   ",
		"nope",
		"a@b@c.example",
		"Someone <someone@example.com>",
		strings.Repeat("a", 250) + "@example.com",
	}
	for _, address := range addresses {
		t.Run(address, func(t *testing.T) {
			form := s.signInForm("/")
			form.Set("email_address", address)
			page := wantStatus(t, s.postForm("/sign-in", form),
				http.StatusOK, "POST /sign-in with "+address)
			if !strings.Contains(page, `name="email_address"`) {
				t.Error("the page is not the email address form")
			}
		})
	}
	if got := s.mail.countAddresses(); got != 0 {
		t.Errorf("Knowlark sent %d emails, want none", got)
	}
}

func (s *testSite) wantSignInStopped(form url.Values, what string) {
	s.t.Helper()
	page := wantStatus(s.t, s.postForm("/sign-in", form),
		http.StatusBadRequest, what)
	leaks := []string{"honeypot", "proof of work", `name="` + honeypotField + `"`}
	for _, leak := range leaks {
		if strings.Contains(strings.ToLower(page), leak) {
			s.t.Errorf("%s told the client about %q: %s", what, leak, page)
		}
	}
	switch s.lastLogError() {
	case "":
		s.t.Errorf("%s logged no error", what)
	case signInRejectedMessage:
		s.t.Errorf("%s logged the client message, not the reason", what)
	}
	if got := s.mail.countSends(s.emailAddress); got != 0 {
		s.t.Errorf("%s sent %d emails, want none", what, got)
	}
}

func (s *testSite) lastLogError() string {
	s.t.Helper()
	lines := s.logs.lines(s.t)
	for i := len(lines) - 1; i >= 0; i-- {
		if got, ok := lines[i]["error"].(string); ok {
			return got
		}
	}
	return ""
}

func TestAFilledHoneypotStopsTheSignIn(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	form := s.signInForm("/")
	form.Set(honeypotField, "https://spam.example")

	s.wantSignInStopped(form, "a filled honeypot")
}

func TestASignInWithoutAProofOfWorkIsRejected(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)

	s.wantSignInStopped(url.Values{
		"email_address": {s.emailAddress},
		"next":          {"/"},
	}, "a sign in with no proof of work")
}

func TestAWrongProofOfWorkIsRejected(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	form := s.signInForm("/")
	form.Set("solution", "not-a-solution")

	s.wantSignInStopped(form, "a wrong proof of work")
}

func TestAProofOfWorkWorksOnlyOnce(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	form := s.signInForm("/")

	page := wantStatus(t, s.postForm("/sign-in", form),
		http.StatusOK, "the first sign in")
	if !strings.Contains(page, `name="one_time_password"`) {
		t.Fatalf("the first sign in did not ask for a password: %s", page)
	}

	wantStatus(t, s.postForm("/sign-in", form),
		http.StatusBadRequest, "a replayed proof of work")
	if got := s.mail.countSends(s.emailAddress); got != 1 {
		t.Errorf("a replayed proof of work sent %d emails, want 1", got)
	}
}

func TestAnExpiredProofOfWorkIsRejected(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	form := s.signInForm("/")

	s.clock.advance(proofOfWorkLifetime + time.Second)
	s.wantSignInStopped(form, "an expired proof of work")
}

func TestTheProofOfWorkScriptIsServed(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)

	res := s.get("/proof-of-work.js")
	body := wantStatus(t, res, http.StatusOK, "GET /proof-of-work.js")
	want := "text/javascript; charset=utf-8"
	if got := res.Header.Get("Content-Type"); got != want {
		t.Errorf("content type = %q, want %q", got, want)
	}
	if !strings.Contains(body, "sha256.array(") {
		t.Errorf("the script hashes nothing: %s", body)
	}
}

func TestTheSHA256ScriptIsServed(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)

	res := s.get("/sha256.js")
	body := wantStatus(t, res, http.StatusOK, "GET /sha256.js")
	want := "text/javascript; charset=utf-8"
	if got := res.Header.Get("Content-Type"); got != want {
		t.Errorf("content type = %q, want %q", got, want)
	}
	if !strings.Contains(body, "js-sha256") {
		t.Errorf("the script is not the library: %s", body)
	}
}

func TestCountLeadingZeroBits(t *testing.T) {
	t.Parallel()
	cases := []struct {
		sum  []byte
		want int
	}{
		{sum: []byte{0xff}, want: 0},
		{sum: []byte{0x80}, want: 0},
		{sum: []byte{0x7f}, want: 1},
		{sum: []byte{0x01}, want: 7},
		{sum: []byte{0x00, 0xff}, want: 8},
		{sum: []byte{0x00, 0x00, 0x10}, want: 19},
		{sum: []byte{0x00, 0x00}, want: 16},
	}
	for _, c := range cases {
		if got := countLeadingZeroBits(c.sum); got != c.want {
			t.Errorf("countLeadingZeroBits(%x) = %d, want %d",
				c.sum, got, c.want)
		}
	}
}

func TestTokenForAnotherServerIsRejected(t *testing.T) {
	t.Parallel()
	a := newAuthServer(
		&ServerConfig{
			baseURL: "https://knowlark.example",
			clock:   newTestClock(),
		}, nil, nil,
	)
	other := a.signClaims(&claims{Typ: "access", Aud: "https://example.com/mcp",
		Sub: "user-a", Exp: 1 << 40})
	if _, err := a.verifyToken(context.Background(), other, nil); err == nil {
		t.Error("want a token addressed elsewhere to be rejected")
	}
}

func TestAuthorizeRejectsBadRequests(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	clientId := s.signIn().clientId
	_, challenge := pkce()

	for _, tc := range []struct {
		name        string
		change      func(url.Values)
		clientError string
	}{{
		name: "an unregistered redirect_uri",
		change: func(v url.Values) {
			v.Set("redirect_uri", "http://evil.example/callback")
		},
	}, {
		name:        "no code_challenge",
		change:      func(v url.Values) { v.Del("code_challenge") },
		clientError: "invalid_request",
	}, {
		name: "a plain code_challenge",
		change: func(v url.Values) {
			v.Set("code_challenge_method", "plain")
		},
		clientError: "invalid_request",
	}, {
		name:        "a response_type that is not code",
		change:      func(v url.Values) { v.Set("response_type", "token") },
		clientError: "unsupported_response_type",
	}, {
		name: "a resource for another server",
		change: func(v url.Values) {
			v.Set("resource", "https://example.com/mcp")
		},
		clientError: "invalid_target",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			v := url.Values{
				"response_type":         {"code"},
				"client_id":             {clientId},
				"redirect_uri":          {redirectURI},
				"code_challenge":        {challenge},
				"code_challenge_method": {"S256"},
				"state":                 {"client-state"},
			}
			tc.change(v)
			res := s.get("/authorize?" + v.Encode())
			back := s.clientRedirect
			s.clientRedirect = nil

			if tc.clientError == "" {
				wantStatus(t, res, http.StatusBadRequest, tc.name)
				if back != nil {
					t.Errorf("the request reached the client at %s", back)
				}
				return
			}
			readBody(t, res)
			if back == nil || back.Query().Get("error") != tc.clientError {
				t.Errorf("the client got %v, want the error %s",
					back, tc.clientError)
				return
			}
			if got := back.Query().Get("state"); got != "client-state" {
				t.Errorf("the client got the state %q, want client-state",
					got)
			}
		})
	}
}

func TestAuthorizeAcceptsThisServerAsTheResource(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	clientId := s.signIn().clientId

	if code := s.authorizeForResource(clientId, s.url+"/mcp"); code == "" {
		t.Error("the resource got no authorization code")
	}
	if code := s.authorizeForResource(clientId, s.url+"/mcp/"); code == "" {
		t.Error("the resource with a trailing slash got no code")
	}
}

func TestConsentIsPerClient(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	s.signIn()

	other := s.docs.client("Another Client", redirectURI)
	_, challenge := pkce()
	page := wantStatus(t, s.get(s.authorizeURL(other, challenge)),
		http.StatusOK, "GET /authorize for a second client")
	if s.clientRedirect != nil {
		t.Fatal("a new client got a code without consent")
	}
	if !strings.Contains(page, "Another Client") ||
		!strings.Contains(page, "Approve") {
		t.Errorf("want a consent page for the new client, got %s", page)
	}
}

func TestDenyingConsentIssuesNoCode(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	s.signInBrowser()
	clientId := s.docs.client("Test Client", redirectURI)
	_, challenge := pkce()

	page := wantStatus(t, s.get(s.authorizeURL(clientId, challenge)),
		http.StatusOK, "GET /authorize")
	m := requestField.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("want the consent page, got %s", page)
	}

	wantStatus(t, s.postForm("/consent", url.Values{
		"request": {m[1]},
		"action":  {"deny"},
	}), http.StatusOK, "POST /consent with deny")
	if s.clientRedirect != nil {
		t.Error("deny sent the client back to its redirect URI")
	}

	page = wantStatus(t, s.get(s.authorizeURL(clientId, challenge)),
		http.StatusOK, "GET /authorize after deny")
	if !strings.Contains(page, "Approve") {
		t.Errorf("want the consent page again, got %s", page)
	}
}

func TestSignedInPagesOfferNoSignInLink(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	s.signInBrowser()

	clientId := s.docs.client("Test Client", redirectURI)
	_, challenge := pkce()
	consent := wantStatus(t, s.get(s.authorizeURL(clientId, challenge)),
		http.StatusOK, "GET /authorize")
	if strings.Contains(consent, `href="/sign-in"`) {
		t.Errorf("the consent page offers a sign in link, got %s", consent)
	}

	account := wantStatus(t, s.get(accountPath),
		http.StatusOK, "GET /account")
	if strings.Contains(account, `href="/sign-in"`) {
		t.Errorf("the account page offers a sign in link, got %s", account)
	}
}

func TestConsentBelongsToTheSignedInUser(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	signedIn := s.signIn()

	forged := s.auth.signClaims(&claims{
		Typ:    "consent",
		Exp:    s.clock.Now().Add(consentFormLifetime).Unix(),
		Sub:    uuid.NewString(),
		Client: signedIn.clientId,
		Next:   redirectURI,
	})
	wantStatus(t, s.postForm("/consent", url.Values{
		"request": {forged},
		"action":  {"approve"},
	}), http.StatusBadRequest, "a consent form issued to another user")
	if s.clientRedirect != nil {
		t.Error("the forged consent form reached the client")
	}
}

func TestAnExpiredConsentFormIsRejected(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	s.signInBrowser()
	clientId := s.docs.client("Test Client", redirectURI)

	_, challenge := pkce()
	page := wantStatus(t, s.get(s.authorizeURL(clientId, challenge)),
		http.StatusOK, "GET /authorize")
	m := requestField.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("want the consent page, got %s", page)
	}

	s.clock.advance(consentFormLifetime + time.Second)
	wantStatus(t, s.postForm("/consent", url.Values{
		"request": {m[1]},
		"action":  {"approve"},
	}), http.StatusBadRequest, "an expired consent form")
	if s.clientRedirect != nil {
		s.clientRedirect = nil
		t.Error("the expired consent form reached the client")
	}
	if n := countRows(t, "authorized_clients", "client_id", clientId); n != 0 {
		t.Errorf("the expired consent form authorized %d clients", n)
	}
}

func TestTokenRejectsBadGrants(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)

	page := wantStatus(t, s.postForm("/token", url.Values{
		"grant_type": {"password"},
	}), http.StatusBadRequest, "an unknown grant_type")
	if got := decodeJSON(t, page)["error"]; got != "unsupported_grant_type" {
		t.Errorf("error = %v, want unsupported_grant_type", got)
	}
	wantStatus(t, s.get("/token"), http.StatusMethodNotAllowed, "GET /token")
}

func TestAnAuthorizationCodeIsSingleUse(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	clientId := s.docs.client("Test Client", redirectURI)
	verifier, challenge := pkce()
	code := s.authorize(clientId, challenge)

	page := wantStatus(t, s.exchange(clientId, code, verifier),
		http.StatusOK, "the first exchange")
	refresh, _ := decodeJSON(t, page)["refresh_token"].(string)

	wantStatus(t, s.exchange(clientId, code, verifier),
		http.StatusBadRequest, "the second exchange")
	wantStatus(t, s.refresh(refresh, ""),
		http.StatusBadRequest, "a refresh after a replayed code")
}

func TestAnAuthorizationCodeIsBoundToItsRequest(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	clientId := s.docs.client(
		"Test Client", redirectURI, otherRedirectURI)
	thief := s.docs.client("Thief", redirectURI)

	for _, tc := range []struct {
		name   string
		change func(url.Values)
	}{{
		name:   "a wrong code_verifier",
		change: func(v url.Values) { v.Set("code_verifier", randomToken()) },
	}, {
		name:   "another client",
		change: func(v url.Values) { v.Set("client_id", thief) },
	}, {
		name: "another registered redirect_uri",
		change: func(v url.Values) {
			v.Set("redirect_uri", otherRedirectURI)
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			verifier, challenge := pkce()
			code := s.authorize(clientId, challenge)

			v := url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {code},
				"client_id":     {clientId},
				"redirect_uri":  {redirectURI},
				"code_verifier": {verifier},
			}
			tc.change(v)
			wantStatus(t, s.postForm("/token", v),
				http.StatusBadRequest, tc.name)
			wantStatus(t, s.exchange(clientId, code, verifier),
				http.StatusOK, "the honest exchange after "+tc.name)
		})
	}
}

func TestAnExpiredAuthorizationCodeIsRejected(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	clientId := s.docs.client("Test Client", redirectURI)

	verifier, challenge := pkce()
	code := s.authorize(clientId, challenge)
	s.clock.advance(authorizationCodeLifetime - time.Second)
	wantStatus(t, s.exchange(clientId, code, verifier),
		http.StatusOK, "a code one second before it expires")

	verifier, challenge = pkce()
	code = s.authorize(clientId, challenge)
	s.clock.advance(authorizationCodeLifetime)
	wantStatus(t, s.exchange(clientId, code, verifier),
		http.StatusBadRequest, "an expired code")
}

func TestRefreshRotatesAndReuseRevokes(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	refresh := s.signIn().refreshToken

	page := wantStatus(t, s.refresh(refresh, ""), http.StatusOK, "a refresh")
	next, _ := decodeJSON(t, page)["refresh_token"].(string)
	if next == refresh {
		t.Error("refresh token was not rotated")
	}

	wantStatus(t, s.refresh(refresh, ""),
		http.StatusBadRequest, "a reused refresh token")
	wantStatus(t, s.refresh(next, ""),
		http.StatusBadRequest, "a refresh token from a revoked family")
}

func TestARefreshTokenIsBoundToItsClient(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	refresh := s.signIn().refreshToken
	thief := s.docs.client("Thief", redirectURI)

	wantStatus(t, s.refresh(refresh, thief),
		http.StatusBadRequest, "another client's refresh")
	wantStatus(t, s.refresh(refresh, ""),
		http.StatusBadRequest, "the refresh token after a theft")
}

func TestARefreshTokenWorksForItsOwnClient(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	signedIn := s.signIn()

	page := wantStatus(t, s.refresh(signedIn.refreshToken, signedIn.clientId),
		http.StatusOK, "a refresh from the client that owns the grant")
	next, _ := decodeJSON(t, page)["refresh_token"].(string)
	if next == "" || next == signedIn.refreshToken {
		t.Fatalf("the refresh token was not rotated: %s", page)
	}

	wantStatus(t, s.refresh(next, signedIn.clientId),
		http.StatusOK, "a second refresh from the same client")
	wantStatus(t, s.refresh(signedIn.refreshToken, signedIn.clientId),
		http.StatusBadRequest, "a reused refresh token")
}

func TestTokensAreNotInterchangeable(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	signedIn := s.signIn()

	wantStatus(t, s.postMCP(signedIn.refreshToken),
		http.StatusUnauthorized, "a refresh token at /mcp")

	session := s.auth.signClaims(&claims{
		Typ: "session",
		Sub: uuid.NewString(),
		Exp: s.clock.Now().Add(sessionLifetime).Unix(),
	})
	wantStatus(t, s.postMCP(session),
		http.StatusUnauthorized, "a session token at /mcp")
	wantStatus(t, s.refresh(signedIn.accessToken, ""),
		http.StatusBadRequest, "an access token used to refresh")
}

func TestAccessTokenClaimsCannotBeEdited(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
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
		base64.RawURLEncoding.EncodeToString([]byte(marshalJSON(&c))) +
		"." + parts[2]

	wantStatus(t, s.postMCP(forged),
		http.StatusUnauthorized, "a token with someone else's subject")
}

func TestExpiredAccessTokenIsRejected(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	access := s.signIn().accessToken
	callTool(t, s.connectMCP(access), "topic_list", nil)

	s.clock.advance(accessTokenLifetime + time.Second)
	wantStatus(t, s.postMCP(access),
		http.StatusUnauthorized, "an expired access token")
}

func TestAnExpiredSessionCookieIsRejected(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	s.signInBrowser()
	clientId := s.docs.client("Test Client", redirectURI)

	_, challenge := pkce()
	page := wantStatus(t, s.get(s.authorizeURL(clientId, challenge)),
		http.StatusOK, "GET /authorize with a live session")
	if !strings.Contains(page, "Approve") {
		t.Fatalf("want the consent page, got %s", page)
	}

	s.clock.advance(sessionLifetime + time.Second)
	res := s.get(s.authorizeURL(clientId, challenge))
	readBody(t, res)
	if s.clientRedirect != nil {
		s.clientRedirect = nil
		t.Fatal("an expired session still authorized a client")
	}
	if got := res.Request.URL.Path; got != "/sign-in" {
		t.Errorf("an expired session landed on %q, want /sign-in", got)
	}
}

func TestABadBearerTokenHidesTheSession(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	s.signInBrowser()
	clientId := s.docs.client("Test Client", redirectURI)

	_, challenge := pkce()
	req, err := http.NewRequest(
		http.MethodGet, s.url+s.authorizeURL(clientId, challenge), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer not-a-token")
	res, err := s.browser.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, res)
	if got := res.Request.URL.Path; got != "/sign-in" {
		t.Errorf("a bad bearer token landed on %q, want /sign-in", got)
	}
}

func TestADeletedUserLosesAccess(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	signedIn := s.signIn()
	callTool(t, s.connectMCP(signedIn.accessToken), "topic_list", nil)

	userId, err := uuid.Parse(s.userId())
	if err != nil {
		t.Fatal(err)
	}
	if err := deleteUser(context.Background(), s.pool, userId); err != nil {
		t.Fatal(err)
	}

	wantStatus(t, s.postMCP(signedIn.accessToken),
		http.StatusUnauthorized, "an access token for a deleted user")
	wantStatus(t, s.refresh(signedIn.refreshToken, ""),
		http.StatusBadRequest, "a refresh token for a deleted user")

	_, challenge := pkce()
	res := s.get(s.authorizeURL(signedIn.clientId, challenge))
	readBody(t, res)
	if s.clientRedirect != nil {
		s.clientRedirect = nil
		t.Fatal("a deleted user still authorized a client")
	}
	if got := res.Request.URL.Path; got != "/sign-in" {
		t.Errorf("a deleted user landed on %q, want /sign-in", got)
	}
}

func TestGrantsSurviveARestart(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	signedIn := s.signIn()
	s.start()

	wantStatus(t, s.refresh(signedIn.refreshToken, ""),
		http.StatusOK, "a refresh after a restart")

	_, challenge := pkce()
	readBody(t, s.get(s.authorizeURL(signedIn.clientId, challenge)))
	if s.clientRedirect == nil {
		t.Fatal("the client had to consent again after a restart")
	}
	s.clientRedirect = nil
}

func TestBadClientDocumentsAreRejected(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	for _, tc := range []struct{ name, id string }{{
		name: "a redirect URI on another host",
		id: s.docs.put("/bad-host.json", map[string]any{
			"redirect_uris": []string{"http://example.com/cb"},
		}),
	}, {
		name: "a redirect URI that is not a URI",
		id: s.docs.put("/bad-uri.json", map[string]any{
			"redirect_uris": []string{"not a uri"},
		}),
	}, {
		name: "a document naming someone else's client_id",
		id: s.docs.put("/liar.json", map[string]any{
			"client_id":     "https://someone.else.example/client.json",
			"redirect_uris": []string{redirectURI},
		}),
	}, {
		name: "a document with no redirect_uris",
		id:   s.docs.put("/no-redirects.json", map[string]any{}),
	}, {
		name: "a document that is not JSON",
		id:   s.docs.putRaw("/not-json.json", "<html></html>"),
	}, {
		name: "a document over the size limit",
		id: s.docs.putRaw(
			"/huge.json", strings.Repeat("x", clientDocMaxBytes+1),
		),
	}, {
		name: "no document at that URL",
		id:   s.docs.url + "/missing.json",
	}, {
		name: "a document that redirects",
		id: s.docs.move(
			"/moved.json", s.docs.client("Moved Client", redirectURI),
		),
	}} {
		t.Run(tc.name, func(t *testing.T) {
			if got := s.authorizeStatus(tc.id); got != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", got)
			}
		})
	}
}

func TestCheckClientId(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		id string
		ok bool
	}{
		{id: "https://app.example/client.json", ok: true},
		{id: "https://app.example/a/b/client.json", ok: true},
		{id: "http://app.example/client.json", ok: false},
		{id: "https://app.example", ok: false},
		{id: "https://app.example/", ok: false},
		{id: "https://user:pw@app.example/client.json", ok: false},
		{id: "https://app.example/client.json#frag", ok: false},
		{id: "not a url", ok: false},
		{id: "", ok: false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()
			if err := checkClientId(tc.id); (err == nil) != tc.ok {
				t.Errorf("checkClientId(%q) = %v, want ok=%v",
					tc.id, err, tc.ok)
			}
		})
	}
}

func TestDisplayClientId(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		id   string
		want string
	}{
		{
			id:   "https://app.example/client.json?X-Amz-Signature=abc",
			want: "https://app.example/client.json",
		},
		{
			id:   "https://app.example/client.json",
			want: "https://app.example/client.json",
		},
		{
			id:   "https://app.example/a/b.json?",
			want: "https://app.example/a/b.json",
		},
		{id: "not a url", want: "not a url"},
		{id: "", want: ""},
	} {
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()
			if got := displayClientId(tc.id); got != tc.want {
				t.Errorf("displayClientId(%q) = %q, want %q",
					tc.id, got, tc.want)
			}
		})
	}
}

func TestBlockedAddresses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		address string
		ok      bool
	}{
		{address: "93.184.216.34:443", ok: true},
		{address: "[2606:2800:220:1:248:1893:25c8:1946]:443", ok: true},
		{address: "127.0.0.1:443", ok: false},
		{address: "[::1]:443", ok: false},
		{address: "10.0.0.1:443", ok: false},
		{address: "192.168.1.1:443", ok: false},
		{address: "172.16.0.1:443", ok: false},
		{address: "169.254.169.254:443", ok: false},
		{address: "0.0.0.0:443", ok: false},
		{address: "[fd00::1]:443", ok: false},
		{address: "224.0.0.1:443", ok: false},
	} {
		t.Run(tc.address, func(t *testing.T) {
			t.Parallel()
			err := blockPrivateAddress("tcp", tc.address, nil)
			if (err == nil) != tc.ok {
				t.Errorf("blockPrivateAddress(%q) = %v, want ok=%v",
					tc.address, err, tc.ok)
			}
		})
	}
}

func TestTheClientDocumentFetcherStaysOnThePublicInternet(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "{}")
		},
	))
	t.Cleanup(server.Close)

	fetch := newSafeHTTPClient()
	res, err := fetch.Get(server.URL)
	if err == nil {
		res.Body.Close()
		t.Errorf("the fetcher reached the loopback address %s", server.URL)
	}
	if fetch.CheckRedirect == nil {
		t.Fatal("the fetcher follows redirects")
	}
	if fetch.CheckRedirect(nil, nil) == nil {
		t.Error("the fetcher allows a redirect")
	}
}

func TestMatchRedirectURI(t *testing.T) {
	t.Parallel()
	registered := []string{
		"https://app.example/cb",
		"http://127.0.0.1:8080/callback",
	}
	for _, tc := range []struct {
		want string
		ok   bool
	}{
		{want: "https://app.example/cb", ok: true},
		{want: "https://app.example/cb2", ok: false},
		{want: "https://evil.example/cb", ok: false},
		{want: "http://127.0.0.1:51234/callback", ok: true},
		{want: "http://127.0.0.1:51234/other", ok: false},
		{want: "https://127.0.0.1:51234/callback", ok: false},
	} {
		t.Run(tc.want, func(t *testing.T) {
			t.Parallel()
			if got := matchRedirectURI(registered, tc.want); got != tc.ok {
				t.Errorf("matchRedirectURI(%q) = %v, want %v",
					tc.want, got, tc.ok)
			}
		})
	}
}

func TestMetadata(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)

	got := decodeJSON(
		t, readBody(t, s.get("/.well-known/oauth-protected-resource")))
	if got["resource"] != s.url+"/mcp" {
		t.Errorf("resource = %v", got["resource"])
	}
	servers, _ := got["authorization_servers"].([]any)
	if len(servers) != 1 || servers[0] != s.url {
		t.Errorf("authorization_servers = %v", got["authorization_servers"])
	}

	got = decodeJSON(
		t, readBody(t, s.get("/.well-known/oauth-authorization-server")))
	endpoints := []struct {
		field string
		want  string
	}{
		{field: "issuer", want: s.url},
		{field: "authorization_endpoint", want: s.url + "/authorize"},
		{field: "token_endpoint", want: s.url + "/token"},
	}
	for _, e := range endpoints {
		if got[e.field] != e.want {
			t.Errorf("%s = %v, want %v", e.field, got[e.field], e.want)
		}
	}
	if got["client_id_metadata_document_supported"] != true {
		t.Error(
			"metadata does not advertise Client Id Metadata Document support",
		)
	}
	if _, ok := got["registration_endpoint"]; ok {
		t.Error("metadata still advertises a registration endpoint")
	}
}
