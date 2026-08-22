package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/awslabs/aws-lambda-go-api-proxy/httpadapter"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	log := newLogger(os.Stdout)
	ctx := context.Background()

	if os.Getenv("HANDLER") == "inbox" {
		lambda.Start(func(ctx context.Context, event events.SNSEvent) error {
			return handleInboxEvent(ctx, log, event)
		})
		return
	}

	dsqlHost := os.Getenv("DSQL_HOST")
	if dsqlHost == "" {
		log.Error("DSQL_HOST not set")
		os.Exit(1)
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}

	if os.Getenv("HANDLER") == "ops" {
		pool, err := openDSQL(ctx, dsqlHost)
		if err != nil {
			log.Error(err.Error())
			os.Exit(1)
		}
		defer pool.Close()
		lambda.Start(func(
			ctx context.Context, payload json.RawMessage,
		) (string, error) {
			return handleOpsPayload(ctx, pool, log, payload)
		})
		return
	}

	cfg, err := loadServerConfig(ctx, awsCfg)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	pool, err := openDSQL(ctx, dsqlHost)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	defer pool.Close()

	handler := newMux(cfg, pool, sesv2.NewFromConfig(awsCfg), log)

	if os.Getenv("AWS_LAMBDA_FUNCTION_NAME") != "" {
		lambda.Start(httpadapter.NewV2(handler).ProxyWithContext)
		return
	}
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = "localhost:8080"
	}
	log.Info("listening on", "addr", addr)
	if err := http.ListenAndServe(addr, handler); err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
}

func newMux(
	cfg *serverConfig, pool *pgxpool.Pool, mail mailer, log *slog.Logger,
) http.Handler {
	mux := http.NewServeMux()

	a := newAuthServer(cfg, pool, mail)
	a.routes(mux)
	mux.Handle(
		"/mcp",
		withCorsMiddleware(withForwardAuthorizationMiddleware(
			a.withRequireTokenMiddleware(mcpHandler(pool)),
		)),
	)

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "private, no-store")
		fmt.Fprintf(
			w,
			"Cram MCP lets you cram knowledge into your human brain as "+
				"fast as possible.\n\n"+
				"MCP endpoint: %s/mcp\n",
			cfg.baseURL,
		)
	})
	return withLogRequestMiddleware(log, a.withAuthenticateMiddleware(mux))
}

func withForwardAuthorizationMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := r.Header.Get("X-Forwarded-Authorization"); v != "" {
			r.Header.Set("Authorization", v)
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
		w.Header().Set("Access-Control-Max-Age", "86400")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func marshalJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
