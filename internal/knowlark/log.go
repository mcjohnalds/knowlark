package knowlark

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
		r.AddAttrs(slog.String("request_id", lc.AwsRequestID))
	}
	return h.Handler.Handle(ctx, r)
}

func (h logHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return logHandler{Handler: h.Handler.WithAttrs(as)}
}

func (h logHandler) WithGroup(name string) slog.Handler {
	return logHandler{Handler: h.Handler.WithGroup(name)}
}

func NewLogger(w io.Writer) *slog.Logger {
	return slog.New(logHandler{
		Handler: slog.NewJSONHandler(w, &slog.HandlerOptions{
			ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
				if a.Key == slog.TimeKey || a.Key == slog.LevelKey {
					return slog.Attr{}
				}
				return a
			},
		}),
	})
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

func withLogRequestMiddleware(
	log *slog.Logger, next http.Handler,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		event := &logEvent{fields: map[string]any{
			"request_method": r.Method,
			"request_path":   r.URL.Path,
		}}
		if agent := r.Header.Get("User-Agent"); agent != "" {
			event.fields["request_user_agent"] = agent
		}
		if ip := r.Header.Get("X-Client-Ip"); ip != "" {
			event.fields["request_ip"] = ip
		}
		ctx := context.WithValue(r.Context(), logEventKey{}, event)
		start := time.Now()
		writer := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			addLog(ctx, "request_status", writer.status)
			addLog(ctx, "request_duration", time.Since(start).Milliseconds())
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
	var attributes []any
	for _, key := range slices.Sorted(maps.Keys(event.fields)) {
		attributes = append(attributes, key, event.fields[key])
	}
	log.InfoContext(ctx, "request", attributes...)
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
