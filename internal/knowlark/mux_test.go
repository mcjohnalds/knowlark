package knowlark

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSecurityHeaders(t *testing.T) {
	h := withSecurityHeadersMiddleware(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {},
	))
	res := httptest.NewRecorder()
	h.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/", nil))
	want := map[string]string{
		"Strict-Transport-Security": "max-age=31536000; includeSubDomains",
		"X-Content-Type-Options":    "nosniff",
		"Referrer-Policy":           "strict-origin-when-cross-origin",
		"Content-Security-Policy":   contentSecurityPolicy,
	}
	for name, value := range want {
		if got := res.Header().Get(name); got != value {
			t.Errorf("%s: want %q, got %q", name, value, got)
		}
	}
}
