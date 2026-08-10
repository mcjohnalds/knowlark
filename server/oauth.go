package main

// An OAuth 2.1 authorization server for the MCP endpoint, running in the same
// process as the endpoint it protects. Cognito supplies only the sign in page;
// its tokens stay on this server and clients never see them.
//
// Auth codes, refresh tokens, and consent live in memory, so they are lost when
// the process exits. Everything else is signed rather than stored: the
// client_id carries the client's registration, the state sent to Cognito
// carries the pending authorize request, and the session cookie carries the
// user id.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const (
	// scopeCram is the only scope. It covers the whole MCP endpoint.
	scopeCram = "cram"

	accessLife   = time.Hour
	refreshLife  = 30 * 24 * time.Hour
	codeLife     = time.Minute
	sessionLife  = 30 * 24 * time.Hour
	consentLife  = 365 * 24 * time.Hour
	redirectLife = 10 * time.Minute // for a flow passing through the browser

	sessionCookie = "__Host-cram-session"
	nonceCookie   = "__Host-cram-nonce"
)

// config is everything the server needs to run with auth. A nil config runs the
// server without auth.
type config struct {
	baseURL       string
	cognitoDomain string
	cognitoClient string
}

// configFromEnv reads the config, returning nil when BASE_URL is unset, which
// is how the server runs locally.
func configFromEnv() (*config, error) {
	base := strings.TrimSuffix(os.Getenv("BASE_URL"), "/")
	if base == "" {
		return nil, nil
	}
	cfg := &config{
		baseURL:       base,
		cognitoDomain: strings.TrimSuffix(os.Getenv("COGNITO_DOMAIN"), "/"),
		cognitoClient: os.Getenv("COGNITO_CLIENT_ID"),
	}
	if cfg.cognitoDomain == "" || cfg.cognitoClient == "" {
		return nil, errors.New("BASE_URL is set, so COGNITO_DOMAIN and COGNITO_CLIENT_ID must be too")
	}
	return cfg, nil
}

// authCode is a single use authorization code.
type authCode struct {
	user        string
	client      string
	redirectURI string
	challenge   string
	// family names the refresh token family the code minted, so redeeming the
	// code twice can revoke it.
	family string
	exp    time.Time
	used   bool
}

// refreshToken is a single use refresh token. Every token descended from one
// authorization code shares a family, and reuse revokes the whole family.
type refreshToken struct {
	user   string
	client string
	family string
	exp    time.Time
	used   bool
}

type authServer struct {
	cfg *config
	// key signs every token this server issues. It is generated per process,
	// so tokens die with the in-memory store they authorize access to. KMS
	// takes this over once the store moves to DSQL.
	key []byte

	mu       sync.Mutex
	codes    map[string]*authCode
	refresh  map[string]*refreshToken
	consents map[string]time.Time // user id and client id, joined by a space
}

func newAuthServer(cfg *config) *authServer {
	return &authServer{
		cfg:      cfg,
		key:      random(32),
		codes:    map[string]*authCode{},
		refresh:  map[string]*refreshToken{},
		consents: map[string]time.Time{},
	}
}

func (a *authServer) routes(mux *http.ServeMux) {
	mux.Handle("/.well-known/oauth-protected-resource", a.resourceMetadata())
	mux.Handle("/.well-known/oauth-protected-resource/mcp", a.resourceMetadata())
	mux.Handle("/.well-known/oauth-authorization-server", cors(http.HandlerFunc(a.serverMetadata)))
	mux.Handle("/register", cors(http.HandlerFunc(a.register)))
	mux.Handle("/token", cors(http.HandlerFunc(a.token)))
	mux.HandleFunc("GET /authorize", a.authorize)
	mux.HandleFunc("GET /callback", a.callback)
	mux.HandleFunc("POST /consent", a.consent)
	mux.HandleFunc("GET /login", a.login)
	mux.HandleFunc("GET /logout", a.logout)
}

func (a *authServer) resource() string { return a.cfg.baseURL + "/mcp" }

func (a *authServer) url(path string) string { return a.cfg.baseURL + path }

// Tokens

// claims is the payload of every token this server signs. A token sets only the
// fields its typ needs.
type claims struct {
	Typ string `json:"typ"`
	Exp int64  `json:"exp"`
	Iss string `json:"iss,omitempty"`
	Aud string `json:"aud,omitempty"`
	// Sub is the user id.
	Sub   string `json:"sub,omitempty"`
	Scope string `json:"scope,omitempty"`
	// Name and Redirects describe a registered client.
	Name      string   `json:"name,omitempty"`
	Redirects []string `json:"redirect_uris,omitempty"`
	// Client is a client id.
	Client string `json:"client,omitempty"`
	// Nonce ties a redirect through the browser to a cookie.
	Nonce string `json:"nonce,omitempty"`
	// Return is the path on this server to come back to.
	Return string `json:"return,omitempty"`
	// Verifier is the PKCE verifier for the leg of the flow that runs against
	// Cognito. It never leaves this server unsigned.
	Verifier string `json:"verifier,omitempty"`
}

// sign returns the claims as a compact JWS with an HMAC-SHA256 signature.
func (a *authServer) sign(c *claims) string {
	header := b64(`{"alg":"HS256","typ":"JWT"}`)
	payload := b64(string(marshalBytes(c)))
	body := header + "." + payload
	return body + "." + base64.RawURLEncoding.EncodeToString(a.mac(body))
}

// unsign verifies a token's signature, typ, and expiry.
func (a *authServer) unsign(token, typ string) (*claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed token")
	}
	want, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("malformed signature")
	}
	if !hmac.Equal(want, a.mac(parts[0]+"."+parts[1])) {
		return nil, errors.New("bad signature")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("malformed payload")
	}
	var c claims
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, errors.New("malformed payload")
	}
	if c.Typ != typ {
		return nil, fmt.Errorf("want a %s token, got %s", typ, c.Typ)
	}
	if time.Now().After(time.Unix(c.Exp, 0)) {
		return nil, errors.New("expired")
	}
	return &c, nil
}

func (a *authServer) mac(body string) []byte {
	h := hmac.New(sha256.New, a.key)
	h.Write([]byte(body))
	return h.Sum(nil)
}

// verifyToken reads the user out of an access token. It is the [sdkauth.TokenVerifier]
// guarding the MCP endpoint.
func (a *authServer) verifyToken(_ context.Context, token string, _ *http.Request) (*sdkauth.TokenInfo, error) {
	c, err := a.unsign(token, "access")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", sdkauth.ErrInvalidToken, err)
	}
	// A token addressed to another server is not ours to accept.
	if c.Aud != a.resource() {
		return nil, fmt.Errorf("%w: token audience is %q", sdkauth.ErrInvalidToken, c.Aud)
	}
	return &sdkauth.TokenInfo{
		Scopes:     strings.Fields(c.Scope),
		Expiration: time.Unix(c.Exp, 0),
		UserID:     c.Sub,
	}, nil
}

func (a *authServer) requireToken(next http.Handler) http.Handler {
	return sdkauth.RequireBearerToken(a.verifyToken, &sdkauth.RequireBearerTokenOptions{
		Scopes:              []string{scopeCram},
		ResourceMetadataURL: a.url("/.well-known/oauth-protected-resource"),
	})(next)
}

// Metadata

func (a *authServer) resourceMetadata() http.Handler {
	return sdkauth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               a.resource(),
		AuthorizationServers:   []string{a.cfg.baseURL},
		ScopesSupported:        []string{scopeCram},
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "Cram MCP",
	})
}

func (a *authServer) serverMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                a.cfg.baseURL,
		"authorization_endpoint":                a.url("/authorize"),
		"token_endpoint":                        a.url("/token"),
		"registration_endpoint":                 a.url("/register"),
		"scopes_supported":                      []string{scopeCram},
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"code_challenge_methods_supported":      []string{"S256"},
	})
}

// Registration

// register issues a client id that carries the client's own registration,
// signed. Nothing is stored, and a client that changes its redirect URIs or its
// name gets a different id, so it faces the consent screen again.
func (a *authServer) register(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var in oauthex.ClientRegistrationMetadata
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "Body must be JSON.")
		return
	}
	if len(in.RedirectURIs) == 0 {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "At least one redirect_uri is required.")
		return
	}
	for _, u := range in.RedirectURIs {
		if err := checkRedirect(u); err != nil {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
			return
		}
	}
	name := in.ClientName
	if name == "" {
		name = "An unnamed MCP client"
	}
	id := a.sign(&claims{
		Typ:       "client",
		Exp:       time.Now().Add(10 * 365 * 24 * time.Hour).Unix(),
		Name:      name,
		Redirects: in.RedirectURIs,
	})

	out := oauthex.ClientRegistrationResponse{ClientRegistrationMetadata: in, ClientID: id}
	out.ClientName = name
	out.TokenEndpointAuthMethod = "none"
	out.GrantTypes = []string{"authorization_code", "refresh_token"}
	out.ResponseTypes = []string{"code"}
	out.Scope = scopeCram
	writeJSON(w, http.StatusCreated, &out)
}

// checkRedirect rejects redirect URIs that could be turned against the user. A
// native client may use its own scheme, as RFC 8252 expects, but plain HTTP is
// only allowed back to the client's own machine.
func checkRedirect(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() {
		return fmt.Errorf("redirect_uri %q is not an absolute URI", raw)
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("redirect_uri %q must not have a fragment", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if isLoopback(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("redirect_uri %q must use https unless it points at loopback", raw)
	case "javascript", "data", "file", "vbscript", "blob", "about":
		return fmt.Errorf("redirect_uri %q uses a forbidden scheme", raw)
	default:
		return nil // a private-use scheme belonging to a native client
	}
}

func isLoopback(host string) bool {
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}

// matchRedirect finds the registered URI the request asked for. The match is
// exact, except that a loopback client may pick any port, since it only learns
// which one it got when it opens its listener.
func matchRedirect(registered []string, want string) bool {
	w, err := url.Parse(want)
	if err != nil {
		return false
	}
	for _, raw := range registered {
		if raw == want {
			return true
		}
		g, err := url.Parse(raw)
		if err != nil || g.Scheme != "http" || !isLoopback(g.Hostname()) {
			continue
		}
		if w.Scheme == g.Scheme && w.Hostname() == g.Hostname() && w.Path == g.Path {
			return true
		}
	}
	return false
}

// Authorization

// authorize starts the flow. It sends the user to Cognito when they have no
// session, then to the consent screen when this client has not been approved,
// and finally back to the client with an authorization code.
func (a *authServer) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	// Until the client and its redirect URI check out, an error can only be
	// shown to the user. Redirecting it anywhere else hands it to an attacker.
	client, err := a.unsign(q.Get("client_id"), "client")
	if err != nil {
		page(w, http.StatusBadRequest, "Unknown client. Register with Cram before authorizing.")
		return
	}
	redirect := q.Get("redirect_uri")
	if !matchRedirect(client.Redirects, redirect) {
		page(w, http.StatusBadRequest, "This client asked to be sent somewhere it is not registered for.")
		return
	}

	state := q.Get("state")
	if q.Get("response_type") != "code" {
		redirectError(w, r, redirect, state, "unsupported_response_type", "Only the code response type is supported.")
		return
	}
	if q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256" {
		redirectError(w, r, redirect, state, "invalid_request", "PKCE with code_challenge_method=S256 is required.")
		return
	}
	if s := q.Get("scope"); s != "" && s != scopeCram {
		redirectError(w, r, redirect, state, "invalid_scope", "The only scope is `cram`.")
		return
	}
	// RFC 8707. A client naming a different resource is talking to the wrong
	// server, and its token would not work here.
	if res := q.Get("resource"); res != "" && strings.TrimSuffix(res, "/") != a.resource() {
		redirectError(w, r, redirect, state, "invalid_target", "This server only issues tokens for "+a.resource()+".")
		return
	}

	user, ok := a.session(r)
	if !ok {
		a.toCognito(w, r, "/authorize?"+r.URL.RawQuery)
		return
	}
	if !a.hasConsent(user, q.Get("client_id")) {
		a.consentPage(w, user, client.Name, redirect, q.Get("client_id"), "/authorize?"+r.URL.RawQuery)
		return
	}

	code := a.newCode(user, q.Get("client_id"), redirect, q.Get("code_challenge"))
	to, _ := url.Parse(redirect)
	v := to.Query()
	v.Set("code", code)
	if state != "" {
		v.Set("state", state)
	}
	v.Set("iss", a.cfg.baseURL)
	to.RawQuery = v.Encode()
	http.Redirect(w, r, to.String(), http.StatusFound)
}

func (a *authServer) newCode(user, client, redirect, challenge string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.prune()
	code := token()
	a.codes[code] = &authCode{
		user:        user,
		client:      client,
		redirectURI: redirect,
		challenge:   challenge,
		exp:         time.Now().Add(codeLife),
	}
	return code
}

// redirectError hands an OAuth error back to the client, which is only safe
// once the redirect URI has been matched against the registration.
func redirectError(w http.ResponseWriter, r *http.Request, redirect, state, code, desc string) {
	to, err := url.Parse(redirect)
	if err != nil {
		page(w, http.StatusBadRequest, desc)
		return
	}
	v := to.Query()
	v.Set("error", code)
	v.Set("error_description", desc)
	if state != "" {
		v.Set("state", state)
	}
	to.RawQuery = v.Encode()
	http.Redirect(w, r, to.String(), http.StatusFound)
}

// Sign in

// login signs the user in without any client asking, so they can reach the rest
// of the site.
func (a *authServer) login(w http.ResponseWriter, r *http.Request) {
	next := r.URL.Query().Get("next")
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		next = "/"
	}
	a.toCognito(w, r, next)
}

func (a *authServer) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	v := url.Values{"client_id": {a.cfg.cognitoClient}, "logout_uri": {a.cfg.baseURL + "/"}}
	http.Redirect(w, r, a.cfg.cognitoDomain+"/logout?"+v.Encode(), http.StatusFound)
}

// toCognito sends the user to the hosted sign in page. The pending request
// travels in a signed state, tied to a cookie so that only the browser that
// started the flow can finish it.
func (a *authServer) toCognito(w http.ResponseWriter, r *http.Request, ret string) {
	nonce := token()
	verifier := token()
	sum := sha256.Sum256([]byte(verifier))

	state := a.sign(&claims{
		Typ:      "state",
		Exp:      time.Now().Add(redirectLife).Unix(),
		Nonce:    nonce,
		Return:   ret,
		Verifier: verifier,
	})
	http.SetCookie(w, &http.Cookie{
		Name: nonceCookie, Value: nonce, Path: "/", MaxAge: int(redirectLife.Seconds()),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})

	v := url.Values{
		"client_id":             {a.cfg.cognitoClient},
		"response_type":         {"code"},
		"scope":                 {"openid email"},
		"redirect_uri":          {a.url("/callback")},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	http.Redirect(w, r, a.cfg.cognitoDomain+"/oauth2/authorize?"+v.Encode(), http.StatusFound)
}

// callback finishes the Cognito leg, turns the identity into a session cookie,
// and resumes whatever the user was doing.
func (a *authServer) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		page(w, http.StatusBadRequest, "Sign in failed: "+e)
		return
	}
	state, err := a.unsign(q.Get("state"), "state")
	if err != nil {
		page(w, http.StatusBadRequest, "This sign in link is no longer valid. Start again.")
		return
	}
	nonce, err := r.Cookie(nonceCookie)
	if err != nil || subtle.ConstantTimeCompare([]byte(nonce.Value), []byte(state.Nonce)) != 1 {
		page(w, http.StatusBadRequest, "This sign in did not start in this browser. Start again.")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: nonceCookie, Value: "", Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})

	user, err := a.cognitoUser(r.Context(), q.Get("code"), state.Verifier)
	if err != nil {
		page(w, http.StatusBadGateway, "Could not complete sign in. Try again.")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie,
		Value: a.sign(&claims{
			Typ: "session",
			Sub: user,
			Exp: time.Now().Add(sessionLife).Unix(),
		}),
		Path: "/", MaxAge: int(sessionLife.Seconds()),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, state.Return, http.StatusFound)
}

// cognitoUser exchanges a Cognito authorization code for the user's id. The id
// token comes straight from the token endpoint over TLS, so OIDC does not ask
// us to check its signature.
func (a *authServer) cognitoUser(ctx context.Context, code, verifier string) (string, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {a.cfg.cognitoClient},
		"code":          {code},
		"redirect_uri":  {a.url("/callback")},
		"code_verifier": {verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		a.cfg.cognitoDomain+"/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("cognito token endpoint said %d: %s", res.StatusCode, body)
	}
	var out struct {
		IDToken string `json:"id_token"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", err
	}
	parts := strings.Split(out.IDToken, ".")
	if len(parts) != 3 {
		return "", errors.New("cognito returned a malformed id token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", err
	}
	var id struct {
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(payload, &id); err != nil {
		return "", err
	}
	if id.Sub == "" {
		return "", errors.New("cognito returned an id token with no subject")
	}
	return id.Sub, nil
}

// session returns the signed in user, if there is one.
func (a *authServer) session(r *http.Request) (string, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", false
	}
	s, err := a.unsign(c.Value, "session")
	if err != nil {
		return "", false
	}
	return s.Sub, true
}

// Consent

var consentTmpl = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Authorize {{.Client}}</title>
<style>
body { font: 16px/1.5 system-ui, sans-serif; margin: 0 auto; max-width: 32rem; padding: 3rem 1rem; }
dt { font-weight: 600; margin-top: 1rem; }
dd { margin: 0; overflow-wrap: anywhere; }
button { font: inherit; padding: .5rem 1.25rem; margin-right: .5rem; }
</style>
</head>
<body>
<h1>Authorize {{.Client}}</h1>
<p><strong>{{.Client}}</strong> wants to use Cram MCP as you.</p>
<dl>
<dt>It will be able to</dt>
<dd>Read, add, change, and delete your topics, and record your quiz attempts.</dd>
<dt>It will not be able to</dt>
<dd>See your email address, or reach anything else in your account.</dd>
<dt>After you approve, you go to</dt>
<dd><code>{{.Redirect}}</code></dd>
</dl>
<p>Approve this only if you just asked {{.Client}} to connect to Cram.</p>
<form method="post" action="/consent">
<input type="hidden" name="request" value="{{.Request}}">
<button name="action" value="approve">Approve</button>
<button name="action" value="deny">Deny</button>
</form>
</body>
</html>`))

// consentPage asks the user to approve one client. The form carries a signed
// request bound to the user, which doubles as its CSRF token.
func (a *authServer) consentPage(w http.ResponseWriter, user, name, redirect, client, ret string) {
	req := a.sign(&claims{
		Typ:    "consent",
		Exp:    time.Now().Add(redirectLife).Unix(),
		Sub:    user,
		Client: client,
		Return: ret,
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	consentTmpl.Execute(w, struct{ Client, Redirect, Request string }{name, redirect, req})
}

func (a *authServer) consent(w http.ResponseWriter, r *http.Request) {
	user, ok := a.session(r)
	if !ok {
		page(w, http.StatusUnauthorized, "You are signed out. Start again.")
		return
	}
	req, err := a.unsign(r.FormValue("request"), "consent")
	if err != nil || req.Sub != user {
		page(w, http.StatusBadRequest, "This form is stale. Start again.")
		return
	}
	if r.FormValue("action") != "approve" {
		page(w, http.StatusOK, "Denied. You can close this page.")
		return
	}
	a.mu.Lock()
	a.consents[user+" "+req.Client] = time.Now().Add(consentLife)
	a.mu.Unlock()
	http.Redirect(w, r, req.Return, http.StatusFound)
}

func (a *authServer) hasConsent(user, client string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.consents[user+" "+client]
	return ok && time.Now().Before(exp)
}

// Token endpoint

func (a *authServer) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	switch r.FormValue("grant_type") {
	case "authorization_code":
		a.codeGrant(w, r)
	case "refresh_token":
		a.refreshGrant(w, r)
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type",
			"Use authorization_code or refresh_token.")
	}
}

func (a *authServer) codeGrant(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.prune()

	c := a.codes[r.FormValue("code")]
	if c == nil || time.Now().After(c.exp) {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "Unknown or expired authorization code.")
		return
	}
	// A code offered twice means someone else has a copy of it.
	if c.used {
		a.revokeFamily(c.family)
		oauthError(w, http.StatusBadRequest, "invalid_grant", "This authorization code was already used.")
		return
	}
	if c.client != r.FormValue("client_id") || c.redirectURI != r.FormValue("redirect_uri") {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "This code was issued to another client.")
		return
	}
	sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != c.challenge {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "The code_verifier does not match the code_challenge.")
		return
	}

	c.used = true
	c.family = token()
	a.issue(w, c.user, c.client, c.family)
}

func (a *authServer) refreshGrant(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.prune()

	t := a.refresh[r.FormValue("refresh_token")]
	if t == nil || time.Now().After(t.exp) {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "Unknown or expired refresh token.")
		return
	}
	// Reusing a refresh token means it leaked, so the whole family goes.
	if t.used {
		a.revokeFamily(t.family)
		oauthError(w, http.StatusBadRequest, "invalid_grant", "This refresh token was already used. Authorize again.")
		return
	}
	if id := r.FormValue("client_id"); id != "" && id != t.client {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "This refresh token was issued to another client.")
		return
	}
	t.used = true
	a.issue(w, t.user, t.client, t.family)
}

// issue mints an access token and the next refresh token in a family. Callers
// must hold a.mu.
func (a *authServer) issue(w http.ResponseWriter, user, client, family string) {
	access := a.sign(&claims{
		Typ:   "access",
		Iss:   a.cfg.baseURL,
		Aud:   a.resource(),
		Sub:   user,
		Scope: scopeCram,
		Exp:   time.Now().Add(accessLife).Unix(),
	})
	next := token()
	a.refresh[next] = &refreshToken{
		user:   user,
		client: client,
		family: family,
		exp:    time.Now().Add(refreshLife),
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(accessLife.Seconds()),
		"refresh_token": next,
		"scope":         scopeCram,
	})
}

// revokeFamily drops every refresh token descended from one authorization code.
// Callers must hold a.mu.
func (a *authServer) revokeFamily(family string) {
	for k, t := range a.refresh {
		if t.family == family {
			delete(a.refresh, k)
		}
	}
}

// prune drops what has expired. Callers must hold a.mu.
func (a *authServer) prune() {
	now := time.Now()
	for k, c := range a.codes {
		if now.After(c.exp) {
			delete(a.codes, k)
		}
	}
	for k, t := range a.refresh {
		if now.After(t.exp) {
			delete(a.refresh, k)
		}
	}
	for k, exp := range a.consents {
		if now.After(exp) {
			delete(a.consents, k)
		}
	}
}

// Helpers

func random(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

// token returns an unguessable identifier.
func token() string {
	return base64.RawURLEncoding.EncodeToString(random(32))
}

func b64(s string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(s))
}

func marshalBytes(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

// page shows the user a message, for the times an error cannot be handed back
// to the client that caused it.
func page(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><html lang="en"><head><meta charset="utf-8">`+
		`<meta name="viewport" content="width=device-width, initial-scale=1"><title>Cram MCP</title></head>`+
		`<body style="font: 16px/1.5 system-ui, sans-serif; margin: 0 auto; max-width: 32rem; padding: 3rem 1rem">`+
		`<p>%s</p></body></html>`, template.HTMLEscapeString(msg))
}
