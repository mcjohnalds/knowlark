package main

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
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mcjohnalds/cram-mcp/server/dsql"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const (
	scopeCram = "cram"

	accessLife   = time.Hour
	codeLife     = time.Minute
	sessionLife  = 30 * 24 * time.Hour
	redirectLife = 10 * time.Minute

	sessionCookie = "__Host-cram-session"
	nonceCookie   = "__Host-cram-nonce"

	secretTimeout = 3 * time.Second

	docTimeout  = 3 * time.Second
	docMaxBytes = 64 << 10

	cognitoTimeout = 5 * time.Second

	unavailable = "Cram is unavailable. Try again."
)

var cognitoFetch = &http.Client{Timeout: cognitoTimeout}

type config struct {
	baseURL       string
	cognitoDomain string
	cognitoClient string
	signingKey    []byte
	fetch         *http.Client
}

func configFromEnv(ctx context.Context) (*config, error) {
	cfg := &config{
		baseURL:       strings.TrimSuffix(os.Getenv("BASE_URL"), "/"),
		cognitoDomain: strings.TrimSuffix(os.Getenv("COGNITO_DOMAIN"), "/"),
		cognitoClient: os.Getenv("COGNITO_CLIENT_ID"),
	}
	blob := os.Getenv("SIGNING_KEY_CIPHERTEXT")
	if cfg.baseURL == "" || cfg.cognitoDomain == "" || cfg.cognitoClient == "" || blob == "" {
		return nil, errors.New(
			"BASE_URL, COGNITO_DOMAIN, COGNITO_CLIENT_ID, and SIGNING_KEY_CIPHERTEXT must be set")
	}
	key, err := fetchSigningKey(ctx, blob)
	if err != nil {
		return nil, err
	}
	cfg.signingKey = key
	return cfg, nil
}

func fetchSigningKey(ctx context.Context, blob string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, secretTimeout)
	defer cancel()

	ciphertext, err := base64.StdEncoding.DecodeString(blob)
	if err != nil {
		return nil, fmt.Errorf("decode SIGNING_KEY_CIPHERTEXT: %w", err)
	}
	aws, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	out, err := kms.NewFromConfig(aws).Decrypt(ctx,
		&kms.DecryptInput{CiphertextBlob: ciphertext})
	if err != nil {
		return nil, fmt.Errorf("decrypt signing key: %w", err)
	}
	if len(out.Plaintext) == 0 {
		return nil, errors.New("signing key is empty")
	}
	return out.Plaintext, nil
}

type authServer struct {
	cfg   *config
	key   []byte
	fetch *http.Client
	pool  *pgxpool.Pool
	log   *slog.Logger
}

func newAuthServer(
	cfg *config, pool *pgxpool.Pool, log *slog.Logger,
) *authServer {
	key := cfg.signingKey
	if len(key) == 0 {
		key = random(32)
	}
	fetch := cfg.fetch
	if fetch == nil {
		fetch = safeClient()
	}
	return &authServer{
		cfg:   cfg,
		key:   key,
		fetch: fetch,
		pool:  pool,
		log:   log,
	}
}

func (a *authServer) routes(mux *http.ServeMux) {
	mux.Handle("/.well-known/oauth-protected-resource", a.resourceMetadata())
	mux.Handle("/.well-known/oauth-protected-resource/mcp", a.resourceMetadata())
	mux.Handle("/.well-known/oauth-authorization-server", cors(http.HandlerFunc(a.serverMetadata)))
	mux.Handle("/token", cors(http.HandlerFunc(a.token)))
	mux.HandleFunc("GET /authorize", a.authorize)
	mux.HandleFunc("GET /callback", a.callback)
	mux.HandleFunc("POST /consent", a.consent)
	mux.HandleFunc("GET /login", a.login)
	mux.HandleFunc("GET /logout", a.logout)
}

func (a *authServer) resource() string { return a.cfg.baseURL + "/mcp" }

func (a *authServer) url(path string) string { return a.cfg.baseURL + path }

type claims struct {
	Typ      string `json:"typ"`
	Exp      int64  `json:"exp,omitempty"`
	Iss      string `json:"iss,omitempty"`
	Aud      string `json:"aud,omitempty"`
	Sub      string `json:"sub,omitempty"`
	Scope    string `json:"scope,omitempty"`
	Client   string `json:"client,omitempty"`
	Nonce    string `json:"nonce,omitempty"`
	Return   string `json:"return,omitempty"`
	Verifier string `json:"verifier,omitempty"`
	Grant    string `json:"grant,omitempty"`
	Rotation int    `json:"rotation,omitempty"`
}

func (a *authServer) sign(c *claims) string {
	header := b64(`{"alg":"HS256","typ":"JWT"}`)
	payload := b64(string(marshalBytes(c)))
	body := header + "." + payload
	return body + "." + base64.RawURLEncoding.EncodeToString(a.mac(body))
}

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
		return nil, fmt.Errorf("want %s token, got %s", typ, c.Typ)
	}
	if c.Exp != 0 && time.Now().After(time.Unix(c.Exp, 0)) {
		return nil, errors.New("expired")
	}
	return &c, nil
}

func (a *authServer) mac(body string) []byte {
	h := hmac.New(sha256.New, a.key)
	h.Write([]byte(body))
	return h.Sum(nil)
}

func (a *authServer) verifyToken(
	ctx context.Context, token string, _ *http.Request,
) (*sdkauth.TokenInfo, error) {
	c, err := a.unsign(token, "access")
	if err == nil && c.Aud != a.resource() {
		err = fmt.Errorf("wrong audience %q", c.Aud)
	}
	if err != nil {
		a.fail(ctx, err)
		return nil, fmt.Errorf("%w: %v", sdkauth.ErrInvalidToken, err)
	}
	return &sdkauth.TokenInfo{
		Scopes:     strings.Fields(c.Scope),
		Expiration: time.Unix(c.Exp, 0),
		UserID:     c.Sub,
	}, nil
}

func (a *authServer) requireToken(next http.Handler) http.Handler {
	verified := sdkauth.RequireBearerToken(a.verifyToken, &sdkauth.RequireBearerTokenOptions{
		Scopes:              []string{scopeCram},
		ResourceMetadataURL: a.url("/.well-known/oauth-protected-resource"),
	})(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fields := strings.Fields(r.Header.Get("Authorization"))
		if len(fields) != 2 || !strings.EqualFold(fields[0], "bearer") {
			a.fail(r.Context(), errors.New("no bearer token"))
			w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer resource_metadata=%q, scope=%q",
				a.url("/.well-known/oauth-protected-resource"), scopeCram))
			http.Error(w, "no bearer token", http.StatusUnauthorized)
			return
		}
		verified.ServeHTTP(w, r)
	})
}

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
		a.failPage(w, r, http.StatusMethodNotAllowed, "Method not allowed.", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                a.cfg.baseURL,
		"authorization_endpoint":                a.url("/authorize"),
		"token_endpoint":                        a.url("/token"),
		"scopes_supported":                      []string{scopeCram},
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"code_challenge_methods_supported":      []string{"S256"},
		"client_id_metadata_document_supported": true,
	})
}

type clientDoc struct {
	ClientId     string   `json:"client_id"`
	ClientName   string   `json:"client_name"`
	RedirectURIs []string `json:"redirect_uris"`
}

func checkClientId(id string) error {
	u, err := url.Parse(id)
	if err != nil {
		return errors.New("client_id is not a URL")
	}
	if u.Scheme != "https" {
		return errors.New("client_id must use https")
	}
	if u.Host == "" || u.User != nil {
		return errors.New("client_id must have a host and no userinfo")
	}
	if u.Path == "" || u.Path == "/" {
		return errors.New("client_id must have a path")
	}
	if u.Fragment != "" {
		return errors.New("client_id must not have a fragment")
	}
	return nil
}

func (a *authServer) client(
	ctx context.Context, id string,
) (*clientDoc, error) {
	if err := checkClientId(id); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, docTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := a.fetch.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("client_id document: status %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, docMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > docMaxBytes {
		return nil, errors.New("client_id document too large")
	}

	var doc clientDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, errors.New("client_id document is not JSON")
	}
	if doc.ClientId != id {
		return nil, errors.New("client_id document has the wrong client_id")
	}
	if len(doc.RedirectURIs) == 0 {
		return nil, errors.New("client_id document has no redirect_uris")
	}
	for _, u := range doc.RedirectURIs {
		if err := checkRedirect(u); err != nil {
			return nil, err
		}
	}
	if doc.ClientName == "" {
		doc.ClientName = "An unnamed MCP client"
	}
	return &doc, nil
}

func safeClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second, Control: blockPrivate}
	return &http.Client{
		Transport: &http.Transport{DialContext: dialer.DialContext},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("client_id document must not redirect")
		},
	}
}

func blockPrivate(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("bad address %q", address)
	}
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return fmt.Errorf("address %s is not public", ip)
	}
	return nil
}

func checkRedirect(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() {
		return fmt.Errorf("redirect_uri %q is not absolute", raw)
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
		return fmt.Errorf("redirect_uri %q must use https", raw)
	case "javascript", "data", "file", "vbscript", "blob", "about":
		return fmt.Errorf("redirect_uri %q has a forbidden scheme", raw)
	default:
		return nil
	}
}

func isLoopback(host string) bool {
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}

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

func (a *authServer) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	clientId := q.Get("client_id")
	client, err := a.client(r.Context(), clientId)
	if err != nil {
		a.failPage(w, r, http.StatusBadRequest,
			"Cannot read the client metadata document.", err)
		return
	}
	redirect := q.Get("redirect_uri")
	if !matchRedirect(client.RedirectURIs, redirect) {
		a.failPage(w, r, http.StatusBadRequest, "Unlisted redirect_uri.",
			fmt.Errorf("redirect_uri %q is not listed for %s", redirect, clientId))
		return
	}

	state := q.Get("state")
	if q.Get("response_type") != "code" {
		a.failRedirect(w, r, failRedirectOptions{
			redirect: redirect,
			state:    state,
			code:     "unsupported_response_type",
			desc:     "response_type must be code",
		})
		return
	}
	if q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256" {
		a.failRedirect(w, r, failRedirectOptions{
			redirect: redirect,
			state:    state,
			code:     "invalid_request",
			desc:     "code_challenge_method must be S256",
		})
		return
	}
	if s := q.Get("scope"); s != "" && s != scopeCram {
		a.failRedirect(w, r, failRedirectOptions{
			redirect: redirect,
			state:    state,
			code:     "invalid_scope",
			desc:     "scope must be cram",
		})
		return
	}
	if res := q.Get("resource"); res != "" && strings.TrimSuffix(res, "/") != a.resource() {
		a.failRedirect(w, r, failRedirectOptions{
			redirect: redirect,
			state:    state,
			code:     "invalid_target",
			desc:     "resource must be " + a.resource(),
		})
		return
	}

	user, ok := a.session(r)
	if !ok {
		a.toCognito(w, r, "/authorize?"+r.URL.RawQuery)
		return
	}
	allowed, err := dsql.IsClientAllowed(r.Context(), a.pool, user, clientId)
	if err != nil {
		a.failPage(w, r, http.StatusServiceUnavailable, unavailable, err)
		return
	}
	if !allowed {
		a.consentPage(w, r, consentPageOptions{
			user:     user,
			name:     client.ClientName,
			client:   clientId,
			redirect: redirect,
			returnTo: "/authorize?" + r.URL.RawQuery,
		})
		return
	}

	code, err := a.newCode(r.Context(), newCodeOptions{
		user:      user,
		client:    clientId,
		redirect:  redirect,
		challenge: q.Get("code_challenge"),
	})
	if err != nil {
		a.failPage(w, r, http.StatusServiceUnavailable, unavailable, err)
		return
	}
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

type newCodeOptions struct {
	user      uuid.UUID
	client    string
	redirect  string
	challenge string
}

func (a *authServer) newCode(
	ctx context.Context, in newCodeOptions,
) (string, error) {
	code := token()
	err := dsql.InsertAuthorizationCode(ctx, a.pool,
		dsql.InsertAuthorizationCodeOptions{
			Hash:      codeHash(code),
			UserId:    in.user,
			ClientId:  in.client,
			Redirect:  in.redirect,
			Challenge: in.challenge,
			ExpiresAt: time.Now().Add(codeLife),
		})
	if err != nil {
		return "", err
	}
	return code, nil
}

func codeHash(code string) string {
	sum := sha256.Sum256([]byte(code))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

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

func (a *authServer) toCognito(
	w http.ResponseWriter, r *http.Request, ret string,
) {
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

func (a *authServer) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		a.failPage(w, r, http.StatusBadRequest, "Sign in failed: "+e, nil)
		return
	}
	state, err := a.unsign(q.Get("state"), "state")
	if err != nil {
		a.failPage(w, r, http.StatusBadRequest, "Sign in expired. Start again.", err)
		return
	}
	nonce, err := r.Cookie(nonceCookie)
	if err != nil || subtle.ConstantTimeCompare([]byte(nonce.Value), []byte(state.Nonce)) != 1 {
		a.failPage(w, r, http.StatusBadRequest, "Sign in did not start in this browser. Start again.", nil)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: nonceCookie, Value: "", Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})

	sub, err := a.cognitoUser(r.Context(), q.Get("code"), state.Verifier)
	if err != nil {
		a.failPage(w, r, http.StatusBadGateway, "Sign in failed. Try again.", err)
		return
	}
	user, err := dsql.EnsureUser(r.Context(), a.pool, sub)
	if err != nil {
		a.failPage(w, r, http.StatusServiceUnavailable, unavailable, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie,
		Value: a.sign(&claims{
			Typ: "session",
			Sub: user.String(),
			Exp: time.Now().Add(sessionLife).Unix(),
		}),
		Path: "/", MaxAge: int(sessionLife.Seconds()),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, state.Return, http.StatusFound)
}

func (a *authServer) cognitoUser(
	ctx context.Context, code, verifier string,
) (string, error) {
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
	res, err := cognitoFetch.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("cognito token endpoint: status %d: %s", res.StatusCode, body)
	}
	var out struct {
		IdToken string `json:"id_token"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", err
	}
	parts := strings.Split(out.IdToken, ".")
	if len(parts) != 3 {
		return "", errors.New("malformed cognito id token")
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
		return "", errors.New("cognito id token has no subject")
	}
	return id.Sub, nil
}

func (a *authServer) session(r *http.Request) (uuid.UUID, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return uuid.Nil, false
	}
	s, err := a.unsign(c.Value, "session")
	if err != nil {
		return uuid.Nil, false
	}
	user, err := uuid.Parse(s.Sub)
	if err != nil {
		return uuid.Nil, false
	}
	return user, true
}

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
<dt>It identifies itself as</dt>
<dd><code>{{.ClientId}}</code></dd>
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

type consentPageOptions struct {
	user     uuid.UUID
	name     string
	client   string
	redirect string
	returnTo string
}

func (a *authServer) consentPage(
	w http.ResponseWriter, r *http.Request, in consentPageOptions,
) {
	req := a.sign(&claims{
		Typ:    "consent",
		Exp:    time.Now().Add(redirectLife).Unix(),
		Sub:    in.user.String(),
		Client: in.client,
		Return: in.returnTo,
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	data := struct{ Client, ClientId, Redirect, Request string }{
		in.name, in.client, in.redirect, req,
	}
	if err := consentTmpl.Execute(w, data); err != nil {
		a.fail(r.Context(), err)
	}
}

func (a *authServer) consent(w http.ResponseWriter, r *http.Request) {
	user, ok := a.session(r)
	if !ok {
		a.failPage(w, r, http.StatusUnauthorized, "You are signed out. Start again.", nil)
		return
	}
	req, err := a.unsign(r.FormValue("request"), "consent")
	if err != nil || req.Sub != user.String() {
		a.failPage(w, r, http.StatusBadRequest, "Form expired. Start again.", nil)
		return
	}
	if r.FormValue("action") != "approve" {
		page(w, http.StatusOK, "Denied. Close this page.")
		return
	}
	if err := dsql.AllowClient(r.Context(), a.pool, user, req.Client); err != nil {
		a.failPage(w, r, http.StatusServiceUnavailable, unavailable, err)
		return
	}
	http.Redirect(w, r, req.Return, http.StatusFound)
}

func (a *authServer) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		a.failPage(w, r, http.StatusMethodNotAllowed, "Method not allowed.", nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	switch r.FormValue("grant_type") {
	case "authorization_code":
		a.codeGrant(w, r)
	case "refresh_token":
		a.refreshGrant(w, r)
	default:
		a.failOAuth(w, r, failOAuthOptions{
			status: http.StatusBadRequest,
			code:   "unsupported_grant_type",
			desc:   "grant_type must be authorization_code or refresh_token",
		})
	}
}

func (a *authServer) codeGrant(w http.ResponseWriter, r *http.Request) {
	hash := codeHash(r.FormValue("code"))
	sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
	grant, err := dsql.RedeemAuthorizationCode(r.Context(), a.pool,
		dsql.RedeemAuthorizationCodeOptions{
			Hash:     hash,
			ClientId: r.FormValue("client_id"),
			Redirect: r.FormValue("redirect_uri"),
			Verifier: base64.RawURLEncoding.EncodeToString(sum[:]),
		})
	if errors.Is(err, dsql.ErrInvalidGrant) {
		err := dsql.RevokeReplayedCode(r.Context(), a.pool, hash)
		if err != nil {
			a.failOAuth(w, r, failOAuthOptions{
				status: http.StatusServiceUnavailable,
				code:   "server_error",
				desc:   unavailable,
				cause:  err,
			})
			return
		}
		a.failOAuth(w, r, failOAuthOptions{
			status: http.StatusBadRequest,
			code:   "invalid_grant",
			desc:   "invalid authorization code",
		})
		return
	}
	if err != nil {
		a.failOAuth(w, r, failOAuthOptions{
			status: http.StatusServiceUnavailable,
			code:   "server_error",
			desc:   unavailable,
			cause:  err,
		})
		return
	}
	a.issue(w, grant.UserId, grant.Id, 0)
}

func (a *authServer) refreshGrant(w http.ResponseWriter, r *http.Request) {
	t, err := a.unsign(r.FormValue("refresh_token"), "refresh")
	var grantId uuid.UUID
	if err == nil {
		grantId, err = uuid.Parse(t.Grant)
	}
	if err != nil {
		a.failOAuth(w, r, failOAuthOptions{
			status: http.StatusBadRequest,
			code:   "invalid_grant",
			desc:   "invalid refresh token",
		})
		return
	}
	grant, err := dsql.RotateRefreshGrant(r.Context(), a.pool,
		grantId, r.FormValue("client_id"), t.Rotation)
	if errors.Is(err, dsql.ErrInvalidGrant) {
		err := dsql.RevokeGrant(r.Context(), a.pool, grantId)
		if err != nil {
			a.failOAuth(w, r, failOAuthOptions{
				status: http.StatusServiceUnavailable,
				code:   "server_error",
				desc:   unavailable,
				cause:  err,
			})
			return
		}
		a.failOAuth(w, r, failOAuthOptions{
			status: http.StatusBadRequest,
			code:   "invalid_grant",
			desc:   "invalid refresh token",
		})
		return
	}
	if err != nil {
		a.failOAuth(w, r, failOAuthOptions{
			status: http.StatusServiceUnavailable,
			code:   "server_error",
			desc:   unavailable,
			cause:  err,
		})
		return
	}
	a.issue(w, grant.UserId, grant.Id, grant.Rotation)
}

func (a *authServer) issue(
	w http.ResponseWriter, user, grant uuid.UUID, rotation int,
) {
	access := a.sign(&claims{
		Typ:   "access",
		Iss:   a.cfg.baseURL,
		Aud:   a.resource(),
		Sub:   user.String(),
		Scope: scopeCram,
		Exp:   time.Now().Add(accessLife).Unix(),
	})
	refresh := a.sign(&claims{
		Typ:      "refresh",
		Grant:    grant.String(),
		Rotation: rotation,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(accessLife.Seconds()),
		"refresh_token": refresh,
		"scope":         scopeCram,
	})
}

func random(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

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

func page(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><html lang="en"><head><meta charset="utf-8">`+
		`<meta name="viewport" content="width=device-width, initial-scale=1"><title>Cram MCP</title></head>`+
		`<body style="font: 16px/1.5 system-ui, sans-serif; margin: 0 auto; max-width: 32rem; padding: 3rem 1rem">`+
		`<p>%s</p></body></html>`, template.HTMLEscapeString(msg))
}

func (a *authServer) failPage(
	w http.ResponseWriter, r *http.Request, status int, msg string, cause error,
) {
	if cause == nil {
		cause = errors.New(msg)
	}
	a.fail(r.Context(), cause)
	page(w, status, msg)
}

type failOAuthOptions struct {
	status int
	code   string
	desc   string
	cause  error
}

func (a *authServer) failOAuth(
	w http.ResponseWriter, r *http.Request, in failOAuthOptions,
) {
	cause := in.cause
	if cause == nil {
		cause = errors.New(in.code + ": " + in.desc)
	}
	a.fail(r.Context(), cause)
	writeJSON(w, in.status, map[string]string{
		"error": in.code, "error_description": in.desc,
	})
}

func (a *authServer) fail(ctx context.Context, cause error) {
	a.log.ErrorContext(ctx, "error", "err", cause.Error())
}

type failRedirectOptions struct {
	redirect string
	state    string
	code     string
	desc     string
}

func (a *authServer) failRedirect(
	w http.ResponseWriter, r *http.Request, in failRedirectOptions,
) {
	a.fail(r.Context(), errors.New(in.code+": "+in.desc))
	to, err := url.Parse(in.redirect)
	if err != nil {
		page(w, http.StatusBadRequest, in.desc)
		return
	}
	v := to.Query()
	v.Set("error", in.code)
	v.Set("error_description", in.desc)
	if in.state != "" {
		v.Set("state", in.state)
	}
	to.RawQuery = v.Encode()
	http.Redirect(w, r, to.String(), http.StatusFound)
}
