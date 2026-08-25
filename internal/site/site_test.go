package site

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

const testBaseURL = "https://knowlark.example"

func TestStories(t *testing.T) {
	for _, story := range Stories {
		page, err := story.Render(Route{})
		if err != nil {
			t.Fatalf("%s: %v", story.Name, err)
		}
		if !bytes.Contains(page, []byte("</html>")) {
			t.Fatalf("%s did not render a whole page", story.Name)
		}
	}
}

func TestPublicPageHead(t *testing.T) {
	pages := map[string]func(Route) ([]byte, error){
		"/":        RenderIndex,
		"/terms":   RenderTerms,
		"/privacy": RenderPrivacy,
	}
	for path, render := range pages {
		route := Route{
			BaseURL: testBaseURL,
			Path:    path,
			Robots:  "index",
		}
		page, err := render(route)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		want := []string{
			`<link rel="canonical" href="` + testBaseURL + path + `" />`,
			`<meta name="robots" content="index" />`,
		}
		for _, s := range want {
			if !bytes.Contains(page, []byte(s)) {
				t.Errorf("%s does not contain %s", path, s)
			}
		}
	}
}

func TestPrivatePageHead(t *testing.T) {
	for _, story := range Stories {
		route := Route{
			BaseURL: testBaseURL,
			Path:    "/stories/" + story.Name,
			Robots:  "noindex",
		}
		page, err := story.Render(route)
		if err != nil {
			t.Fatalf("%s: %v", story.Name, err)
		}
		noIndex := `<meta name="robots" content="noindex" />`
		if !bytes.Contains(page, []byte(noIndex)) {
			t.Errorf("%s does not contain %s", story.Name, noIndex)
		}
	}
}

func TestEveryPageHasOpenGraphTags(t *testing.T) {
	for _, story := range Stories {
		route := Route{
			BaseURL: testBaseURL,
			Path:    "/stories/" + story.Name,
			Robots:  "noindex",
		}
		page, err := story.Render(route)
		if err != nil {
			t.Fatalf("%s: %v", story.Name, err)
		}
		want := []string{
			`<meta property="og:url" content="` + testBaseURL +
				`/stories/` + story.Name + `" />`,
			`<meta property="og:image" content="` + testBaseURL +
				`/og-image.png" />`,
			`<meta name="twitter:card" content="summary_large_image" />`,
		}
		for _, s := range want {
			if !bytes.Contains(page, []byte(s)) {
				t.Errorf("%s does not contain %s", story.Name, s)
			}
		}
	}
}

func TestEveryPageHasTitleAndDescription(t *testing.T) {
	pages := map[string][]byte{}
	for _, story := range Stories {
		page, err := story.Render(Route{})
		if err != nil {
			t.Fatalf("%s: %v", story.Name, err)
		}
		pages[story.Name] = page
	}
	index, err := RenderIndex(Route{
		BaseURL: testBaseURL,
		Path:    "/",
		Robots:  "index",
	})
	if err != nil {
		t.Fatalf("index: %v", err)
	}
	pages["public index"] = index
	for name, page := range pages {
		if bytes.Contains(page, []byte(`<title></title>`)) {
			t.Errorf("%s has an empty title", name)
		}
		empty := `<meta name="description" content="" />`
		if bytes.Contains(page, []byte(empty)) {
			t.Errorf("%s has an empty description", name)
		}
		if !bytes.Contains(page, []byte(`<meta name="description"`)) {
			t.Errorf("%s has no description", name)
		}
	}
}

func TestIconCarriesItsOwnColors(t *testing.T) {
	if !bytes.Contains(Icon, []byte("xmlns=")) {
		t.Error("the icon has no XML namespace")
	}
	for _, s := range []string{"currentColor", "var(--"} {
		if bytes.Contains(Icon, []byte(s)) {
			t.Errorf("the icon still depends on %s", s)
		}
	}
}

func TestServeStory(t *testing.T) {
	handler := NewStoriesHandler(testBaseURL)
	want := map[string]int{
		"/":              http.StatusOK,
		"/index":         http.StatusOK,
		"/no-such-story": http.StatusNotFound,
	}
	for path, status := range want {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, path, nil))
		if res.Code != status {
			t.Errorf("%s: want %d, got %d", path, status, res.Code)
		}
	}
}
