package site

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestStories(t *testing.T) {
	for _, story := range Stories {
		page, err := story.Render()
		if err != nil {
			t.Fatalf("%s: %v", story.Name, err)
		}
		if !bytes.Contains(page, []byte("</html>")) {
			t.Fatalf("%s did not render a whole page", story.Name)
		}
	}
}

func TestServeStory(t *testing.T) {
	handler := NewStoriesHandler()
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
