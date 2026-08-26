package site

import (
	"net/http"
	"strings"
)

type Story struct {
	Name   string
	Render func(Route) ([]byte, error)
}

var sampleProofOfWork = ProofOfWork{
	Challenge: "sample-challenge-token",
	Nonce:     "sample-nonce",
	Bits:      1,
}

var Stories = []Story{
	{
		Name: "index",
		Render: func(route Route) ([]byte, error) {
			return RenderIndex(route)
		},
	},
	{
		Name: "email-address",
		Render: func(route Route) ([]byte, error) {
			return RenderEmailAddress(route, EmailAddressPage{
				Next:        "/",
				ProofOfWork: sampleProofOfWork,
			})
		},
	},
	{
		Name: "one-time-password",
		Render: func(route Route) ([]byte, error) {
			return RenderOneTimePassword(route, OneTimePasswordPage{
				EmailAddress: "ada@example.com",
				Next:         "/",
				Request:      "sample-request-token",
				ProofOfWork:  sampleProofOfWork,
			})
		},
	},
	{
		Name: "consent",
		Render: func(route Route) ([]byte, error) {
			return RenderConsent(route, ConsentPage{
				Client:   "Claude",
				ClientId: "https://claude.ai",
				Redirect: "https://claude.ai/api/mcp/auth_callback",
				Request:  "sample-request-token",
			})
		},
	},
	{
		Name: "account",
		Render: func(route Route) ([]byte, error) {
			return RenderAccount(route, AccountPage{
				EmailAddress: "ada@example.com",
			})
		},
	},
	{
		Name: "terms",
		Render: func(route Route) ([]byte, error) {
			return RenderTerms(route)
		},
	},
	{
		Name: "privacy",
		Render: func(route Route) ([]byte, error) {
			return RenderPrivacy(route)
		},
	},
	{
		Name: "mascot",
		Render: func(route Route) ([]byte, error) {
			return RenderMascot(route)
		},
	},
	{
		Name: "favicon",
		Render: func(route Route) ([]byte, error) {
			return RenderFavicon(route)
		},
	},
	{
		Name: "error",
		Render: func(route Route) ([]byte, error) {
			return RenderError(route, ErrorPage{Message: "page not found"})
		},
	},
}

type storiesServer struct {
	baseURL string
}

func NewStoriesHandler(baseURL string) http.Handler {
	s := &storiesServer{baseURL: baseURL}
	return http.HandlerFunc(s.serveStory)
}

func (s *storiesServer) serveStory(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	route := Route{
		BaseURL: s.baseURL,
		Path:    "/stories" + r.URL.Path,
		Robots:  "noindex",
	}
	page, status, err := renderStory(route, name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	w.Write(page)
}

func renderStory(route Route, name string) ([]byte, int, error) {
	if name == "" {
		page, err := renderStoryIndex(route)
		return page, http.StatusOK, err
	}
	for _, story := range Stories {
		if story.Name == name {
			page, err := story.Render(route)
			return page, http.StatusOK, err
		}
	}
	page, err := RenderError(route, ErrorPage{Message: "story not found"})
	return page, http.StatusNotFound, err
}

type storiesPage struct {
	Names []string
}

func renderStoryIndex(route Route) ([]byte, error) {
	names := make([]string, len(Stories))
	for i, story := range Stories {
		names[i] = story.Name
	}
	return renderPage(storiesTemplate, newHead(newHeadOptions{
		route:       route,
		title:       "Stories — Knowlark",
		description: "Every page of the Knowlark site, in one list.",
	}), storiesPage{Names: names})
}
