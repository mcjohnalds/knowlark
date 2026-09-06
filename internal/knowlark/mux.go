package knowlark

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mcjohnalds/knowlark/internal/site"
)

type Mailer interface {
	SendEmail(
		ctx context.Context,
		in *sesv2.SendEmailInput,
		opts ...func(*sesv2.Options),
	) (*sesv2.SendEmailOutput, error)
}

func NewMux(
	cfg *ServerConfig, pool *pgxpool.Pool, mail Mailer, log *slog.Logger,
) http.Handler {
	mux := http.NewServeMux()

	s := &siteServer{
		baseURL:        cfg.baseURL,
		enableIndexing: cfg.enableIndexing,
		clock:          cfg.clock,
	}
	mux.HandleFunc("/", s.handleSite)
	mux.HandleFunc("/author-photo.webp", handleAuthorPhoto)
	mux.HandleFunc("GET /screenshots/{name}", handleScreenshot)
	mux.HandleFunc("/inter.woff2", handleFont)
	mux.HandleFunc("GET /site.js", handleScript)
	mux.HandleFunc("GET /proof-of-work.js", handleProofOfWorkScript)
	mux.HandleFunc("GET /sha256.js", handleSHA256Script)
	mux.HandleFunc("/favicon.ico", handleFavicon)
	mux.HandleFunc("/icon.svg", handleIcon)
	mux.HandleFunc("/og-image.png", handleOpenGraphImage)
	mux.HandleFunc("/apple-touch-icon.png", handleAppleTouchIcon)
	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("GET /start", s.handleStart)
	mux.HandleFunc("GET /terms", s.handleTerms)
	mux.HandleFunc("GET /privacy", s.handlePrivacy)
	mux.HandleFunc("GET /robots.txt", s.handleRobots)
	mux.HandleFunc("GET /sitemap.xml", s.handleSitemap)
	mux.HandleFunc("GET /llms.txt", s.handleLargeLanguageModelGuide)
	mux.HandleFunc(
		"GET /.well-known/security.txt", s.handleSecurityText,
	)
	mux.Handle(
		"/stories/",
		http.StripPrefix("/stories", site.NewStoriesHandler(cfg.baseURL)),
	)

	a := newAuthServer(cfg, pool, mail)
	a.routes(mux)
	mux.Handle(
		"/mcp",
		withCorsMiddleware(
			withRedirectBrowserMiddleware(
				a.withRequireTokenMiddleware(mcpHandler(pool, cfg.clock)),
			),
		),
	)

	var handler http.Handler = a.withAuthenticateMiddleware(mux)
	if !cfg.enableIndexing {
		handler = withNoIndexHeaderMiddleware(handler)
	}
	return withLogRequestMiddleware(
		log, withSecurityHeadersMiddleware(withNoStoreMiddleware(handler)),
	)
}

func withNoStoreMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func withNoIndexHeaderMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		next.ServeHTTP(w, r)
	})
}

const contentSecurityPolicy = "script-src 'self'; " +
	"object-src 'none'; " +
	"base-uri 'none'; " +
	"frame-ancestors 'none'"

func withSecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set(
			"Strict-Transport-Security",
			"max-age=31536000; includeSubDomains",
		)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		if r.URL.Path == "/" || r.URL.Path == "/start" {
			h.Set("Content-Security-Policy", strings.Replace(
				contentSecurityPolicy,
				"script-src 'self'",
				"script-src 'self' https://www.redditstatic.com",
				1,
			))
		}
		next.ServeHTTP(w, r)
	})
}

func withCorsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set(
			"Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS",
		)
		w.Header().Set(
			"Access-Control-Allow-Headers",
			"Authorization, Content-Type, Mcp-Session-Id, "+
				"Mcp-Protocol-Version, Last-Event-Id",
		)
		w.Header().Set(
			"Access-Control-Expose-Headers",
			"Mcp-Session-Id, WWW-Authenticate",
		)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func withRedirectBrowserMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isBrowserRequest(r) {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isBrowserRequest(r *http.Request) bool {
	return r.Method == http.MethodGet &&
		r.Header.Get("Authorization") == "" &&
		strings.Contains(r.Header.Get("Accept"), "text/html")
}

func marshalJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
