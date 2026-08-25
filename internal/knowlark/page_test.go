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

func checkAsset(
	t *testing.T, s *testSite, path, contentType, cacheControl string,
) {
	t.Helper()
	res := s.get(path)
	what := "GET " + path
	body := wantStatus(t, res, http.StatusOK, what)
	checkHeader(t, res, what, "Content-Type", contentType)
	checkHeader(t, res, what, "Cache-Control", cacheControl)
	if len(body) == 0 {
		t.Errorf("%s is empty", path)
	}
}

func TestAssetsAreServed(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)

	checkAsset(t, s, "/author-photo.webp", "image/webp", publicCacheControl)
	checkAsset(t, s, "/inter.woff2", "font/woff2", fontCacheControl)
	checkAsset(t, s, "/favicon.ico", "image/x-icon", publicCacheControl)
	checkAsset(t, s, "/icon.svg", "image/svg+xml", publicCacheControl)
	checkAsset(t, s, "/og-image.png", "image/png", publicCacheControl)
	checkAsset(t, s, "/apple-touch-icon.png", "image/png",
		publicCacheControl)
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
