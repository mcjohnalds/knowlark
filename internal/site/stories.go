package site

import (
	"net/http"
	"strings"
)

type Story struct {
	Name   string
	Render func() ([]byte, error)
}

var Stories = []Story{
	{
		Name:   "index",
		Render: RenderIndex,
	},
	{
		Name: "email-address",
		Render: func() ([]byte, error) {
			return RenderEmailAddress(EmailAddressPage{
				Next: "/",
			})
		},
	},
	{
		Name: "one-time-password",
		Render: func() ([]byte, error) {
			return RenderOneTimePassword(OneTimePasswordPage{
				EmailAddress: "ada@example.com",
				Next:         "/",
				Request:      "sample-request-token",
			})
		},
	},
	{
		Name: "consent",
		Render: func() ([]byte, error) {
			return RenderConsent(ConsentPage{
				Client:   "Claude",
				ClientId: "https://claude.ai",
				Redirect: "https://claude.ai/api/mcp/auth_callback",
				Request:  "sample-request-token",
			})
		},
	},
	{
		Name:   "terms",
		Render: RenderTerms,
	},
	{
		Name:   "privacy",
		Render: RenderPrivacy,
	},
	{
		Name:   "mascot",
		Render: RenderMascot,
	},
	{
		Name:   "favicon",
		Render: RenderFavicon,
	},
	{
		Name: "error",
		Render: func() ([]byte, error) {
			return RenderError(ErrorPage{Message: "page not found"})
		},
	},
}

func NewStoriesHandler() http.Handler {
	return http.HandlerFunc(serveStory)
}

func serveStory(w http.ResponseWriter, r *http.Request) {
	page, status, err := renderStory(strings.TrimPrefix(r.URL.Path, "/"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	w.Write(page)
}

func renderStory(name string) ([]byte, int, error) {
	if name == "" {
		page, err := renderStoryIndex()
		return page, http.StatusOK, err
	}
	for _, story := range Stories {
		if story.Name == name {
			page, err := story.Render()
			return page, http.StatusOK, err
		}
	}
	page, err := RenderError(ErrorPage{Message: "story not found"})
	return page, http.StatusNotFound, err
}

type storiesPage struct {
	Names []string
}

func renderStoryIndex() ([]byte, error) {
	names := make([]string, len(Stories))
	for i, story := range Stories {
		names[i] = story.Name
	}
	return renderPage(storiesTemplate, storiesPage{Names: names})
}
