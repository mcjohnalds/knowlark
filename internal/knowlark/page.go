package knowlark

import (
	"net/http"

	"github.com/mcjohnalds/knowlark/internal/site"
)

const (
	privateCacheControl = "private, no-store"
	publicCacheControl  = "public, max-age=300"
	fontCacheControl    = "public, max-age=31536000, immutable"
)

type writePageOptions struct {
	status       int
	cacheControl string
	page         []byte
}

func writePage(w http.ResponseWriter, opts writePageOptions) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", opts.cacheControl)
	w.WriteHeader(opts.status)
	w.Write(opts.page)
}

func renderErrorPage(
	w http.ResponseWriter, r *http.Request, status int, msg string,
) {
	addLog(r.Context(), "error", msg)
	page, err := site.RenderError(site.ErrorPage{Message: msg})
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		http.Error(w, "error", http.StatusInternalServerError)
		return
	}
	writePage(w, writePageOptions{
		status:       status,
		cacheControl: privateCacheControl,
		page:         page,
	})
}

func handleAuthorPhoto(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/webp")
	w.Header().Set("Cache-Control", publicCacheControl)
	w.Write(site.AuthorPhoto())
}

func handleFont(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "font/woff2")
	w.Header().Set("Cache-Control", fontCacheControl)
	w.Write(site.Font())
}

func handleFavicon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/x-icon")
	w.Header().Set("Cache-Control", publicCacheControl)
	w.Write(site.Favicon)
}

func handleAppleTouchIcon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", publicCacheControl)
	w.Write(site.AppleTouchIcon)
}

func handleSite(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		renderErrorPage(w, r, http.StatusNotFound, "page not found")
		return
	}
	renderPublicPage(w, r, site.RenderIndex)
}

func handleTerms(w http.ResponseWriter, r *http.Request) {
	renderPublicPage(w, r, site.RenderTerms)
}

func handlePrivacy(w http.ResponseWriter, r *http.Request) {
	renderPublicPage(w, r, site.RenderPrivacy)
}

func renderPublicPage(
	w http.ResponseWriter, r *http.Request, render func() ([]byte, error),
) {
	page, err := render()
	if err != nil {
		renderErrorPage(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	writePage(w, writePageOptions{
		status:       http.StatusOK,
		cacheControl: publicCacheControl,
		page:         page,
	})
}
