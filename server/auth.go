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
	"math/big"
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
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const (
	accessTokenLifetime       = time.Hour
	authorizationCodeLifetime = time.Minute
	sessionLifetime           = 30 * 24 * time.Hour
	consentFormLifetime       = 10 * time.Minute

	sessionCookieName = "__Host-cram-session"
	nonceCookieName   = "__Host-cram-nonce"

	signingKeyTimeout = 3 * time.Second

	clientDocTimeout  = 3 * time.Second
	clientDocMaxBytes = 64 << 10

	sendEmailTimeout = 5 * time.Second

	oneTimePasswordLifetime    = 10 * time.Minute
	maxOneTimePasswordAttempts = 5

	unavailableMessage = "Cram is unavailable. Try again."
)

var (
	errInvalidGrant           = errors.New("invalid grant")
	errInvalidOneTimePassword = errors.New("invalid one-time password")
)

type authServer struct {
	cfg  *serverConfig
	pool *pgxpool.Pool
	mail mailer
	log  *slog.Logger
}

func newAuthServer(
	cfg *serverConfig, pool *pgxpool.Pool, mail mailer, log *slog.Logger,
) *authServer {
	return &authServer{cfg: cfg, pool: pool, mail: mail, log: log}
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
		cors(http.HandlerFunc(a.handleServerMetadata)),
	)
	mux.Handle("/token", cors(http.HandlerFunc(a.handleToken)))
	mux.HandleFunc("GET /authorize", a.handleAuthorize)
	mux.HandleFunc("POST /consent", a.handleConsent)
	mux.HandleFunc("GET /login", a.handleLogin)
	mux.HandleFunc("POST /login", a.handleSendOneTimePassword)
	mux.HandleFunc("POST /login/verify", a.handleVerifyOneTimePassword)
	mux.HandleFunc("GET /logout", a.handleLogout)
}

func (a *authServer) requireToken(next http.Handler) http.Handler {
	verified := sdkauth.RequireBearerToken(
		a.verifyToken,
		&sdkauth.RequireBearerTokenOptions{
			ResourceMetadataURL: a.url("/.well-known/oauth-protected-resource"),
		},
	)(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fields := strings.Fields(r.Header.Get("Authorization"))
		if len(fields) != 2 || !strings.EqualFold(fields[0], "bearer") {
			a.logError(r.Context(), errors.New("no bearer token"))
			w.Header().Set(
				"WWW-Authenticate",
				fmt.Sprintf(
					"Bearer resource_metadata=%q",
					a.url("/.well-known/oauth-protected-resource"),
				),
			)
			http.Error(w, "no bearer token", http.StatusUnauthorized)
			return
		}
		verified.ServeHTTP(w, r)
	})
}

func (a *authServer) verifyToken(
	ctx context.Context, token string, _ *http.Request,
) (*sdkauth.TokenInfo, error) {
	c, err := a.parseClaims(token, "access")
	if err == nil && c.Aud != a.resource() {
		err = fmt.Errorf("wrong audience %q", c.Aud)
	}
	if err != nil {
		a.logError(ctx, err)
		return nil, fmt.Errorf("%w: %v", sdkauth.ErrInvalidToken, err)
	}
	return &sdkauth.TokenInfo{
		Expiration: time.Unix(c.Exp, 0),
		UserID:     c.Sub,
	}, nil
}

func (a *authServer) resourceMetadataHandler() http.Handler {
	return sdkauth.ProtectedResourceMetadataHandler(
		&oauthex.ProtectedResourceMetadata{
			Resource:               a.resource(),
			AuthorizationServers:   []string{a.cfg.baseURL},
			BearerMethodsSupported: []string{"header"},
			ResourceName:           "Cram MCP",
		},
	)
}

func (a *authServer) handleServerMetadata(
	w http.ResponseWriter, r *http.Request,
) {
	if r.Method != http.MethodGet {
		a.failPage(
			w, r, http.StatusMethodNotAllowed, "Method not allowed.", nil,
		)
		return
	}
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
		a.failPage(w, r, http.StatusBadRequest,
			"Cannot read the client metadata document.", err)
		return
	}
	redirect := q.Get("redirect_uri")
	if !matchRedirectURI(client.RedirectURIs, redirect) {
		a.failPage(
			w, r, http.StatusBadRequest, "Unlisted redirect_uri.",
			fmt.Errorf(
				"redirect_uri %q is not listed for %s", redirect, clientId,
			),
		)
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

	user, ok := a.sessionUserId(r)
	if !ok {
		http.Redirect(w, r, "/login?"+url.Values{
			"next": {"/authorize?" + r.URL.RawQuery},
		}.Encode(), http.StatusFound)
		return
	}
	allowed, err := isClientAuthorized(r.Context(), a.pool, user, clientId)
	if err != nil {
		a.failPage(w, r, http.StatusServiceUnavailable, unavailableMessage, err)
		return
	}
	if !allowed {
		a.renderConsentPage(w, r, renderConsentPageOptions{
			user:     user,
			name:     client.ClientName,
			client:   clientId,
			redirect: redirect,
			returnTo: "/authorize?" + r.URL.RawQuery,
		})
		return
	}

	code, err := a.issueAuthorizationCode(
		r.Context(),
		issueAuthorizationCodeOptions{
			user:      user,
			client:    clientId,
			redirect:  redirect,
			challenge: q.Get("code_challenge"),
		},
	)
	if err != nil {
		a.failPage(w, r, http.StatusServiceUnavailable, unavailableMessage, err)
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

type issueAuthorizationCodeOptions struct {
	user      uuid.UUID
	client    string
	redirect  string
	challenge string
}

func (a *authServer) issueAuthorizationCode(
	ctx context.Context, in issueAuthorizationCodeOptions,
) (string, error) {
	code := randomToken()
	err := createAuthorizationCode(ctx, a.pool,
		createAuthorizationCodeOptions{
			Hash:      hashAuthorizationCode(code),
			UserId:    in.user,
			ClientId:  in.client,
			Redirect:  in.redirect,
			Challenge: in.challenge,
			ExpiresAt: time.Now().Add(authorizationCodeLifetime),
		})
	if err != nil {
		return "", err
	}
	return code, nil
}

func (a *authServer) handleConsent(w http.ResponseWriter, r *http.Request) {
	user, ok := a.sessionUserId(r)
	if !ok {
		a.failPage(w, r, http.StatusUnauthorized,
			"You are signed out. Start again.", nil)
		return
	}
	req, err := a.parseClaims(r.FormValue("request"), "consent")
	if err != nil || req.Sub != user.String() {
		a.failPage(
			w, r, http.StatusBadRequest, "Form expired. Start again.", nil,
		)
		return
	}
	if r.FormValue("action") != "approve" {
		renderMessagePage(w, http.StatusOK, "Denied. Close this page.")
		return
	}
	err = authorizeClient(r.Context(), a.pool, user, req.Client)
	if err != nil {
		a.failPage(w, r, http.StatusServiceUnavailable, unavailableMessage, err)
		return
	}
	http.Redirect(w, r, req.Return, http.StatusFound)
}

func (a *authServer) handleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		a.failPage(
			w, r, http.StatusMethodNotAllowed, "Method not allowed.", nil,
		)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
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
	hash := hashAuthorizationCode(r.FormValue("code"))
	sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
	grant, err := redeemAuthorizationCode(r.Context(), a.pool,
		redeemAuthorizationCodeOptions{
			Hash:     hash,
			ClientId: r.FormValue("client_id"),
			Redirect: r.FormValue("redirect_uri"),
			Verifier: base64.RawURLEncoding.EncodeToString(sum[:]),
		})
	if errors.Is(err, errInvalidGrant) {
		err := revokeGrantForCode(r.Context(), a.pool, hash)
		if err != nil {
			a.failOAuth(w, r, failOAuthOptions{
				status:    http.StatusServiceUnavailable,
				errorCode: "server_error",
				desc:      unavailableMessage,
				cause:     err,
			})
			return
		}
		a.failOAuth(w, r, failOAuthOptions{
			status:    http.StatusBadRequest,
			errorCode: "invalid_grant",
			desc:      "invalid authorization code",
		})
		return
	}
	if err != nil {
		a.failOAuth(w, r, failOAuthOptions{
			status:    http.StatusServiceUnavailable,
			errorCode: "server_error",
			desc:      unavailableMessage,
			cause:     err,
		})
		return
	}
	a.issueTokens(w, grant.UserId, grant.GrantId, 0)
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
		a.failOAuth(w, r, failOAuthOptions{
			status:    http.StatusBadRequest,
			errorCode: "invalid_grant",
			desc:      "invalid refresh token",
		})
		return
	}
	grant, err := rotateRefreshGrant(r.Context(), a.pool,
		grantId, r.FormValue("client_id"), t.Rotation)
	if errors.Is(err, errInvalidGrant) {
		err := revokeGrant(r.Context(), a.pool, grantId)
		if err != nil {
			a.failOAuth(w, r, failOAuthOptions{
				status:    http.StatusServiceUnavailable,
				errorCode: "server_error",
				desc:      unavailableMessage,
				cause:     err,
			})
			return
		}
		a.failOAuth(w, r, failOAuthOptions{
			status:    http.StatusBadRequest,
			errorCode: "invalid_grant",
			desc:      "invalid refresh token",
		})
		return
	}
	if err != nil {
		a.failOAuth(w, r, failOAuthOptions{
			status:    http.StatusServiceUnavailable,
			errorCode: "server_error",
			desc:      unavailableMessage,
			cause:     err,
		})
		return
	}
	a.issueTokens(w, grant.UserId, grant.Id, grant.Rotation)
}

func (a *authServer) issueTokens(
	w http.ResponseWriter, user, grant uuid.UUID, rotation int,
) {
	access := a.signClaims(&claims{
		Typ: "access",
		Aud: a.resource(),
		Sub: user.String(),
		Exp: time.Now().Add(accessTokenLifetime).Unix(),
	})
	refresh := a.signClaims(&claims{
		Typ:      "refresh",
		Grant:    grant.String(),
		Rotation: rotation,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(accessTokenLifetime.Seconds()),
		"refresh_token": refresh,
	})
}

func (a *authServer) handleLogin(w http.ResponseWriter, r *http.Request) {
	a.renderEmailAddressPage(w, r, safeNextPath(r.URL.Query().Get("next")))
}

func (a *authServer) handleSendOneTimePassword(
	w http.ResponseWriter, r *http.Request,
) {
	next := safeNextPath(r.FormValue("next"))
	emailAddress := strings.ToLower(
		strings.TrimSpace(r.FormValue("email_address")))
	if err := checkEmailAddress(emailAddress); err != nil {
		a.renderEmailAddressPage(w, r, next)
		return
	}

	password := generateOneTimePassword()
	err := saveOneTimePassword(r.Context(), a.pool,
		saveOneTimePasswordOptions{
			EmailAddress: emailAddress,
			Hash:         a.hashOneTimePassword(emailAddress, password),
			ExpiresAt:    time.Now().Add(oneTimePasswordLifetime),
		})
	if err != nil {
		a.failPage(w, r, http.StatusServiceUnavailable, unavailableMessage, err)
		return
	}
	err = a.mailOneTimePassword(r.Context(), emailAddress, password)
	if err != nil {
		a.failPage(w, r, http.StatusServiceUnavailable, unavailableMessage, err)
		return
	}
	a.renderOneTimePasswordPage(w, r, renderOneTimePasswordPageOptions{
		emailAddress: emailAddress,
		next:         next,
	})
}

func (a *authServer) handleVerifyOneTimePassword(
	w http.ResponseWriter, r *http.Request,
) {
	req, err := a.parseClaims(r.FormValue("request"), "login")
	if err != nil {
		a.failPage(
			w, r, http.StatusBadRequest, "Sign in expired. Start again.", err,
		)
		return
	}
	if !sameNonce(r, req.Nonce) {
		a.failPage(w, r, http.StatusBadRequest,
			"Sign in did not start in this browser. Start again.", nil)
		return
	}

	password := strings.TrimSpace(r.FormValue("one_time_password"))
	err = redeemOneTimePassword(r.Context(), a.pool,
		redeemOneTimePasswordOptions{
			EmailAddress: req.EmailAddress,
			Hash:         a.hashOneTimePassword(req.EmailAddress, password),
			MaxAttempts:  maxOneTimePasswordAttempts,
			Now:          time.Now(),
		})
	if errors.Is(err, errInvalidOneTimePassword) {
		a.failPage(w, r, http.StatusBadRequest,
			"That one-time password is wrong or too old. Start again.", err)
		return
	}
	if err != nil {
		a.failPage(w, r, http.StatusServiceUnavailable, unavailableMessage, err)
		return
	}
	a.startSession(w, r, req.EmailAddress, req.Return)
}

func (a *authServer) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/", http.StatusFound)
}

func (a *authServer) startSession(
	w http.ResponseWriter, r *http.Request, emailAddress, next string,
) {
	user, err := ensureUser(r.Context(), a.pool, emailAddress)
	if err != nil {
		a.failPage(w, r, http.StatusServiceUnavailable, unavailableMessage, err)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name: nonceCookieName, Value: "", Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName,
		Value: a.signClaims(&claims{
			Typ: "session",
			Sub: user.String(),
			Exp: time.Now().Add(sessionLifetime).Unix(),
		}),
		Path: "/", MaxAge: int(sessionLifetime.Seconds()),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, safeNextPath(next), http.StatusFound)
}

func (a *authServer) sessionUserId(r *http.Request) (uuid.UUID, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return uuid.Nil, false
	}
	s, err := a.parseClaims(c.Value, "session")
	if err != nil {
		return uuid.Nil, false
	}
	user, err := uuid.Parse(s.Sub)
	if err != nil {
		return uuid.Nil, false
	}
	return user, true
}

const pageStyle = `
	body {
	  font:
		16px/1.5 system-ui,
		sans-serif;
	  margin: 0 auto;
	  max-width: 32rem;
	  padding: 3rem 1rem;
	}
	dt {
	  font-weight: 600;
	  margin-top: 1rem;
	}
	dd {
	  margin: 0;
	  overflow-wrap: anywhere;
	}
	button {
	  font: inherit;
	  padding: 0.5rem 1.25rem;
	  margin-right: 0.5rem;
	}
	input {
	  font: inherit;
	  padding: 0.5rem;
	  width: 100%;
	  box-sizing: border-box;
	  margin-bottom: 1rem;
	}
`

var emailAddressTmpl = template.Must(template.New("address").Parse(`
	<!doctype html>
	<html lang="en">
	  <head>
		<meta charset="utf-8" />
		<meta name="viewport" content="width=device-width, initial-scale=1" />
		<title>Sign in to Cram MCP</title>
		<style>` + pageStyle + `</style>
	  </head>
	  <body>
		<h1>Sign in to Cram MCP</h1>
		<p>
		  Enter your email address. Cram emails you a six digit one-time
		  password.
		</p>
		<form method="post" action="/login">
		  <input type="hidden" name="next" value="{{.Next}}" />
		  <label for="email_address">Email address</label>
		  <input
			id="email_address"
			type="email"
			name="email_address"
			autocomplete="email"
			autofocus
			required
		  />
		  <button>Send the one-time password</button>
		</form>
	  </body>
	</html>
`))

func (a *authServer) renderEmailAddressPage(
	w http.ResponseWriter, r *http.Request, next string,
) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	data := struct{ Next string }{next}
	if err := emailAddressTmpl.Execute(w, data); err != nil {
		a.logError(r.Context(), err)
	}
}

var oneTimePasswordTmpl = template.Must(template.New("password").Parse(`
	<!doctype html>
	<html lang="en">
	  <head>
		<meta charset="utf-8" />
		<meta name="viewport" content="width=device-width, initial-scale=1" />
		<title>Enter your one-time password</title>
		<style>` + pageStyle + `    </style>
	  </head>
	  <body>
		<h1>Enter your one-time password</h1>
		<p>
		  Cram emailed a six digit one-time password to
		  <strong>{{.EmailAddress}}</strong>.
		</p>
		<form method="post" action="/login/verify">
		  <input type="hidden" name="request" value="{{.Request}}" />
		  <label for="one_time_password">One-time password</label>
		  <input
			id="one_time_password"
			type="text"
			name="one_time_password"
			inputmode="numeric"
			autocomplete="one-time-code"
			autofocus
			required
		  />
		  <button>Sign in</button>
		</form>
		<form method="post" action="/login">
		  <input type="hidden" name="next" value="{{.Next}}" />
		  <input type="hidden" name="email_address" value="{{.EmailAddress}}" />
		  <button>Send another one-time password</button>
		</form>
	  </body>
	</html>
`))

type renderOneTimePasswordPageOptions struct {
	emailAddress string
	next         string
}

func (a *authServer) renderOneTimePasswordPage(
	w http.ResponseWriter, r *http.Request, in renderOneTimePasswordPageOptions,
) {
	nonce := randomToken()
	http.SetCookie(w, &http.Cookie{
		Name: nonceCookieName, Value: nonce, Path: "/",
		MaxAge: int(oneTimePasswordLifetime.Seconds()),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	request := a.signClaims(&claims{
		Typ:          "login",
		Exp:          time.Now().Add(oneTimePasswordLifetime).Unix(),
		Nonce:        nonce,
		Return:       in.next,
		EmailAddress: in.emailAddress,
	})

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	data := struct{ EmailAddress, Next, Request string }{
		in.emailAddress, in.next, request,
	}
	if err := oneTimePasswordTmpl.Execute(w, data); err != nil {
		a.logError(r.Context(), err)
	}
}

var consentTmpl = template.Must(template.New("consent").Parse(`
	<!doctype html>
	<html lang="en">
	  <head>
		<meta charset="utf-8" />
		<meta name="viewport" content="width=device-width, initial-scale=1" />
		<title>Authorize {{.Client}}</title>
		<style>` + pageStyle + `    </style>
	  </head>
	  <body>
		<h1>Authorize {{.Client}}</h1>
		<p><strong>{{.Client}}</strong> wants to use Cram MCP as you.</p>
		<dl>
		  <dt>It will be able to</dt>
		  <dd>
			Read, add, change, and delete your topics, and record your quiz
			attempts.
		  </dd>
		  <dt>It will not be able to</dt>
		  <dd>See your email address, or reach anything else in your account.</dd>
		  <dt>It identifies itself as</dt>
		  <dd><code>{{.ClientId}}</code></dd>
		  <dt>After you approve, you go to</dt>
		  <dd><code>{{.Redirect}}</code></dd>
		</dl>
		<p>Approve this only if you just asked {{.Client}} to connect to Cram.</p>
		<form method="post" action="/consent">
		  <input type="hidden" name="request" value="{{.Request}}" />
		  <button name="action" value="approve">Approve</button>
		  <button name="action" value="deny">Deny</button>
		</form>
	  </body>
	</html>
`))

type renderConsentPageOptions struct {
	user     uuid.UUID
	name     string
	client   string
	redirect string
	returnTo string
}

func (a *authServer) renderConsentPage(
	w http.ResponseWriter, r *http.Request, in renderConsentPageOptions,
) {
	req := a.signClaims(&claims{
		Typ:    "consent",
		Exp:    time.Now().Add(consentFormLifetime).Unix(),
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
		a.logError(r.Context(), err)
	}
}

const messagePage = `
	<!doctype html>
	<html lang="en">
	  <head>
		<meta charset="utf-8" />
		<meta name="viewport" content="width=device-width, initial-scale=1" />
		<title>Cram MCP</title>
	  </head>
	  <body
		style="
		  font:
			16px/1.5 system-ui,
			sans-serif;
		  margin: 0 auto;
		  max-width: 32rem;
		  padding: 3rem 1rem;
		"
	  >
		<p>%s</p>
	  </body>
	</html>
`

func renderMessagePage(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	fmt.Fprintf(w, messagePage, template.HTMLEscapeString(msg))
}

func (a *authServer) failPage(
	w http.ResponseWriter, r *http.Request, status int, msg string, cause error,
) {
	if cause == nil {
		cause = errors.New(msg)
	}
	a.logError(r.Context(), cause)
	renderMessagePage(w, status, msg)
}

type failOAuthOptions struct {
	status    int
	errorCode string
	desc      string
	cause     error
}

func (a *authServer) failOAuth(
	w http.ResponseWriter, r *http.Request, in failOAuthOptions,
) {
	cause := in.cause
	if cause == nil {
		cause = errors.New(in.errorCode + ": " + in.desc)
	}
	a.logError(r.Context(), cause)
	writeJSON(w, in.status, map[string]string{
		"error": in.errorCode, "error_description": in.desc,
	})
}

type failRedirectOptions struct {
	redirect  string
	state     string
	errorCode string
	desc      string
}

func (a *authServer) failRedirect(
	w http.ResponseWriter, r *http.Request, in failRedirectOptions,
) {
	a.logError(r.Context(), errors.New(in.errorCode+": "+in.desc))
	to, err := url.Parse(in.redirect)
	if err != nil {
		renderMessagePage(w, http.StatusBadRequest, in.desc)
		return
	}
	v := to.Query()
	v.Set("error", in.errorCode)
	v.Set("error_description", in.desc)
	if in.state != "" {
		v.Set("state", in.state)
	}
	to.RawQuery = v.Encode()
	http.Redirect(w, r, to.String(), http.StatusFound)
}

func (a *authServer) logError(ctx context.Context, cause error) {
	a.log.ErrorContext(ctx, "error", "err", cause.Error())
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

	ctx, cancel := context.WithTimeout(ctx, clientDocTimeout)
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

func checkRedirectURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() {
		return fmt.Errorf("redirect_uri %q is not absolute", raw)
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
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

type mailer interface {
	SendEmail(
		ctx context.Context,
		in *sesv2.SendEmailInput,
		opts ...func(*sesv2.Options),
	) (*sesv2.SendEmailOutput, error)
}

func (a *authServer) mailOneTimePassword(
	ctx context.Context, to, password string,
) error {
	ctx, cancel := context.WithTimeout(ctx, sendEmailTimeout)
	defer cancel()

	body := fmt.Sprintf("Your Cram one-time password is %s.\n\n"+
		"The password expires in %d minutes.\n\n"+
		"If you did not ask to sign in, ignore this message.\n",
		password, int(oneTimePasswordLifetime.Minutes()))
	_, err := a.mail.SendEmail(ctx, &sesv2.SendEmailInput{
		FromEmailAddress: aws.String(a.cfg.fromAddress),
		Destination:      &sestypes.Destination{ToAddresses: []string{to}},
		Content: &sestypes.EmailContent{
			Simple: &sestypes.Message{
				Subject: &sestypes.Content{
					Data: aws.String("Your Cram one-time password"),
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

func checkEmailAddress(address string) error {
	if address == "" || len(address) > 254 {
		return errors.New("an email address is 1 to 254 characters")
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
	Return       string `json:"return,omitempty"`
	EmailAddress string `json:"email_address,omitempty"`
	Grant        string `json:"grant,omitempty"`
	Rotation     int    `json:"rotation,omitempty"`
}

func (a *authServer) signClaims(c *claims) string {
	header := base64.RawURLEncoding.EncodeToString(
		[]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(marshal(c)))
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
	if c.Exp != 0 && time.Now().After(time.Unix(c.Exp, 0)) {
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

func safeNextPath(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		return "/"
	}
	return next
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

type serverConfig struct {
	baseURL     string
	fromAddress string
	signingKey  []byte
	fetch       *http.Client
}

func loadServerConfig(
	ctx context.Context, awsCfg aws.Config,
) (*serverConfig, error) {
	cfg := &serverConfig{
		baseURL:     strings.TrimSuffix(os.Getenv("BASE_URL"), "/"),
		fromAddress: os.Getenv("EMAIL_FROM_ADDRESS"),
		fetch:       newSafeHTTPClient(),
	}
	secretId := os.Getenv("SIGNING_KEY_SECRET_ID")
	if cfg.baseURL == "" || cfg.fromAddress == "" || secretId == "" {
		return nil, errors.New("BASE_URL, EMAIL_FROM_ADDRESS, and " +
			"SIGNING_KEY_SECRET_ID must be set")
	}
	key, err := fetchSigningKey(ctx, awsCfg, secretId)
	if err != nil {
		return nil, err
	}
	cfg.signingKey = key
	return cfg, nil
}

func fetchSigningKey(
	ctx context.Context, awsCfg aws.Config, secretId string,
) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, signingKeyTimeout)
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
			INSERT INTO users (id, email_address, created_at)
			VALUES (@id, @email_address, now())
		`, pgx.NamedArgs{
			"id":            userId,
			"email_address": emailAddress,
		})
		if err != nil {
			return fmt.Errorf("insert user: %w", err)
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	return userId, nil
}

type saveOneTimePasswordOptions struct {
	EmailAddress string
	Hash         string
	ExpiresAt    time.Time
}

func saveOneTimePassword(
	ctx context.Context, pool *pgxpool.Pool, in saveOneTimePasswordOptions,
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
		"email_address": in.EmailAddress,
		"hash":          in.Hash,
		"expires_at":    in.ExpiresAt,
	})
}

type redeemOneTimePasswordOptions struct {
	EmailAddress string
	Hash         string
	MaxAttempts  int
	Now          time.Time
}

func redeemOneTimePassword(
	ctx context.Context, pool *pgxpool.Pool, in redeemOneTimePasswordOptions,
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
		`, pgx.NamedArgs{"email_address": in.EmailAddress})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("count the one-time password attempt: %w", err)
		}

		live := in.Now.Before(otp.ExpiresAt) &&
			otp.Attempts <= in.MaxAttempts
		accepted = live && subtle.ConstantTimeCompare(
			[]byte(otp.Hash), []byte(in.Hash)) == 1
		if !live || accepted || otp.Attempts >= in.MaxAttempts {
			_, err = tx.Exec(ctx, `
				DELETE FROM one_time_passwords
				WHERE email_address = @email_address
			`, pgx.NamedArgs{"email_address": in.EmailAddress})
			if err != nil {
				return fmt.Errorf("delete the one-time password: %w", err)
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
	Hash      string
	UserId    uuid.UUID
	ClientId  string
	Redirect  string
	Challenge string
	ExpiresAt time.Time
}

func createAuthorizationCode(
	ctx context.Context, pool *pgxpool.Pool,
	in createAuthorizationCodeOptions,
) error {
	return withDSQLTransaction(ctx, pool, func(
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
			"code_hash":      in.Hash,
			"grant_id":       uuid.New(),
			"user_id":        in.UserId,
			"client_id":      in.ClientId,
			"redirect_uri":   in.Redirect,
			"code_challenge": in.Challenge,
			"expires_at":     in.ExpiresAt,
		})
		return err
	})
}

type redeemAuthorizationCodeOptions struct {
	Hash     string
	ClientId string
	Redirect string
	Verifier string
}

type redeemAuthorizationCodeResult struct {
	GrantId  uuid.UUID
	UserId   uuid.UUID
	ClientId string
}

func redeemAuthorizationCode(
	ctx context.Context, pool *pgxpool.Pool,
	in redeemAuthorizationCodeOptions,
) (redeemAuthorizationCodeResult, error) {
	var grant redeemAuthorizationCodeResult
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		var err error
		grant, err = queryExactlyOneStruct[redeemAuthorizationCodeResult](ctx, tx, `
			UPDATE authorization_codes
			SET used = true
			WHERE code_hash = @code_hash
				AND used = false
				AND expires_at > now()
				AND client_id = @client_id
				AND redirect_uri = @redirect_uri
				AND code_challenge = @code_challenge
			RETURNING grant_id, user_id, client_id
		`, pgx.NamedArgs{
			"code_hash":      in.Hash,
			"client_id":      in.ClientId,
			"redirect_uri":   in.Redirect,
			"code_challenge": in.Verifier,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return errInvalidGrant
		}
		if err != nil {
			return fmt.Errorf("mark the authorization code used: %w", err)
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO refresh_grants (id, user_id, client_id, rotation)
			VALUES (@id, @user_id, @client_id, 0)
		`, pgx.NamedArgs{
			"id":        grant.GrantId,
			"user_id":   grant.UserId,
			"client_id": grant.ClientId,
		})
		if err != nil {
			return fmt.Errorf("insert the refresh grant: %w", err)
		}
		return nil
	})
	if err != nil {
		return redeemAuthorizationCodeResult{}, err
	}
	return grant, nil
}

func revokeGrantForCode(
	ctx context.Context, pool *pgxpool.Pool, hash string,
) error {
	return withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		_, err := tx.Exec(ctx, `
			DELETE FROM refresh_grants
			WHERE id = (
				SELECT grant_id
				FROM authorization_codes
				WHERE code_hash = @code_hash AND used = true
			)
		`, pgx.NamedArgs{"code_hash": hash})
		return err
	})
}

type rotateRefreshGrantResult struct {
	Id       uuid.UUID
	UserId   uuid.UUID
	ClientId string
	Rotation int
}

func rotateRefreshGrant(
	ctx context.Context, pool *pgxpool.Pool,
	grantId uuid.UUID, clientId string, rotation int,
) (rotateRefreshGrantResult, error) {
	type rotateRefreshGrantRow struct {
		UserId   uuid.UUID
		ClientId string
		Rotation int
	}

	var grant rotateRefreshGrantResult
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		row, err := queryExactlyOneStruct[rotateRefreshGrantRow](ctx, tx, `
			UPDATE refresh_grants
			SET rotation = rotation + 1
			WHERE id = @id AND rotation = @rotation
			RETURNING user_id, client_id, rotation
		`, pgx.NamedArgs{
			"id":       grantId,
			"rotation": rotation,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return errInvalidGrant
		}
		if err != nil {
			return err
		}
		if clientId != "" && clientId != row.ClientId {
			return errInvalidGrant
		}
		grant = rotateRefreshGrantResult{
			Id:       grantId,
			UserId:   row.UserId,
			ClientId: row.ClientId,
			Rotation: row.Rotation,
		}
		return nil
	})
	if err != nil {
		return rotateRefreshGrantResult{}, err
	}
	return grant, nil
}

func revokeGrant(
	ctx context.Context, pool *pgxpool.Pool, grantId uuid.UUID,
) error {
	return withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
		_, err := tx.Exec(ctx,
			"DELETE FROM refresh_grants WHERE id = @id",
			pgx.NamedArgs{"id": grantId})
		return err
	})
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
	var allowed bool
	err := withDSQLTransaction(ctx, pool, func(
		ctx context.Context, tx pgx.Tx,
	) error {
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
		allowed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return allowed, nil
}
