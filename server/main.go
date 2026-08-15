package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/awslabs/aws-lambda-go-api-proxy/httpadapter"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mcjohnalds/cram-mcp/server/dsql"
)

var db *pgxpool.Pool

func marshal(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func newMux(cfg *config, pool *pgxpool.Pool, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()

	a := newAuthServer(cfg, pool, log)
	a.routes(mux)
	mux.Handle("/mcp", cors(forwardedAuth(a.requireToken(mcpHandler(log)))))

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			log.ErrorContext(r.Context(), "error", "err", "no route for "+r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "private, no-store")
		fmt.Fprintf(w, "Cram MCP lets you cram knowledge into your human brain as fast as possible.\n\n"+
			"MCP endpoint: %s/mcp\n", cfg.baseURL)
	})
	return logRequests(log, mux)
}

func forwardedAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := r.Header.Get("X-Forwarded-Authorization"); v != "" {
			r.Header.Set("Authorization", v)
		}
		next.ServeHTTP(w, r)
	})
}

func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Mcp-Session-Id, Mcp-Protocol-Version, Last-Event-Id")
		w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id, WWW-Authenticate")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func main() {
	log := newLogger(os.Stdout)
	ctx := context.Background()

	endpoint := os.Getenv("DB_ENDPOINT")
	if endpoint == "" {
		log.Error("DB_ENDPOINT not set")
		os.Exit(1)
	}

	if len(os.Args) > 1 {
		cmd, args := os.Args[1], os.Args[2:]
		if (cmd != "migrate" || len(args) != 0) &&
			(cmd != "delete-user" || len(args) != 1) {
			log.Error("usage: server [migrate|delete-user <user-id>]")
			os.Exit(1)
		}
		var userId uuid.UUID
		if cmd == "delete-user" {
			id, err := uuid.Parse(args[0])
			if err != nil {
				log.Error("not a user id: " + args[0])
				os.Exit(1)
			}
			userId = id
		}
		pool, err := dsql.Open(ctx, endpoint)
		if err != nil {
			log.Error(err.Error())
			os.Exit(1)
		}
		defer pool.Close()
		if cmd == "migrate" {
			if err := dsql.Migrate(ctx, pool, log); err != nil {
				log.Error(err.Error())
				os.Exit(1)
			}
			log.Info("migrated")
			return
		}
		if err := dsql.DeleteUser(ctx, pool, userId); err != nil {
			log.Error(err.Error())
			os.Exit(1)
		}
		log.Info("deleted the user", "user", userId)
		return
	}

	cfg, err := configFromEnv(ctx)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	db, err = dsql.Open(ctx, endpoint)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	defer db.Close()

	handler := newMux(cfg, db, log)

	if os.Getenv("AWS_LAMBDA_FUNCTION_NAME") != "" {
		lambda.Start(httpadapter.NewV2(handler).ProxyWithContext)
		return
	}
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = "localhost:8080"
	}
	log.Info("listening", "addr", addr)
	if err := http.ListenAndServe(addr, handler); err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
}
