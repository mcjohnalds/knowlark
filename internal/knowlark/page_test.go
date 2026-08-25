package knowlark

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPublicPageCanonical(t *testing.T) {
	const base = "https://knowlark.example"
	s := &siteServer{baseURL: base}
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleSite)
	mux.HandleFunc("GET /terms", s.handleTerms)
	mux.HandleFunc("GET /privacy", s.handlePrivacy)
	for _, path := range []string{"/", "/terms", "/privacy"} {
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, httptest.NewRequest(http.MethodGet, path, nil))
		if res.Code != http.StatusOK {
			t.Errorf("%s: want 200, got %d", path, res.Code)
			continue
		}
		want := `<link rel="canonical" href="` + base + path + `" />`
		if !strings.Contains(res.Body.String(), want) {
			t.Errorf("%s does not contain %s", path, want)
		}
	}
}

func TestUnknownPageIsNotIndexed(t *testing.T) {
	s := &siteServer{baseURL: "https://knowlark.example"}
	res := httptest.NewRecorder()
	s.handleSite(res, httptest.NewRequest(http.MethodGet, "/nope", nil))
	if res.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", res.Code)
	}
	noIndex := `<meta name="robots" content="noindex" />`
	if !strings.Contains(res.Body.String(), noIndex) {
		t.Errorf("the not found page does not contain %s", noIndex)
	}
	url := `<meta property="og:url" ` +
		`content="https://knowlark.example/nope" />`
	if !strings.Contains(res.Body.String(), url) {
		t.Errorf("the not found page does not contain %s", url)
	}
}
