package knowlark

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const textContentType = "text/plain; charset=utf-8"

func TestPublicPageCanonical(t *testing.T) {
	t.Parallel()
	const base = "https://knowlark.example"
	s := &siteServer{baseURL: base}
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleSite)
	mux.HandleFunc("GET /terms", s.handleTerms)
	mux.HandleFunc("GET /privacy", s.handlePrivacy)

	for _, path := range []string{"/", "/terms", "/privacy"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			res := httptest.NewRecorder()
			mux.ServeHTTP(res, httptest.NewRequest(http.MethodGet, path, nil))
			if res.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", res.Code)
			}
			want := `<link rel="canonical" href="` + base + path + `" />`
			if !strings.Contains(res.Body.String(), want) {
				t.Errorf("the page does not contain %s", want)
			}
		})
	}
}

func TestPublicPagesFollowTheIndexingSetting(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		enableIndexing bool
		want           string
	}{
		{enableIndexing: true, want: "index"},
		{enableIndexing: false, want: "noindex"},
	} {
		t.Run(c.want, func(t *testing.T) {
			t.Parallel()
			s := &siteServer{
				baseURL:        "https://knowlark.example",
				enableIndexing: c.enableIndexing,
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/", s.handleSite)
			mux.HandleFunc("GET /terms", s.handleTerms)
			mux.HandleFunc("GET /privacy", s.handlePrivacy)

			for _, path := range []string{"/", "/terms", "/privacy"} {
				res := httptest.NewRecorder()
				mux.ServeHTTP(
					res, httptest.NewRequest(http.MethodGet, path, nil),
				)
				want := `<meta name="robots" content="` + c.want + `" />`
				if !strings.Contains(res.Body.String(), want) {
					t.Errorf("%s does not contain %s", path, want)
				}
			}
		})
	}
}

func TestNoIndexHeaderIsSent(t *testing.T) {
	t.Parallel()
	h := withNoIndexHeaderMiddleware(
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
	)
	res := httptest.NewRecorder()
	h.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/", nil))
	got := res.Header().Get("X-Robots-Tag")
	if got != "noindex, nofollow" {
		t.Errorf("X-Robots-Tag = %q", got)
	}
}

func TestAssetsAreServed(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)
	cases := []struct {
		path         string
		contentType  string
		cacheControl string
	}{
		{
			path:         "/author-photo.webp",
			contentType:  "image/webp",
			cacheControl: assetCacheControl,
		},
		{
			path:         "/inter.woff2",
			contentType:  "font/woff2",
			cacheControl: fontCacheControl,
		},
		{
			path:         "/favicon.ico",
			contentType:  "image/x-icon",
			cacheControl: assetCacheControl,
		},
		{
			path:         "/icon.svg",
			contentType:  "image/svg+xml",
			cacheControl: assetCacheControl,
		},
		{
			path:         "/og-image.png",
			contentType:  "image/png",
			cacheControl: assetCacheControl,
		},
		{
			path:         "/apple-touch-icon.png",
			contentType:  "image/png",
			cacheControl: assetCacheControl,
		},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			res := s.get(c.path)
			what := "GET " + c.path
			body := wantStatus(t, res, http.StatusOK, what)
			checkHeader(t, res, what, "Content-Type", c.contentType)
			checkHeader(t, res, what, "Cache-Control", c.cacheControl)
			if len(body) == 0 {
				t.Error("the asset is empty")
			}
		})
	}
}

func getCrawlerFile(
	t *testing.T, s *testSite, path, contentType string,
) string {
	t.Helper()
	res := s.get(path)
	what := "GET " + path
	body := wantStatus(t, res, http.StatusOK, what)
	checkHeader(t, res, what, "Content-Type", contentType)
	return body
}

func TestRobotsPointsAtTheSitemap(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)

	body := getCrawlerFile(t, s, "/robots.txt", textContentType)
	want := "Sitemap: " + s.url + "/sitemap.xml"
	if !strings.Contains(body, want) {
		t.Errorf("robots.txt has no %q", want)
	}
}

func TestSitemapListsTheHomePage(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)

	const xmlContentType = "application/xml; charset=utf-8"
	body := getCrawlerFile(t, s, "/sitemap.xml", xmlContentType)
	want := "<loc>" + s.url + "/</loc>"
	if !strings.Contains(body, want) {
		t.Errorf("the sitemap has no %q", want)
	}
}

func TestSecurityTextNamesAContact(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)

	body := getCrawlerFile(
		t, s, "/.well-known/security.txt", textContentType,
	)
	want := "Contact: mailto:info@knowlark.com"
	if !strings.Contains(body, want) {
		t.Errorf("security.txt has no %q", want)
	}
}

func TestSecurityTextExpiresSixMonthsFromNow(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)

	body := getCrawlerFile(
		t, s, "/.well-known/security.txt", textContentType,
	)
	want := "Expires: " +
		s.clock.Now().AddDate(0, 6, 0).UTC().Format(time.RFC3339)
	if !strings.Contains(body, want) {
		t.Errorf("security.txt has no %q", want)
	}
}

func TestGuideNamesTheMCPServer(t *testing.T) {
	t.Parallel()
	s := newTestSite(t)

	body := getCrawlerFile(t, s, "/llms.txt", textContentType)
	want := "MCP server at " + s.url + "/mcp"
	if !strings.Contains(body, want) {
		t.Errorf("llms.txt has no %q", want)
	}
}

func TestUnknownPageIsNotIndexed(t *testing.T) {
	t.Parallel()
	s := &siteServer{baseURL: "https://knowlark.example"}
	res := httptest.NewRecorder()
	s.handleSite(res, httptest.NewRequest(http.MethodGet, "/nope", nil))

	if res.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", res.Code)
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

func TestHealthIsNotCached(t *testing.T) {
	t.Parallel()
	res := httptest.NewRecorder()
	handleHealth(res, httptest.NewRequest(http.MethodGet, "/health", nil))

	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.Code)
	}
	if got := res.Header().Get("Cache-Control"); got != privateCacheControl {
		t.Errorf("Cache-Control = %q, want %q", got, privateCacheControl)
	}
	if res.Body.String() != "ok\n" {
		t.Errorf("body = %q, want %q", res.Body.String(), "ok\n")
	}
}
