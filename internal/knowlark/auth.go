package knowlark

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
	"io"
	"math/big"
	"math/bits"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	sestypes "github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mcjohnalds/knowlark/internal/site"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const (
	accessTokenLifetime       = time.Hour
	authorizationCodeLifetime = time.Minute
	sessionLifetime           = 30 * 24 * time.Hour
	consentFormLifetime       = 10 * time.Minute

	accountPath = "/account"

	sessionCookieName = "__Host-knowlark-session"
	nonceCookieName   = "__Host-knowlark-nonce"

	clientDocMaxBytes = 64 << 10

	oneTimePasswordLifetime    = 10 * time.Minute
	maxOneTimePasswordAttempts = 5
	maxOneTimePasswordSends    = 5
	oneTimePasswordSendWindow  = time.Hour

	defaultMaxEmailSends = 100
	emailSendWindow      = time.Hour

	proofOfWorkLifetime   = 10 * time.Minute
	proofOfWorkBits       = 16
	signInRejectedMessage = "Something went wrong. Try again."
)

var (
	errInvalidGrant           = errors.New("invalid grant")
	errInvalidOneTimePassword = errors.New("invalid one-time password")
)

type ServerConfig struct {
	redditToken      string
	baseURL          string
	fromEmailAddress string
	maxEmailSends    int
	enableIndexing   bool
	signingKey       []byte
	fetch            *http.Client
	clock            clock
}

func LoadServerConfig(
	ctx context.Context, awsCfg aws.Config,
) (*ServerConfig, error) {
	cfg := &ServerConfig{
		baseURL:          strings.TrimSuffix(os.Getenv("BASE_URL"), "/"),
		fromEmailAddress: os.Getenv("FROM_EMAIL_ADDRESS"),
		maxEmailSends:    defaultMaxEmailSends,
		enableIndexing:   os.Getenv("ENABLE_INDEXING") == "true",
		fetch:            newSafeHTTPClient(),
		clock:            systemClock{},
	}
	secretId := os.Getenv("SIGNING_KEY_SECRET_ID")
	if cfg.baseURL == "" || cfg.fromEmailAddress == "" || secretId == "" {
		return nil, errors.New("BASE_URL, FROM_EMAIL_ADDRESS, and " +
			"SIGNING_KEY_SECRET_ID must be set")
	}
	key, err := fetchSigningKey(ctx, awsCfg, secretId)
	if err != nil {
		return nil, err
	}
	cfg.signingKey = key
	if id := os.Getenv("REDDIT_TOKEN_SECRET_ID"); id != "" {
		token, err := fetchSigningKey(ctx, awsCfg, id)
		if err != nil {
			return nil, fmt.Errorf("load Reddit token: %w", err)
		}
		cfg.redditToken = string(token)
	}
	return cfg, nil
}

func fetchSigningKey(
	ctx context.Context, awsCfg aws.Config, secretId string,
) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	out, err := secretsmanager.NewFromConfig(awsCfg).GetSecretValue(ctx,
		&secretsmanager.GetSecretValueInput{SecretId: aws.String(secretId)})
	if err != nil {
		return nil, fmt.Errorf("get signing key: %w", err)
	}
	if out.SecretString == nil || *out.SecretString == "" {
		return nil, errors.New("signing key is empty")
	}
	return []byte(*out.SecretString), nil
}

type authServer struct {
	cfg  *ServerConfig
	pool *pgxpool.Pool
	mail Mailer
}

func newAuthServer(
	cfg *ServerConfig, pool *pgxpool.Pool, mail Mailer,
) *authServer {
	return &authServer{cfg: cfg, pool: pool, mail: mail}
}

func (a *authServer) routes(mux *http.ServeMux) {
	mux.Handle(
		"/.well-known/oauth-protected-resource", a.resourceMetadataHandler(),
	)
	mux.Handle(
		"/.well-known/oauth-protected-resource/mcp", a.resourceMetadataHandler(),
	)
	mux.Handle(
		"/.well-known/oauth-authorization-server",
		withCorsMiddleware(a.withRequireMethodMiddleware(
			http.MethodGet, a.handleServerMetadata,
		)),
	)
	mux.Handle("/token", withCorsMiddleware(a.withRequireMethodMiddleware(
		http.MethodPost, a.handleToken,
	)))
	mux.HandleFunc("GET /authorize", a.handleAuthorize)
	mux.HandleFunc("POST /consent", a.handleConsent)
	mux.HandleFunc("GET /sign-in", a.handleSignIn)
	mux.HandleFunc("POST /sign-in", a.handleSendOneTimePassword)
	mux.HandleFunc("POST /sign-in/verify", a.handleVerifyOneTimePassword)
	mux.HandleFunc("GET /sign-out", a.handleSignOut)
	mux.HandleFunc("GET /account", a.handleAccount)
}

func (a *authServer) withRequireTokenMiddleware(
	next http.Handler,
) http.Handler {
	return sdkauth.RequireBearerToken(
		a.verifyToken,
		&sdkauth.RequireBearerTokenOptions{
			ResourceMetadataURL: a.url("/.well-known/oauth-protected-resource"),
		},
	)(next)
}

type credential struct {
	userId uuid.UUID
	kind   string
	expiry time.Time
}

type credentialKey struct{}

func getCredential(ctx context.Context) (credential, bool) {
	c, ok := ctx.Value(credentialKey{}).(credential)
	return c, ok
}

func (a *authServer) withAuthenticateMiddleware(
	next http.Handler,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, ok := a.readCredential(r)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		var test bool
		err := withDSQLTransaction(r.Context(), a.pool, func(
			ctx context.Context, tx pgx.Tx,
		) error {
			var err error
			test, err = readUserTest(ctx, tx, c.userId)
			return err
		})
		if errors.Is(err, pgx.ErrNoRows) {
			next.ServeHTTP(w, r)
			return
		}
		if err != nil {
			addLog(r.Context(), "error", err.Error())
			renderErrorPage(w, r, renderErrorPageOptions{
				baseURL: a.cfg.baseURL,
				status:  http.StatusServiceUnavailable,
				message: err.Error(),
			})
			return
		}
		addLog(r.Context(), "request_user_id", c.userId.String())
		addLog(r.Context(), "test", test)
		next.ServeHTTP(w, r.WithContext(
			context.WithValue(r.Context(), credentialKey{}, c),
		))
	})
}

func (a *authServer) readCredential(r *http.Request) (credential, bool) {
	header := r.Header.Get("Authorization")
	if token, ok := strings.CutPrefix(header, "Bearer "); ok {
		c, err := a.parseCredential(token, "access")
		if err != nil {
			return credential{}, false
		}
		return c, true
	}
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil {
		return credential{}, false
	}
	c, err := a.parseCredential(cookie.Value, "session")
	if err != nil {
		return credential{}, false
	}
	return c, true
}

func (a *authServer) parseCredential(
	token, kind string,
) (credential, error) {
	claims, err := a.parseClaims(token, kind)
	if err != nil {
		return credential{}, err
	}
	if kind == "access" && claims.Aud != a.resource() {
		return credential{}, fmt.Errorf("wrong audience %q", claims.Aud)
	}
	userId, err := uuid.Parse(claims.Sub)
	if err != nil {
		return credential{}, err
	}
	return credential{
		userId: userId, kind: kind, expiry: time.Unix(claims.Exp, 0),
	}, nil
}

func (a *authServer) verifyToken(
	ctx context.Context, _ string, _ *http.Request,
) (*sdkauth.TokenInfo, error) {
	c, ok := getCredential(ctx)
	if !ok || c.kind != "access" {
		return nil, fmt.Errorf("%w: no access token", sdkauth.ErrInvalidToken)
	}
	return &sdkauth.TokenInfo{
		Expiration: c.expiry,
		UserID:     c.userId.String(),
	}, nil
}

func (a *authServer) resourceMetadataHandler() http.Handler {
	return sdkauth.ProtectedResourceMetadataHandler(
		&oauthex.ProtectedResourceMetadata{
			Resource:               a.resource(),
			AuthorizationServers:   []string{a.cfg.baseURL},
			BearerMethodsSupported: []string{"header"},
			ResourceName:           "Knowlark",
		},
	)
}

func (a *authServer) withRequireMethodMiddleware(
	method string, next http.HandlerFunc,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			addLog(r.Context(), "error", "method not allowed")
			renderErrorPage(w, r, renderErrorPageOptions{
				baseURL: a.cfg.baseURL,
				status:  http.StatusMethodNotAllowed,
				message: "method not allowed",
			})
			return
		}
		next(w, r)
	})
}

func (a *authServer) handleServerMetadata(
	w http.ResponseWriter, _ *http.Request,
) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                   a.cfg.baseURL,
		"authorization_endpoint":   a.url("/authorize"),
		"token_endpoint":           a.url("/token"),
		"response_types_supported": []string{"code"},
		"grant_types_supported": []string{
			"authorization_code", "refresh_token",
		},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"code_challenge_methods_supported":      []string{"S256"},
		"client_id_metadata_document_supported": true,
	})
}

func (a *authServer) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	clientId := q.Get("client_id")
	client, err := a.fetchClientDoc(r.Context(), clientId)
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusBadRequest,
			message: err.Error(),
		})
		return
	}
	redirect := q.Get("redirect_uri")
	if !matchRedirectURI(client.RedirectURIs, redirect) {
		addLog(r.Context(), "error", "redirect_uri is not listed")
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusBadRequest,
			message: "redirect_uri is not listed",
		})
		return
	}

	state := q.Get("state")
	if q.Get("response_type") != "code" {
		a.failRedirect(w, r, failRedirectOptions{
			redirect:  redirect,
			state:     state,
			errorCode: "unsupported_response_type",
			desc:      "response_type must be code",
		})
		return
	}
	if q.Get("code_challenge") == "" ||
		q.Get("code_challenge_method") != "S256" {
		a.failRedirect(w, r, failRedirectOptions{
			redirect:  redirect,
			state:     state,
			errorCode: "invalid_request",
			desc:      "code_challenge_method must be S256",
		})
		return
	}
	res := q.Get("resource")
	if res != "" && strings.TrimSuffix(res, "/") != a.resource() {
		a.failRedirect(w, r, failRedirectOptions{
			redirect:  redirect,
			state:     state,
			errorCode: "invalid_target",
			desc:      "resource must be " + a.resource(),
		})
		return
	}

	session, ok := getCredential(r.Context())
	if !ok || session.kind != "session" {
		http.Redirect(w, r, "/sign-in?"+url.Values{
			"next": {"/authorize?" + r.URL.RawQuery},
		}.Encode(), http.StatusFound)
		return
	}
	user := session.userId
	allowed, err := isClientAuthorized(r.Context(), a.pool, user, clientId)
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusServiceUnavailable,
			message: err.Error(),
		})
		return
	}
	if !allowed {
		a.renderConsentPage(w, r, renderConsentPageOptions{
			user:     user,
			name:     client.ClientName,
			client:   clientId,
			redirect: redirect,
			next:     "/authorize?" + r.URL.RawQuery,
		})
		return
	}

	code, err := createAuthorizationCode(
		r.Context(), a.pool,
		createAuthorizationCodeOptions{
			UserId:    user,
			ClientId:  clientId,
			Redirect:  redirect,
			Challenge: q.Get("code_challenge"),
			ExpiresAt: a.cfg.clock.Now().Add(authorizationCodeLifetime),
		},
	)
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusServiceUnavailable,
			message: err.Error(),
		})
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

func (a *authServer) handleConsent(w http.ResponseWriter, r *http.Request) {
	session, ok := getCredential(r.Context())
	if !ok || session.kind != "session" {
		addLog(r.Context(), "error", "not signed in")
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusUnauthorized,
			message: "not signed in",
		})
		return
	}
	user := session.userId
	req, err := a.parseClaims(r.FormValue("request"), "consent")
	if err != nil || req.Sub != user.String() {
		addLog(r.Context(), "error", "bad consent request")
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusBadRequest,
			message: "bad consent request",
		})
		return
	}
	if r.FormValue("action") != "approve" {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	err = authorizeClient(r.Context(), a.pool, user, req.Client)
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusServiceUnavailable,
			message: err.Error(),
		})
		return
	}
	http.Redirect(w, r, req.Next, http.StatusSeeOther)
}

func (a *authServer) handleToken(w http.ResponseWriter, r *http.Request) {
	switch r.FormValue("grant_type") {
	case "authorization_code":
		a.exchangeAuthorizationCode(w, r)
	case "refresh_token":
		a.exchangeRefreshToken(w, r)
	default:
		a.failOAuth(w, r, failOAuthOptions{
			status:    http.StatusBadRequest,
			errorCode: "unsupported_grant_type",
			desc:      "grant_type must be authorization_code or refresh_token",
		})
	}
}

func (a *authServer) exchangeAuthorizationCode(
	w http.ResponseWriter, r *http.Request,
) {
	sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
	grant, err := redeemAuthorizationCode(r.Context(), a.pool,
		redeemAuthorizationCodeOptions{
			Hash:     hashAuthorizationCode(r.FormValue("code")),
			ClientId: r.FormValue("client_id"),
			Redirect: r.FormValue("redirect_uri"),
			Verifier: base64.RawURLEncoding.EncodeToString(sum[:]),
			Now:      a.cfg.clock.Now(),
		})
	if errors.Is(err, errInvalidGrant) {
		a.failInvalidGrant(w, r, "invalid authorization code")
		return
	}
	if err != nil {
		a.failUnavailable(w, r, err)
		return
	}
	a.issueTokens(r.Context(), w, issueTokensOptions{
		user:  grant.UserId,
		test:  grant.Test,
		grant: grant.GrantId,
	})
}

func (a *authServer) exchangeRefreshToken(
	w http.ResponseWriter, r *http.Request,
) {
	t, err := a.parseClaims(r.FormValue("refresh_token"), "refresh")
	var grantId uuid.UUID
	if err == nil {
		grantId, err = uuid.Parse(t.Grant)
	}
	if err != nil {
		a.failInvalidGrant(w, r, "invalid refresh token")
		return
	}
	grant, err := rotateRefreshGrant(r.Context(), a.pool,
		rotateRefreshGrantOptions{
			GrantId:  grantId,
			ClientId: r.FormValue("client_id"),
			Rotation: t.Rotation,
		})
	if errors.Is(err, errInvalidGrant) {
		a.failInvalidGrant(w, r, "invalid refresh token")
		return
	}
	if err != nil {
		a.failUnavailable(w, r, err)
		return
	}
	a.issueTokens(r.Context(), w, issueTokensOptions{
		user:     grant.UserId,
		test:     grant.Test,
		grant:    grantId,
		rotation: grant.Rotation,
	})
}

func (a *authServer) failInvalidGrant(
	w http.ResponseWriter, r *http.Request, desc string,
) {
	a.failOAuth(w, r, failOAuthOptions{
		status:    http.StatusBadRequest,
		errorCode: "invalid_grant",
		desc:      desc,
	})
}

func (a *authServer) failUnavailable(
	w http.ResponseWriter, r *http.Request, cause error,
) {
	a.failOAuth(w, r, failOAuthOptions{
		status:    http.StatusServiceUnavailable,
		errorCode: "server_error",
		desc:      "Something broke on our side. Try again in a minute.",
		cause:     cause,
	})
}

type issueTokensOptions struct {
	user     uuid.UUID
	test     bool
	grant    uuid.UUID
	rotation int
}

func (a *authServer) issueTokens(
	ctx context.Context, w http.ResponseWriter, opts issueTokensOptions,
) {
	addLog(ctx, "user_id", opts.user.String())
	addLog(ctx, "test", opts.test)
	access := a.signClaims(&claims{
		Typ: "access",
		Aud: a.resource(),
		Sub: opts.user.String(),
		Exp: a.cfg.clock.Now().Add(accessTokenLifetime).Unix(),
	})
	refresh := a.signClaims(&claims{
		Typ:      "refresh",
		Grant:    opts.grant.String(),
		Rotation: opts.rotation,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(accessTokenLifetime.Seconds()),
		"refresh_token": refresh,
	})
}

func (a *authServer) handleSignIn(w http.ResponseWriter, r *http.Request) {
	next := cleanNextPath(r.URL.Query().Get("next"))
	if session, ok := getCredential(r.Context()); ok &&
		session.kind == "session" {
		redirectAfterSignIn(w, r, next)
		return
	}
	a.renderEmailAddressPage(w, r, next)
}

func (a *authServer) handleSendOneTimePassword(
	w http.ResponseWriter, r *http.Request,
) {
	next := cleanNextPath(r.FormValue("next"))
	if err := a.checkProofOfWork(r); err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusBadRequest,
			message: signInRejectedMessage,
		})
		return
	}
	emailAddress := strings.ToLower(
		strings.TrimSpace(r.FormValue("email_address")))
	if err := checkEmailAddress(emailAddress); err != nil {
		a.renderEmailAddressPage(w, r, next)
		return
	}

	allowed, err := reserveOneTimePasswordSend(
		r.Context(), a.pool, emailAddress, a.cfg.clock.Now())
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusServiceUnavailable,
			message: err.Error(),
		})
		return
	}
	if !allowed {
		addLog(r.Context(), "error", "too many one-time password sends")
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusTooManyRequests,
			message: "too many one-time password sends",
		})
		return
	}

	allowed, err = reserveEmailSend(r.Context(), a.pool,
		reserveEmailSendOptions{
			EmailAddress: a.cfg.fromEmailAddress,
			MaxSends:     a.cfg.maxEmailSends,
			Now:          a.cfg.clock.Now(),
		})
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusServiceUnavailable,
			message: err.Error(),
		})
		return
	}
	if !allowed {
		addLog(r.Context(), "error", "sent too many emails")
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusTooManyRequests,
			message: "Not available right now. Try again later.",
		})
		return
	}

	password := generateOneTimePassword()
	err = saveOneTimePassword(r.Context(), a.pool,
		saveOneTimePasswordOptions{
			EmailAddress: emailAddress,
			Hash:         a.hashOneTimePassword(emailAddress, password),
			ExpiresAt:    a.cfg.clock.Now().Add(oneTimePasswordLifetime),
		})
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusServiceUnavailable,
			message: err.Error(),
		})
		return
	}
	err = a.mailOneTimePassword(r.Context(), emailAddress, password)
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusServiceUnavailable,
			message: err.Error(),
		})
		return
	}
	nonce := randomToken()
	http.SetCookie(w, &http.Cookie{
		Name: nonceCookieName, Value: nonce, Path: "/",
		MaxAge: int(oneTimePasswordLifetime.Seconds()),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	a.renderOneTimePasswordPage(w, r, renderOneTimePasswordPageOptions{
		emailAddress: emailAddress,
		next:         next,
		status:       http.StatusOK,
		request: a.signClaims(&claims{
			Typ:          "sign-in",
			Exp:          a.cfg.clock.Now().Add(oneTimePasswordLifetime).Unix(),
			Nonce:        nonce,
			Next:         next,
			EmailAddress: emailAddress,
		}),
	})
}

func (a *authServer) handleVerifyOneTimePassword(
	w http.ResponseWriter, r *http.Request,
) {
	req, err := a.parseClaims(r.FormValue("request"), "sign-in")
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusBadRequest,
			message: err.Error(),
		})
		return
	}
	if !sameNonce(r, req.Nonce) {
		addLog(r.Context(), "error", "wrong browser")
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusBadRequest,
			message: "wrong browser",
		})
		return
	}

	password := strings.TrimSpace(r.FormValue("one_time_password"))
	err = redeemOneTimePassword(r.Context(), a.pool,
		redeemOneTimePasswordOptions{
			EmailAddress: req.EmailAddress,
			Hash:         a.hashOneTimePassword(req.EmailAddress, password),
			MaxAttempts:  maxOneTimePasswordAttempts,
			Now:          a.cfg.clock.Now(),
		})
	if errors.Is(err, errInvalidOneTimePassword) {
		addLog(r.Context(), "error", err.Error())
		a.renderOneTimePasswordPage(w, r, renderOneTimePasswordPageOptions{
			emailAddress: req.EmailAddress,
			next:         req.Next,
			request:      r.FormValue("request"),
			status:       http.StatusBadRequest,
			message:      err.Error(),
		})
		return
	}
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusServiceUnavailable,
			message: err.Error(),
		})
		return
	}
	a.startSession(w, r, req.EmailAddress, req.Next)
}

func (a *authServer) handleSignOut(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/", http.StatusFound)
}

func (a *authServer) handleAccount(w http.ResponseWriter, r *http.Request) {
	session, ok := getCredential(r.Context())
	if !ok || session.kind != "session" {
		http.Redirect(w, r, "/sign-in?"+url.Values{
			"next": {accountPath},
		}.Encode(), http.StatusFound)
		return
	}
	emailAddress, err := readEmailAddress(r.Context(), a.pool, session.userId)
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusServiceUnavailable,
			message: err.Error(),
		})
		return
	}
	a.renderAccountPage(w, r, emailAddress)
}

func (a *authServer) startSession(
	w http.ResponseWriter, r *http.Request, emailAddress, next string,
) {
	user, err := ensureUser(r.Context(), a.pool, emailAddress)
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusServiceUnavailable,
			message: err.Error(),
		})
		return
	}
	addLog(r.Context(), "user_id", user.String())
	addLog(r.Context(), "test", isTestEmailAddress(emailAddress))

	http.SetCookie(w, &http.Cookie{
		Name: nonceCookieName, Value: "", Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName,
		Value: a.signClaims(&claims{
			Typ: "session",
			Sub: user.String(),
			Exp: a.cfg.clock.Now().Add(sessionLifetime).Unix(),
		}),
		Path: "/", MaxAge: int(sessionLifetime.Seconds()),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	redirectAfterSignIn(w, r, next)
}

func redirectAfterSignIn(w http.ResponseWriter, r *http.Request, next string) {
	if next == "" {
		next = accountPath
	}
	http.Redirect(w, r, next, http.StatusFound)
}

func (a *authServer) renderEmailAddressPage(
	w http.ResponseWriter, r *http.Request, next string,
) {
	page, err := site.RenderEmailAddress(
		site.Route{
			BaseURL: a.cfg.baseURL,
			Path:    "/sign-in",
			Robots:  "noindex",
		},
		site.EmailAddressPage{
			Next:        next,
			ProofOfWork: a.newProofOfWork(),
		},
	)
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusInternalServerError,
			message: err.Error(),
		})
		return
	}
	writePage(w, writePageOptions{
		status: http.StatusOK,
		page:   page,
	})
}

type renderOneTimePasswordPageOptions struct {
	emailAddress string
	next         string
	request      string
	status       int
	message      string
}

func (a *authServer) renderOneTimePasswordPage(
	w http.ResponseWriter, r *http.Request, opts renderOneTimePasswordPageOptions,
) {
	page, err := site.RenderOneTimePassword(
		site.Route{
			BaseURL: a.cfg.baseURL,
			Path:    "/sign-in",
			Robots:  "noindex",
		},
		site.OneTimePasswordPage{
			EmailAddress: opts.emailAddress,
			Next:         opts.next,
			Request:      opts.request,
			Message:      opts.message,
			ProofOfWork:  a.newProofOfWork(),
		},
	)
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusInternalServerError,
			message: err.Error(),
		})
		return
	}
	writePage(w, writePageOptions{
		status: opts.status,
		page:   page,
	})
}

func (a *authServer) renderAccountPage(
	w http.ResponseWriter, r *http.Request, emailAddress string,
) {
	page, err := site.RenderAccount(
		site.Route{
			BaseURL: a.cfg.baseURL,
			Path:    accountPath,
			Robots:  "noindex",
		},
		site.AccountPage{EmailAddress: emailAddress},
	)
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusInternalServerError,
			message: err.Error(),
		})
		return
	}
	writePage(w, writePageOptions{
		status: http.StatusOK,
		page:   page,
	})
}

type renderConsentPageOptions struct {
	user     uuid.UUID
	name     string
	client   string
	redirect string
	next     string
}

func (a *authServer) renderConsentPage(
	w http.ResponseWriter, r *http.Request, opts renderConsentPageOptions,
) {
	req := a.signClaims(&claims{
		Typ:    "consent",
		Exp:    a.cfg.clock.Now().Add(consentFormLifetime).Unix(),
		Sub:    opts.user.String(),
		Client: opts.client,
		Next:   opts.next,
	})
	page, err := site.RenderConsent(
		site.Route{
			BaseURL: a.cfg.baseURL,
			Path:    "/authorize",
			Robots:  "noindex",
		},
		site.ConsentPage{
			Client:   opts.name,
			ClientId: displayClientId(opts.client),
			Redirect: opts.redirect,
			Request:  req,
		},
	)
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusInternalServerError,
			message: err.Error(),
		})
		return
	}
	writePage(w, writePageOptions{
		status: http.StatusOK,
		page:   page,
	})
}

type failOAuthOptions struct {
	status    int
	errorCode string
	desc      string
	cause     error
}

func (a *authServer) failOAuth(
	w http.ResponseWriter, r *http.Request, opts failOAuthOptions,
) {
	cause := opts.cause
	if cause == nil {
		cause = errors.New(opts.errorCode + ": " + opts.desc)
	}
	addLog(r.Context(), "error", cause.Error())
	writeJSON(w, opts.status, map[string]string{
		"error": opts.errorCode, "error_description": opts.desc,
	})
}

type failRedirectOptions struct {
	redirect  string
	state     string
	errorCode string
	desc      string
}

func (a *authServer) failRedirect(
	w http.ResponseWriter, r *http.Request, opts failRedirectOptions,
) {
	addLog(r.Context(), "error", opts.errorCode+": "+opts.desc)
	to, err := url.Parse(opts.redirect)
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: a.cfg.baseURL,
			status:  http.StatusBadRequest,
			message: err.Error(),
		})
		return
	}
	v := to.Query()
	v.Set("error", opts.errorCode)
	v.Set("error_description", opts.desc)
	if opts.state != "" {
		v.Set("state", opts.state)
	}
	to.RawQuery = v.Encode()
	http.Redirect(w, r, to.String(), http.StatusFound)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

type clientDoc struct {
	ClientId     string   `json:"client_id"`
	ClientName   string   `json:"client_name"`
	RedirectURIs []string `json:"redirect_uris"`
}

func (a *authServer) fetchClientDoc(
	ctx context.Context, id string,
) (*clientDoc, error) {
	if err := checkClientId(id); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	if err != nil {
		return nil, fmt.Errorf("build client_id document request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	res, err := a.cfg.fetch.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch client_id document: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("client_id document: status %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, clientDocMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read client_id document: %w", err)
	}
	if len(body) > clientDocMaxBytes {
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
		if err := checkRedirectURI(u); err != nil {
			return nil, err
		}
	}
	if doc.ClientName == "" {
		doc.ClientName = "An unnamed MCP client"
	}
	return &doc, nil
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

func displayClientId(id string) string {
	u, err := url.Parse(id)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return id
	}
	u.RawQuery = ""
	u.ForceQuery = false
	return u.String()
}

func checkRedirectURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() {
		return fmt.Errorf("redirect_uri %q is not absolute", raw)
	}
	if strings.Contains(raw, "#") {
		return fmt.Errorf("redirect_uri %q must not have a fragment", raw)
	}
	if strings.EqualFold(u.Scheme, "http") && !isLoopback(u.Hostname()) {
		return fmt.Errorf("redirect_uri %q must use https", raw)
	}
	return nil
}

func isLoopback(host string) bool {
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}

func matchRedirectURI(registered []string, want string) bool {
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
		if w.Scheme == g.Scheme && w.Hostname() == g.Hostname() &&
			w.Path == g.Path {
			return true
		}
	}
	return false
}

func newSafeHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   blockPrivateAddress,
	}
	return &http.Client{
		Transport: &http.Transport{DialContext: dialer.DialContext},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("client_id document must not redirect")
		},
	}
}

func blockPrivateAddress(_, address string, _ syscall.RawConn) error {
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

func (a *authServer) mailOneTimePassword(
	ctx context.Context, to, password string,
) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	body := fmt.Sprintf("Your Knowlark one-time password is %s.\n\n"+
		"The password expires in %d minutes.\n\n"+
		"If you did not ask to sign in, ignore this message.\n",
		password, int(oneTimePasswordLifetime.Minutes()))
	_, err := a.mail.SendEmail(ctx, &sesv2.SendEmailInput{
		FromEmailAddress: aws.String(
			fmt.Sprintf("Knowlark <%s>", a.cfg.fromEmailAddress),
		),
		Destination: &sestypes.Destination{ToAddresses: []string{to}},
		Content: &sestypes.EmailContent{
			Simple: &sestypes.Message{
				Subject: &sestypes.Content{
					Data: aws.String("Your Knowlark one-time password"),
				},
				Body: &sestypes.Body{
					Text: &sestypes.Content{Data: aws.String(body)},
				},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("send the one-time password: %w", err)
	}
	return nil
}

func generateOneTimePassword() string {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%06d", n)
}

func (a *authServer) hashOneTimePassword(
	emailAddress, password string,
) string {
	return base64.RawURLEncoding.EncodeToString(
		a.computeMac("one-time-password:" + emailAddress + ":" + password))
}

func (a *authServer) newProofOfWork() site.ProofOfWork {
	nonce := randomToken()
	return site.ProofOfWork{
		Challenge: a.signClaims(&claims{
			Typ:   "challenge",
			Exp:   a.cfg.clock.Now().Add(proofOfWorkLifetime).Unix(),
			Nonce: nonce,
			Bits:  proofOfWorkBits,
		}),
		Nonce: nonce,
		Bits:  proofOfWorkBits,
	}
}

func (a *authServer) checkProofOfWork(r *http.Request) error {
	challenge := r.FormValue("challenge")
	c, err := a.parseClaims(challenge, "challenge")
	if err != nil {
		return fmt.Errorf("bad proof of work challenge: %w", err)
	}
	solution := r.FormValue("solution")
	if len(solution) > 32 {
		return errors.New("the proof of work solution is too long")
	}
	if !hashHasLeadingZeroBits(c.Nonce, solution, c.Bits) {
		return errors.New("the proof of work solution is wrong")
	}
	spent, err := spendChallenge(
		r.Context(), a.pool, c.Nonce, time.Unix(c.Exp, 0))
	if err != nil {
		return err
	}
	if spent {
		return errors.New("the proof of work challenge is spent")
	}
	return nil
}

func hashHasLeadingZeroBits(nonce, solution string, bits int) bool {
	sum := sha256.Sum256([]byte(nonce + solution))
	return countLeadingZeroBits(sum[:]) >= bits
}

func countLeadingZeroBits(sum []byte) int {
	count := 0
	for _, b := range sum {
		if b != 0 {
			return count + bits.LeadingZeros8(b)
		}
		count += 8
	}
	return count
}

func checkEmailAddress(address string) error {
	if len(address) > 254 {
		return errors.New("an email address is 254 characters or less")
	}
	parsed, err := mail.ParseAddress(address)
	if err != nil {
		return err
	}
	if parsed.Address != address {
		return errors.New("an email address carries no display name")
	}
	return nil
}

func hashAuthorizationCode(code string) string {
	sum := sha256.Sum256([]byte(code))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

type claims struct {
	Typ          string `json:"typ"`
	Exp          int64  `json:"exp,omitempty"`
	Aud          string `json:"aud,omitempty"`
	Sub          string `json:"sub,omitempty"`
	Client       string `json:"client,omitempty"`
	Nonce        string `json:"nonce,omitempty"`
	Next         string `json:"next,omitempty"`
	EmailAddress string `json:"email_address,omitempty"`
	Grant        string `json:"grant,omitempty"`
	Rotation     int    `json:"rotation,omitempty"`
	Bits         int    `json:"bits,omitempty"`
}

func (a *authServer) signClaims(c *claims) string {
	header := base64.RawURLEncoding.EncodeToString(
		[]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(marshalJSON(c)))
	body := header + "." + payload
	return body + "." + base64.RawURLEncoding.EncodeToString(a.computeMac(body))
}

func (a *authServer) parseClaims(token, typ string) (*claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed token")
	}
	want, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("malformed signature")
	}
	if !hmac.Equal(want, a.computeMac(parts[0]+"."+parts[1])) {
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
	if c.Exp != 0 && a.cfg.clock.Now().After(time.Unix(c.Exp, 0)) {
		return nil, errors.New("expired")
	}
	return &c, nil
}

func (a *authServer) computeMac(body string) []byte {
	h := hmac.New(sha256.New, a.cfg.signingKey)
	h.Write([]byte(body))
	return h.Sum(nil)
}

func sameNonce(r *http.Request, want string) bool {
	c, err := r.Cookie(nonceCookieName)
	return err == nil &&
		subtle.ConstantTimeCompare([]byte(c.Value), []byte(want)) == 1
}

func cleanNextPath(next string) string {
	if strings.Contains(next, `\`) {
		return ""
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" ||
		!strings.HasPrefix(u.Path, "/") {
		return ""
	}
	return u.String()
}

func randomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func (a *authServer) resource() string { return a.cfg.baseURL + "/mcp" }

func (a *authServer) url(path string) string { return a.cfg.baseURL + path }

func ensureUser(
	ctx context.Context, pool *pgxpool.Pool, emailAddress string,
) (uuid.UUID, error) {
	var userId uuid.UUID
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		var err error
		userId, err = queryExactlyOneRow[uuid.UUID](ctx, tx,
			"SELECT id FROM users WHERE email_address = @email_address",
			pgx.NamedArgs{"email_address": emailAddress})
		if err == nil {
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("select user by email address: %w", err)
		}
		userId = uuid.New()
		_, err = tx.Exec(ctx, `
			INSERT INTO users (id, email_address, created_at, test)
			VALUES (@id, @email_address, now(), @test)
		`, pgx.NamedArgs{
			"id":            userId,
			"email_address": emailAddress,
			"test":          isTestEmailAddress(emailAddress),
		})
		if err != nil {
			return fmt.Errorf("insert user: %w", err)
		}
		return nil
	})
	return userId, err
}

var testEmailDomains = []string{"adowen.com", "knowlark.com"}

func isTestEmailAddress(emailAddress string) bool {
	at := strings.LastIndex(emailAddress, "@")
	if at < 0 {
		return false
	}
	domain := strings.ToLower(emailAddress[at+1:])
	for _, testDomain := range testEmailDomains {
		if domain == testDomain ||
			strings.HasSuffix(domain, "."+testDomain) {
			return true
		}
	}
	return false
}

func readUserTest(
	ctx context.Context, tx pgx.Tx, userId uuid.UUID,
) (bool, error) {
	test, err := queryExactlyOneRow[bool](ctx, tx, `
		SELECT coalesce(test, false) FROM users WHERE id = @user_id
	`, pgx.NamedArgs{"user_id": userId})
	if err != nil {
		return false, fmt.Errorf("read the user test flag: %w", err)
	}
	return test, nil
}

func readEmailAddress(
	ctx context.Context, pool *pgxpool.Pool, userId uuid.UUID,
) (string, error) {
	var emailAddress string
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		var err error
		emailAddress, err = queryExactlyOneRow[string](ctx, tx,
			"SELECT email_address FROM users WHERE id = @user_id",
			pgx.NamedArgs{"user_id": userId})
		return err
	})
	return emailAddress, err
}

func spendChallenge(
	ctx context.Context, pool *pgxpool.Pool, nonce string,
	expiresAt time.Time,
) (bool, error) {
	var spent bool
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		spent = false
		_, err := queryExactlyOneRow[int](ctx, tx,
			"SELECT 1 FROM spent_challenges WHERE nonce = @nonce",
			pgx.NamedArgs{"nonce": nonce})
		if err == nil {
			spent = true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read the challenge: %w", err)
		}
		_, err = tx.Exec(ctx,
			"DELETE FROM spent_challenges WHERE expires_at <= now()")
		if err != nil {
			return fmt.Errorf("drop the stale challenges: %w", err)
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO spent_challenges (id, nonce, expires_at)
			VALUES (@id, @nonce, @expires_at)
			ON CONFLICT (nonce) DO NOTHING
		`, pgx.NamedArgs{
			"id":         uuid.New(),
			"nonce":      nonce,
			"expires_at": expiresAt,
		})
		if err != nil {
			return fmt.Errorf("spend the challenge: %w", err)
		}
		spent = tag.RowsAffected() == 0
		return nil
	})
	return spent, err
}

func reserveOneTimePasswordSend(
	ctx context.Context, pool *pgxpool.Pool, emailAddress string,
	now time.Time,
) (bool, error) {
	var allowed bool
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		allowed = false
		_, err := tx.Exec(ctx, `
			DELETE FROM one_time_password_sends
			WHERE email_address = @email_address AND expires_at <= @now
		`, pgx.NamedArgs{"email_address": emailAddress, "now": now})
		if err != nil {
			return fmt.Errorf("drop the stale send count: %w", err)
		}
		sends, err := queryExactlyOneRow[int](ctx, tx, `
			INSERT INTO one_time_password_sends (
				id, email_address, sends, expires_at
			)
			VALUES (@id, @email_address, 1, @expires_at)
			ON CONFLICT (email_address) DO UPDATE SET
				sends = one_time_password_sends.sends + 1
			RETURNING sends
		`, pgx.NamedArgs{
			"id":            uuid.New(),
			"email_address": emailAddress,
			"expires_at":    now.Add(oneTimePasswordSendWindow),
		})
		if err != nil {
			return fmt.Errorf("count the send: %w", err)
		}
		allowed = sends <= maxOneTimePasswordSends
		return nil
	})
	return allowed, err
}

type reserveEmailSendOptions struct {
	EmailAddress string
	MaxSends     int
	Now          time.Time
}

func reserveEmailSend(
	ctx context.Context, pool *pgxpool.Pool, opts reserveEmailSendOptions,
) (bool, error) {
	var allowed bool
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		allowed = false
		_, err := tx.Exec(ctx, `
			DELETE FROM email_sends
			WHERE email_address = @email_address AND expires_at <= @now
		`, pgx.NamedArgs{
			"email_address": opts.EmailAddress,
			"now":           opts.Now,
		})
		if err != nil {
			return fmt.Errorf("drop the stale send count: %w", err)
		}
		count, err := queryExactlyOneRow[int](ctx, tx, `
			INSERT INTO email_sends (id, email_address, count, expires_at)
			VALUES (@id, @email_address, 1, @expires_at)
			ON CONFLICT (email_address) DO UPDATE SET
				count = email_sends.count + 1
			RETURNING count
		`, pgx.NamedArgs{
			"id":            uuid.New(),
			"email_address": opts.EmailAddress,
			"expires_at":    opts.Now.Add(emailSendWindow),
		})
		if err != nil {
			return fmt.Errorf("count the email send: %w", err)
		}
		allowed = count <= opts.MaxSends
		return nil
	})
	return allowed, err
}

type saveOneTimePasswordOptions struct {
	EmailAddress string
	Hash         string
	ExpiresAt    time.Time
}

func saveOneTimePassword(
	ctx context.Context, pool *pgxpool.Pool, opts saveOneTimePasswordOptions,
) error {
	return executeDSQLWithRetry(ctx, pool, `
		INSERT INTO one_time_passwords (
			id, email_address, hash, attempts, expires_at
		)
		VALUES (@id, @email_address, @hash, 0, @expires_at)
		ON CONFLICT (email_address) DO UPDATE SET
			hash = EXCLUDED.hash,
			attempts = 0,
			expires_at = EXCLUDED.expires_at
	`, pgx.NamedArgs{
		"id":            uuid.New(),
		"email_address": opts.EmailAddress,
		"hash":          opts.Hash,
		"expires_at":    opts.ExpiresAt,
	})
}

type redeemOneTimePasswordOptions struct {
	EmailAddress string
	Hash         string
	MaxAttempts  int
	Now          time.Time
}

func redeemOneTimePassword(
	ctx context.Context, pool *pgxpool.Pool, opts redeemOneTimePasswordOptions,
) error {
	type oneTimePasswordRow struct {
		Hash      string
		Attempts  int
		ExpiresAt time.Time
	}

	var accepted bool
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		accepted = false
		otp, err := queryExactlyOneStruct[oneTimePasswordRow](ctx, tx, `
			UPDATE one_time_passwords
			SET attempts = attempts + 1
			WHERE email_address = @email_address
			RETURNING hash, attempts, expires_at
		`, pgx.NamedArgs{"email_address": opts.EmailAddress})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf(
				"count the one-time password attempt: %w", err)
		}

		live := opts.Now.Before(otp.ExpiresAt) &&
			otp.Attempts <= opts.MaxAttempts
		accepted = live && subtle.ConstantTimeCompare(
			[]byte(otp.Hash), []byte(opts.Hash)) == 1
		if !live || accepted || otp.Attempts >= opts.MaxAttempts {
			_, err = tx.Exec(ctx, `
				DELETE FROM one_time_passwords
				WHERE email_address = @email_address
			`, pgx.NamedArgs{"email_address": opts.EmailAddress})
			if err != nil {
				return fmt.Errorf(
					"delete the one-time password: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !accepted {
		return errInvalidOneTimePassword
	}
	return nil
}

type createAuthorizationCodeOptions struct {
	UserId    uuid.UUID
	ClientId  string
	Redirect  string
	Challenge string
	ExpiresAt time.Time
}

func createAuthorizationCode(
	ctx context.Context, pool *pgxpool.Pool,
	opts createAuthorizationCodeOptions,
) (string, error) {
	code := randomToken()
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO authorization_codes (
				id, code_hash, grant_id, user_id, client_id,
				redirect_uri, code_challenge, used, expires_at
			)
			VALUES (
				@id, @code_hash, @grant_id, @user_id, @client_id,
				@redirect_uri, @code_challenge, false, @expires_at
			)
		`, pgx.NamedArgs{
			"id":             uuid.New(),
			"code_hash":      hashAuthorizationCode(code),
			"grant_id":       uuid.New(),
			"user_id":        opts.UserId,
			"client_id":      opts.ClientId,
			"redirect_uri":   opts.Redirect,
			"code_challenge": opts.Challenge,
			"expires_at":     opts.ExpiresAt,
		})
		return err
	})
	if err != nil {
		return "", err
	}
	return code, nil
}

type redeemAuthorizationCodeOptions struct {
	Hash     string
	ClientId string
	Redirect string
	Verifier string
	Now      time.Time
}

type redeemAuthorizationCodeResult struct {
	Redeemed bool
	GrantId  uuid.UUID
	UserId   uuid.UUID
	Test     bool
}

func redeemAuthorizationCode(
	ctx context.Context, pool *pgxpool.Pool, opts redeemAuthorizationCodeOptions,
) (redeemAuthorizationCodeResult, error) {
	type authorizationCodeRow struct {
		GrantId uuid.UUID
		UserId  uuid.UUID
	}

	var out redeemAuthorizationCodeResult
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		out = redeemAuthorizationCodeResult{}
		code, err := queryExactlyOneStruct[authorizationCodeRow](ctx, tx, `
			UPDATE authorization_codes
			SET used = true
			WHERE code_hash = @code_hash
				AND used = false
				AND expires_at > @now
				AND client_id = @client_id
				AND redirect_uri = @redirect_uri
				AND code_challenge = @code_challenge
			RETURNING grant_id, user_id
		`, pgx.NamedArgs{
			"code_hash":      opts.Hash,
			"now":            opts.Now,
			"client_id":      opts.ClientId,
			"redirect_uri":   opts.Redirect,
			"code_challenge": opts.Verifier,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			_, err := tx.Exec(ctx, `
				DELETE FROM refresh_grants
				WHERE id = (
					SELECT grant_id
					FROM authorization_codes
					WHERE code_hash = @code_hash AND used = true
				)
			`, pgx.NamedArgs{"code_hash": opts.Hash})
			if err != nil {
				return fmt.Errorf("revoke the replayed grant: %w", err)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("mark the authorization code used: %w", err)
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO refresh_grants (id, user_id, client_id, rotation)
			VALUES (@id, @user_id, @client_id, 0)
		`, pgx.NamedArgs{
			"id":        code.GrantId,
			"user_id":   code.UserId,
			"client_id": opts.ClientId,
		})
		if err != nil {
			return fmt.Errorf("insert the refresh grant: %w", err)
		}
		test, err := readUserTest(ctx, tx, code.UserId)
		if err != nil {
			return err
		}
		out = redeemAuthorizationCodeResult{
			Redeemed: true,
			GrantId:  code.GrantId,
			UserId:   code.UserId,
			Test:     test,
		}
		return nil
	})
	if err != nil {
		return redeemAuthorizationCodeResult{}, err
	}
	if !out.Redeemed {
		return redeemAuthorizationCodeResult{}, errInvalidGrant
	}
	return out, nil
}

type rotateRefreshGrantResult struct {
	Rotated  bool
	UserId   uuid.UUID
	Test     bool
	Rotation int
}

type rotateRefreshGrantOptions struct {
	GrantId  uuid.UUID
	ClientId string
	Rotation int
}

func rotateRefreshGrant(
	ctx context.Context, pool *pgxpool.Pool, opts rotateRefreshGrantOptions,
) (rotateRefreshGrantResult, error) {
	type refreshGrantRow struct {
		UserId   uuid.UUID
		ClientId string
		Rotation int
	}

	var out rotateRefreshGrantResult
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		out = rotateRefreshGrantResult{}
		row, err := queryExactlyOneStruct[refreshGrantRow](ctx, tx, `
			UPDATE refresh_grants
			SET rotation = rotation + 1
			WHERE id = @id AND rotation = @rotation
			RETURNING user_id, client_id, rotation
		`, pgx.NamedArgs{
			"id":       opts.GrantId,
			"rotation": opts.Rotation,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("rotate the refresh grant: %w", err)
		}
		if err == nil && (opts.ClientId == "" || opts.ClientId == row.ClientId) {
			test, err := readUserTest(ctx, tx, row.UserId)
			if err != nil {
				return err
			}
			out = rotateRefreshGrantResult{
				Rotated:  true,
				UserId:   row.UserId,
				Test:     test,
				Rotation: row.Rotation,
			}
			return nil
		}
		_, err = tx.Exec(ctx,
			"DELETE FROM refresh_grants WHERE id = @id",
			pgx.NamedArgs{"id": opts.GrantId})
		if err != nil {
			return fmt.Errorf("revoke the refresh grant: %w", err)
		}
		return nil
	})
	if err != nil {
		return rotateRefreshGrantResult{}, err
	}
	if !out.Rotated {
		return rotateRefreshGrantResult{}, errInvalidGrant
	}
	return out, nil
}

func authorizeClient(
	ctx context.Context, pool *pgxpool.Pool, userId uuid.UUID, clientId string,
) error {
	return withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO authorized_clients (id, user_id, client_id)
			VALUES (@id, @user_id, @client_id)
			ON CONFLICT (user_id, client_id) DO NOTHING
		`, pgx.NamedArgs{
			"id":        uuid.New(),
			"user_id":   userId,
			"client_id": clientId,
		})
		return err
	})
}

func isClientAuthorized(
	ctx context.Context, pool *pgxpool.Pool, userId uuid.UUID, clientId string,
) (bool, error) {
	var authorized bool
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		authorized = false
		_, err := queryExactlyOneRow[int](ctx, tx, `
			SELECT 1
			FROM authorized_clients
			WHERE user_id = @user_id AND client_id = @client_id
		`, pgx.NamedArgs{
			"user_id":   userId,
			"client_id": clientId,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		authorized = true
		return nil
	})
	return authorized, err
}
