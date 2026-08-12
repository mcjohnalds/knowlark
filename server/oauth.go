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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/awslabs/aurora-dsql-connectors/go/pgx/occretry"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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
	docMinLife  = time.Minute
	docLife     = 15 * time.Minute
	docMaxLife  = 24 * time.Hour

	unavailable = "Cram is unavailable. Try again in a moment."
)

type config struct {
	baseURL       string
	cognitoDomain string
	cognitoClient string
	signingKey    []byte
	fetch         *http.Client
}

func configFromEnv(ctx context.Context) (*config, error) {
	base := strings.TrimSuffix(os.Getenv("BASE_URL"), "/")
	if base == "" {
		return nil, nil
	}
	cfg := &config{
		baseURL:       base,
		cognitoDomain: strings.TrimSuffix(os.Getenv("COGNITO_DOMAIN"), "/"),
		cognitoClient: os.Getenv("COGNITO_CLIENT_ID"),
	}
	blob := os.Getenv("SIGNING_KEY_CIPHERTEXT")
	if cfg.cognitoDomain == "" || cfg.cognitoClient == "" || blob == "" {
		return nil, errors.New(
			"BASE_URL is set, so COGNITO_DOMAIN, COGNITO_CLIENT_ID, and SIGNING_KEY_CIPHERTEXT must be too")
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
		return nil, fmt.Errorf("SIGNING_KEY_CIPHERTEXT is not base64: %w", err)
	}
	aws, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot load the AWS config: %w", err)
	}
	out, err := kms.NewFromConfig(aws).Decrypt(ctx,
		&kms.DecryptInput{CiphertextBlob: ciphertext})
	if err != nil {
		return nil, fmt.Errorf("cannot decrypt the signing key: %w", err)
	}
	if len(out.Plaintext) == 0 {
		return nil, errors.New("the signing key is empty")
	}
	return out.Plaintext, nil
}

type cachedDoc struct {
	doc *clientDoc
	exp time.Time
}

type authServer struct {
	cfg   *config
	key   []byte
	fetch *http.Client
	pool  *pgxpool.Pool
	log   *slog.Logger

	mu   sync.Mutex
	docs map[string]*cachedDoc
}

func newAuthServer(cfg *config, pool *pgxpool.Pool, log *slog.Logger) *authServer {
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
		docs:  map[string]*cachedDoc{},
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
		return nil, fmt.Errorf("want a %s token, got %s", typ, c.Typ)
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

func (a *authServer) verifyToken(ctx context.Context, token string, _ *http.Request) (*sdkauth.TokenInfo, error) {
	c, err := a.unsign(token, "access")
	if err == nil && c.Aud != a.resource() {
		err = fmt.Errorf("token audience is %q", c.Aud)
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
			a.failToken(w, r, errors.New("no bearer token"))
			return
		}
		verified.ServeHTTP(w, r)
	})
}

func (a *authServer) failToken(w http.ResponseWriter, r *http.Request, cause error) {
	a.fail(r.Context(), cause)
	w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer resource_metadata=%q, scope=%q",
		a.url("/.well-known/oauth-protected-resource"), scopeCram))
	http.Error(w, cause.Error(), http.StatusUnauthorized)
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
	ClientID     string   `json:"client_id"`
	ClientName   string   `json:"client_name"`
	RedirectURIs []string `json:"redirect_uris"`
}

func (a *authServer) client(ctx context.Context, id string) (*clientDoc, error) {
	if err := checkClientID(id); err != nil {
		return nil, err
	}
	if doc, ok := a.cachedDoc(id); ok {
		return doc, nil
	}
	doc, life, err := a.fetchDoc(ctx, id)
	if err != nil {
		return nil, err
	}
	a.cacheDoc(id, doc, life)
	return doc, nil
}

func (a *authServer) cacheDoc(id string, doc *clientDoc, life time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for k, c := range a.docs {
		if now.After(c.exp) {
			delete(a.docs, k)
		}
	}
	a.docs[id] = &cachedDoc{doc: doc, exp: now.Add(life)}
}

func (a *authServer) cachedDoc(id string) (*clientDoc, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.docs[id]
	if c == nil || time.Now().After(c.exp) {
		return nil, false
	}
	return c.doc, true
}

func checkClientID(id string) error {
	u, err := url.Parse(id)
	if err != nil {
		return errors.New("client_id is not a URL")
	}
	if u.Scheme != "https" {
		return errors.New("client_id must use https")
	}
	if u.Host == "" || u.User != nil {
		return errors.New("client_id must name a host and carry no userinfo")
	}
	if u.Path == "" || u.Path == "/" {
		return errors.New("client_id must have a path component")
	}
	if u.Fragment != "" {
		return errors.New("client_id must not have a fragment")
	}
	return nil
}

func (a *authServer) fetchDoc(ctx context.Context, id string) (*clientDoc, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, docTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := a.fetch.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("the client_id document said %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, docMaxBytes+1))
	if err != nil {
		return nil, 0, err
	}
	if len(body) > docMaxBytes {
		return nil, 0, errors.New("the client_id document is too large")
	}

	var doc clientDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, 0, errors.New("the client_id document is not JSON")
	}
	if doc.ClientID != id {
		return nil, 0, errors.New("the client_id document names another client_id")
	}
	if len(doc.RedirectURIs) == 0 {
		return nil, 0, errors.New("the client_id document lists no redirect_uris")
	}
	for _, u := range doc.RedirectURIs {
		if err := checkRedirect(u); err != nil {
			return nil, 0, err
		}
	}
	if doc.ClientName == "" {
		doc.ClientName = "An unnamed MCP client"
	}
	return &doc, cacheLife(res.Header.Get("Cache-Control")), nil
}

func cacheLife(header string) time.Duration {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "no-store" || part == "no-cache" {
			return docMinLife
		}
		if !strings.HasPrefix(part, "max-age=") {
			continue
		}
		n, err := strconv.Atoi(strings.TrimPrefix(part, "max-age="))
		if err != nil {
			break
		}
		return min(max(time.Duration(n)*time.Second, docMinLife), docMaxLife)
	}
	return docLife
}

func safeClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second, Control: blockPrivate}
	return &http.Client{
		Transport: &http.Transport{DialContext: dialer.DialContext},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("a client_id document must not redirect")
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
		return fmt.Errorf("cannot parse the address %q", address)
	}
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return fmt.Errorf("the address %s is not on the public internet", ip)
	}
	return nil
}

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

	clientID := q.Get("client_id")
	client, err := a.client(r.Context(), clientID)
	if err != nil {
		a.failPage(w, r, http.StatusBadRequest, "Cram could not read this client's Client ID Metadata Document. "+
			"The client_id must be an https URL that serves the client's metadata.", err)
		return
	}
	redirect := q.Get("redirect_uri")
	if !matchRedirect(client.RedirectURIs, redirect) {
		a.failPage(w, r, http.StatusBadRequest, "This client asked to be sent somewhere its metadata does not list.",
			fmt.Errorf("redirect_uri %q is not listed for %s", redirect, clientID))
		return
	}

	state := q.Get("state")
	if q.Get("response_type") != "code" {
		a.failRedirect(w, r, redirect, state, "unsupported_response_type", "Only the code response type is supported.")
		return
	}
	if q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256" {
		a.failRedirect(w, r, redirect, state, "invalid_request", "PKCE with code_challenge_method=S256 is required.")
		return
	}
	if s := q.Get("scope"); s != "" && s != scopeCram {
		a.failRedirect(w, r, redirect, state, "invalid_scope", "The only scope is `cram`.")
		return
	}
	if res := q.Get("resource"); res != "" && strings.TrimSuffix(res, "/") != a.resource() {
		a.failRedirect(w, r, redirect, state, "invalid_target", "This server only issues tokens for "+a.resource()+".")
		return
	}

	user, ok := a.session(r)
	if !ok {
		a.toCognito(w, r, "/authorize?"+r.URL.RawQuery)
		return
	}
	allowed, err := a.clientAllowed(r.Context(), user, clientID)
	if err != nil {
		a.failDBPage(w, r, err)
		return
	}
	if !allowed {
		a.consentPage(w, r, user, client.ClientName, clientID, redirect, "/authorize?"+r.URL.RawQuery)
		return
	}

	code, err := a.newCode(r.Context(), user, clientID, redirect, q.Get("code_challenge"))
	if err != nil {
		a.failDBPage(w, r, err)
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

func (a *authServer) newCode(ctx context.Context, user, client, redirect, challenge string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	code := token()
	args := pgx.NamedArgs{
		"code_hash":      codeHash(code),
		"grant_id":       uuid.NewString(),
		"user_id":        user,
		"client_id":      client,
		"redirect_uri":   redirect,
		"code_challenge": challenge,
		"expires_at":     time.Now().Add(codeLife),
	}
	err := occretry.ExecWithRetry(ctx, a.pool, occretry.DefaultConfig(), `
		INSERT INTO authorization_codes (
			code_hash, grant_id, user_id, client_id,
			redirect_uri, code_challenge, used, expires_at
		) VALUES (
			@code_hash, @grant_id, @user_id, @client_id,
			@redirect_uri, @code_challenge, false, @expires_at
		)
	`, args)
	if err != nil {
		return "", fmt.Errorf("cannot store the authorization code: %w", err)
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

func (a *authServer) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		a.failPage(w, r, http.StatusBadRequest, "Sign in failed: "+e, nil)
		return
	}
	state, err := a.unsign(q.Get("state"), "state")
	if err != nil {
		a.failPage(w, r, http.StatusBadRequest, "This sign in link is no longer valid. Start again.", err)
		return
	}
	nonce, err := r.Cookie(nonceCookie)
	if err != nil || subtle.ConstantTimeCompare([]byte(nonce.Value), []byte(state.Nonce)) != 1 {
		a.failPage(w, r, http.StatusBadRequest, "This sign in did not start in this browser. Start again.", nil)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: nonceCookie, Value: "", Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})

	user, err := a.cognitoUser(r.Context(), q.Get("code"), state.Verifier)
	if err != nil {
		a.failPage(w, r, http.StatusBadGateway, "Could not complete sign in. Try again.", err)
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
<dd><code>{{.ClientID}}</code></dd>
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

func (a *authServer) consentPage(w http.ResponseWriter, r *http.Request, user, name, client, redirect, ret string) {
	req := a.sign(&claims{
		Typ:    "consent",
		Exp:    time.Now().Add(redirectLife).Unix(),
		Sub:    user,
		Client: client,
		Return: ret,
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	if err := consentTmpl.Execute(w, struct{ Client, ClientID, Redirect, Request string }{name, client, redirect, req}); err != nil {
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
	if err != nil || req.Sub != user {
		a.failPage(w, r, http.StatusBadRequest, "This form is stale. Start again.", nil)
		return
	}
	if r.FormValue("action") != "approve" {
		page(w, http.StatusOK, "Denied. You can close this page.")
		return
	}
	if err := a.allowClient(r.Context(), user, req.Client); err != nil {
		a.failDBPage(w, r, err)
		return
	}
	http.Redirect(w, r, req.Return, http.StatusFound)
}

func (a *authServer) allowClient(ctx context.Context, user, client string) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	err := occretry.ExecWithRetry(ctx, a.pool, occretry.DefaultConfig(), `
		INSERT INTO authorized_clients (user_id, client_id)
		VALUES ($1, $2)
		ON CONFLICT (user_id, client_id) DO NOTHING
	`, user, client)
	if err != nil {
		return fmt.Errorf("cannot record the authorized client: %w", err)
	}
	return nil
}

func (a *authServer) clientAllowed(ctx context.Context, user, client string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	var one int
	err := a.pool.QueryRow(ctx, `
		SELECT 1 FROM authorized_clients
		WHERE user_id = $1 AND client_id = $2
	`, user, client).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot read the authorized client: %w", err)
	}
	return true, nil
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
		a.failOAuth(w, r, http.StatusBadRequest, "unsupported_grant_type",
			"Use authorization_code or refresh_token.")
	}
}

func (a *authServer) codeGrant(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), txTimeout)
	defer cancel()

	hash := codeHash(r.FormValue("code"))
	sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
	verifier := base64.RawURLEncoding.EncodeToString(sum[:])
	clientID := r.FormValue("client_id")
	redirect := r.FormValue("redirect_uri")

	var user, grant, denied string
	err := occretry.WithRetry(ctx, a.pool, occretry.DefaultConfig(), func(tx pgx.Tx) error {
		user, grant, denied = "", "", ""

		var row struct {
			grant     string
			user      string
			client    string
			redirect  string
			challenge string
			used      bool
		}
		err := tx.QueryRow(ctx, `
			SELECT grant_id, user_id, client_id, redirect_uri, code_challenge, used
			FROM authorization_codes
			WHERE code_hash = $1 AND expires_at > now()
		`, hash).Scan(&row.grant, &row.user, &row.client, &row.redirect, &row.challenge, &row.used)
		if errors.Is(err, pgx.ErrNoRows) {
			denied = "Unknown or expired authorization code."
			return nil
		}
		if err != nil {
			return err
		}
		if row.used {
			if _, err := tx.Exec(ctx, "DELETE FROM refresh_grants WHERE id = $1", row.grant); err != nil {
				return err
			}
			denied = "This authorization code was already used."
			return nil
		}
		if row.client != clientID || row.redirect != redirect {
			denied = "This code was issued to another client."
			return nil
		}
		if row.challenge != verifier {
			denied = "The code_verifier does not match the code_challenge."
			return nil
		}
		tag, err := tx.Exec(ctx, `
			UPDATE authorization_codes SET used = true
			WHERE code_hash = $1 AND used = false
		`, hash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			denied = "This authorization code was already used."
			return nil
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO refresh_grants (id, user_id, client_id, rotation)
			VALUES (@id, @user_id, @client_id, 0)
		`, pgx.NamedArgs{
			"id":        row.grant,
			"user_id":   row.user,
			"client_id": row.client,
		}); err != nil {
			return err
		}
		user, grant = row.user, row.grant
		return nil
	})
	if err != nil {
		a.failDB(w, r, err)
		return
	}
	if denied != "" {
		a.failOAuth(w, r, http.StatusBadRequest, "invalid_grant", denied)
		return
	}
	a.issue(w, user, grant, 0)
}

func (a *authServer) refreshGrant(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), txTimeout)
	defer cancel()

	t, err := a.unsign(r.FormValue("refresh_token"), "refresh")
	if err != nil {
		a.failOAuth(w, r, http.StatusBadRequest, "invalid_grant", "Unknown refresh token.")
		return
	}
	clientID := r.FormValue("client_id")

	var user, denied string
	var rotation int
	err = occretry.WithRetry(ctx, a.pool, occretry.DefaultConfig(), func(tx pgx.Tx) error {
		user, denied, rotation = "", "", 0

		var row struct {
			user     string
			client   string
			rotation int
		}
		err := tx.QueryRow(ctx, `
			SELECT user_id, client_id, rotation
			FROM refresh_grants
			WHERE id = $1
		`, t.Grant).Scan(&row.user, &row.client, &row.rotation)
		if errors.Is(err, pgx.ErrNoRows) {
			denied = "Unknown or revoked refresh token. Authorize again."
			return nil
		}
		if err != nil {
			return err
		}
		if row.rotation != t.Rotation {
			if _, err := tx.Exec(ctx, "DELETE FROM refresh_grants WHERE id = $1", t.Grant); err != nil {
				return err
			}
			denied = "This refresh token was already used. Authorize again."
			return nil
		}
		if clientID != "" && clientID != row.client {
			denied = "This refresh token was issued to another client."
			return nil
		}
		var next int
		err = tx.QueryRow(ctx, `
			UPDATE refresh_grants SET rotation = rotation + 1
			WHERE id = $1 AND rotation = $2
			RETURNING rotation
		`, t.Grant, t.Rotation).Scan(&next)
		if errors.Is(err, pgx.ErrNoRows) {
			denied = "Unknown or revoked refresh token. Authorize again."
			return nil
		}
		if err != nil {
			return err
		}
		user, rotation = row.user, next
		return nil
	})
	if err != nil {
		a.failDB(w, r, err)
		return
	}
	if denied != "" {
		a.failOAuth(w, r, http.StatusBadRequest, "invalid_grant", denied)
		return
	}
	a.issue(w, user, t.Grant, rotation)
}

func (a *authServer) issue(w http.ResponseWriter, user, grant string, rotation int) {
	access := a.sign(&claims{
		Typ:   "access",
		Iss:   a.cfg.baseURL,
		Aud:   a.resource(),
		Sub:   user,
		Scope: scopeCram,
		Exp:   time.Now().Add(accessLife).Unix(),
	})
	refresh := a.sign(&claims{
		Typ:      "refresh",
		Grant:    grant,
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

func (a *authServer) failPage(w http.ResponseWriter, r *http.Request, status int, msg string, cause error) {
	if cause == nil {
		cause = errors.New(msg)
	}
	a.fail(r.Context(), cause)
	page(w, status, msg)
}

func (a *authServer) failDB(w http.ResponseWriter, r *http.Request, cause error) {
	a.fail(r.Context(), cause)
	writeJSON(w, http.StatusServiceUnavailable,
		map[string]string{"error": "server_error", "error_description": unavailable})
}

func (a *authServer) failDBPage(w http.ResponseWriter, r *http.Request, cause error) {
	a.failPage(w, r, http.StatusServiceUnavailable, unavailable, cause)
}

func (a *authServer) failOAuth(w http.ResponseWriter, r *http.Request, status int, code, desc string) {
	a.fail(r.Context(), errors.New(code+": "+desc))
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

func (a *authServer) fail(ctx context.Context, cause error) {
	a.log.ErrorContext(ctx, "error", "err", cause.Error())
}

func (a *authServer) failRedirect(w http.ResponseWriter, r *http.Request, redirect, state, code, desc string) {
	a.fail(r.Context(), errors.New(code+": "+desc))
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
