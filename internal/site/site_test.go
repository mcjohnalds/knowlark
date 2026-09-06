package site

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

const testBaseURL = "https://knowlark.example"

func TestStories(t *testing.T) {
	t.Parallel()
	for _, story := range Stories {
		t.Run(story.Name, func(t *testing.T) {
			t.Parallel()
			page, err := story.Render(Route{})
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(page, []byte("</html>")) {
				t.Error("the story did not render a whole page")
			}
		})
	}
}

func TestPublicPageHead(t *testing.T) {
	t.Parallel()
	cases := []struct {
		path   string
		render func(Route) ([]byte, error)
	}{
		{path: "/", render: RenderIndex},
		{path: "/start", render: RenderStart},
		{path: "/terms", render: RenderTerms},
		{path: "/privacy", render: RenderPrivacy},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			t.Parallel()
			page, err := c.render(Route{
				BaseURL: testBaseURL,
				Path:    c.path,
				Robots:  "index",
			})
			if err != nil {
				t.Fatal(err)
			}
			canonical := `<link rel="canonical" href="` +
				testBaseURL + c.path + `" />`
			if !bytes.Contains(page, []byte(canonical)) {
				t.Errorf("the page does not contain %s", canonical)
			}
			robots := `<meta name="robots" content="index" />`
			if !bytes.Contains(page, []byte(robots)) {
				t.Errorf("the page does not contain %s", robots)
			}
		})
	}
}

func TestPrivatePageHead(t *testing.T) {
	t.Parallel()
	for _, story := range Stories {
		t.Run(story.Name, func(t *testing.T) {
			t.Parallel()
			page, err := story.Render(Route{
				BaseURL: testBaseURL,
				Path:    "/stories/" + story.Name,
				Robots:  "noindex",
			})
			if err != nil {
				t.Fatal(err)
			}
			noIndex := `<meta name="robots" content="noindex" />`
			if !bytes.Contains(page, []byte(noIndex)) {
				t.Errorf("the page does not contain %s", noIndex)
			}
		})
	}
}

func TestEveryPageHasOpenGraphTags(t *testing.T) {
	t.Parallel()
	for _, story := range Stories {
		t.Run(story.Name, func(t *testing.T) {
			t.Parallel()
			page, err := story.Render(Route{
				BaseURL: testBaseURL,
				Path:    "/stories/" + story.Name,
				Robots:  "noindex",
			})
			if err != nil {
				t.Fatal(err)
			}
			url := `<meta property="og:url" content="` + testBaseURL +
				`/stories/` + story.Name + `" />`
			if !bytes.Contains(page, []byte(url)) {
				t.Errorf("the page does not contain %s", url)
			}
			image := `<meta property="og:image" content="` + testBaseURL +
				`/og-image.png" />`
			if !bytes.Contains(page, []byte(image)) {
				t.Errorf("the page does not contain %s", image)
			}
			card := `<meta name="twitter:card" ` +
				`content="summary_large_image" />`
			if !bytes.Contains(page, []byte(card)) {
				t.Errorf("the page does not contain %s", card)
			}
		})
	}
}

func checkTitleAndDescription(t *testing.T, page []byte) {
	t.Helper()
	if bytes.Contains(page, []byte(`<title></title>`)) {
		t.Error("the page has an empty title")
	}
	empty := `<meta name="description" content="" />`
	if bytes.Contains(page, []byte(empty)) {
		t.Error("the page has an empty description")
	}
	if !bytes.Contains(page, []byte(`<meta name="description"`)) {
		t.Error("the page has no description")
	}
}

func TestEveryStoryHasTitleAndDescription(t *testing.T) {
	t.Parallel()
	for _, story := range Stories {
		t.Run(story.Name, func(t *testing.T) {
			t.Parallel()
			page, err := story.Render(Route{})
			if err != nil {
				t.Fatal(err)
			}
			checkTitleAndDescription(t, page)
		})
	}
}

func TestTheIndexHasTitleAndDescription(t *testing.T) {
	t.Parallel()
	page, err := RenderIndex(Route{
		BaseURL: testBaseURL,
		Path:    "/",
		Robots:  "index",
	})
	if err != nil {
		t.Fatal(err)
	}
	checkTitleAndDescription(t, page)
}

func TestIconCarriesItsOwnColors(t *testing.T) {
	t.Parallel()
	if !bytes.Contains(Icon, []byte("xmlns=")) {
		t.Error("the icon has no XML namespace")
	}
	if bytes.Contains(Icon, []byte("currentColor")) {
		t.Error("the icon still depends on currentColor")
	}
	if bytes.Contains(Icon, []byte("var(--")) {
		t.Error("the icon still depends on a CSS variable")
	}
}

func TestServeStory(t *testing.T) {
	t.Parallel()
	cases := []struct {
		path string
		want int
	}{
		{path: "/", want: http.StatusOK},
		{path: "/index", want: http.StatusOK},
		{path: "/no-such-story", want: http.StatusNotFound},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			t.Parallel()
			res := httptest.NewRecorder()
			NewStoriesHandler(testBaseURL).ServeHTTP(
				res, httptest.NewRequest(http.MethodGet, c.path, nil))
			if res.Code != c.want {
				t.Errorf("status = %d, want %d", res.Code, c.want)
			}
		})
	}
}
