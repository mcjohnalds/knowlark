package main

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
)

type logHandler struct{ slog.Handler }

func (h logHandler) Handle(ctx context.Context, r slog.Record) error {
	if lc, ok := lambdacontext.FromContext(ctx); ok {
		r.AddAttrs(slog.String("requestId", lc.AwsRequestID))
	}
	return h.Handler.Handle(ctx, r)
}

func (h logHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return logHandler{h.Handler.WithAttrs(as)}
}

func (h logHandler) WithGroup(name string) slog.Handler {
	return logHandler{h.Handler.WithGroup(name)}
}

func newLogger(w io.Writer) *slog.Logger {
	return slog.New(logHandler{slog.NewJSONHandler(w, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})})
}

type logEvent struct {
	mu     sync.Mutex
	fields map[string]any
}

type logEventKey struct{}

func addLog(ctx context.Context, key string, value any) {
	event, ok := ctx.Value(logEventKey{}).(*logEvent)
	if !ok {
		return
	}
	event.mu.Lock()
	defer event.mu.Unlock()
	event.fields[key] = value
}

func logRequests(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		event := &logEvent{fields: map[string]any{
			"requestMethod": r.Method,
			"requestPath":   r.URL.Path,
		}}
		ctx := context.WithValue(r.Context(), logEventKey{}, event)
		start := time.Now()
		writer := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			addLog(ctx, "requestStatus", writer.status)
			addLog(ctx, "requestDuration", time.Since(start).Milliseconds())
			logRequest(ctx, log, event)
		}()
		next.ServeHTTP(writer, r.WithContext(ctx))
	})
}

func logRequest(
	ctx context.Context, log *slog.Logger, event *logEvent,
) {
	event.mu.Lock()
	defer event.mu.Unlock()
	level := slog.LevelInfo
	if event.fields["error"] != nil {
		level = slog.LevelError
	}
	var attributes []any
	for _, key := range slices.Sorted(maps.Keys(event.fields)) {
		attributes = append(attributes, key, event.fields[key])
	}
	log.Log(ctx, level, "request", attributes...)
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
