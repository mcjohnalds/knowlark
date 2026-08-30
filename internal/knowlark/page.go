package knowlark

import (
	"net/http"

	"github.com/mcjohnalds/knowlark/internal/site"
)

const (
	privateCacheControl = "private, no-store"
	publicCacheControl  = "public, max-age=300"
	assetCacheControl   = "public, max-age=3600"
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

type renderErrorPageOptions struct {
	baseURL string
	status  int
	message string
}

func renderErrorPage(
	w http.ResponseWriter, r *http.Request, opts renderErrorPageOptions,
) {
	page, err := site.RenderError(
		site.Route{
			BaseURL: opts.baseURL,
			Path:    r.URL.Path,
			Robots:  "noindex",
		},
		site.ErrorPage{Message: opts.message},
	)
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		http.Error(w, "error", http.StatusInternalServerError)
		return
	}
	writePage(w, writePageOptions{
		status:       opts.status,
		cacheControl: privateCacheControl,
		page:         page,
	})
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", privateCacheControl)
	w.Write([]byte("ok\n"))
}

func handleAuthorPhoto(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/webp")
	w.Header().Set("Cache-Control", assetCacheControl)
	w.Write(site.AuthorPhoto())
}

func handleFont(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "font/woff2")
	w.Header().Set("Cache-Control", fontCacheControl)
	w.Write(site.Font())
}

func handleProofOfWorkScript(w http.ResponseWriter, r *http.Request) {
	writeScript(w, site.ProofOfWorkScript)
}

func handleSHA256Script(w http.ResponseWriter, r *http.Request) {
	writeScript(w, site.SHA256Script)
}

func handleScript(w http.ResponseWriter, r *http.Request) {
	writeScript(w, site.Script)
}

func writeScript(w http.ResponseWriter, script []byte) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", publicCacheControl)
	w.Write(script)
}

func handleFavicon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/x-icon")
	w.Header().Set("Cache-Control", assetCacheControl)
	w.Write(site.Favicon)
}

func handleIcon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", assetCacheControl)
	w.Write(site.Icon)
}

func handleOpenGraphImage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", assetCacheControl)
	w.Write(site.OpenGraphImage)
}

func handleAppleTouchIcon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", assetCacheControl)
	w.Write(site.AppleTouchIcon)
}

type siteServer struct {
	baseURL        string
	enableIndexing bool
	clock          clock
}

func (s *siteServer) chooseRobots() string {
	if s.enableIndexing {
		return "index"
	}
	return "noindex"
}

func (s *siteServer) handleSite(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		addLog(r.Context(), "error", "page not found")
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: s.baseURL,
			status:  http.StatusNotFound,
			message: "page not found",
		})
		return
	}
	page, err := site.RenderIndex(site.Route{
		BaseURL: s.baseURL,
		Path:    "/",
		Robots:  s.chooseRobots(),
	})
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: s.baseURL,
			status:  http.StatusInternalServerError,
			message: err.Error(),
		})
		return
	}
	writePage(w, writePageOptions{
		status:       http.StatusOK,
		cacheControl: publicCacheControl,
		page:         page,
	})
}

func (s *siteServer) handleTerms(w http.ResponseWriter, r *http.Request) {
	page, err := site.RenderTerms(site.Route{
		BaseURL: s.baseURL,
		Path:    "/terms",
		Robots:  s.chooseRobots(),
	})
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: s.baseURL,
			status:  http.StatusInternalServerError,
			message: err.Error(),
		})
		return
	}
	writePage(w, writePageOptions{
		status:       http.StatusOK,
		cacheControl: publicCacheControl,
		page:         page,
	})
}

func (s *siteServer) handlePrivacy(w http.ResponseWriter, r *http.Request) {
	page, err := site.RenderPrivacy(site.Route{
		BaseURL: s.baseURL,
		Path:    "/privacy",
		Robots:  s.chooseRobots(),
	})
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: s.baseURL,
			status:  http.StatusInternalServerError,
			message: err.Error(),
		})
		return
	}
	writePage(w, writePageOptions{
		status:       http.StatusOK,
		cacheControl: publicCacheControl,
		page:         page,
	})
}

func (s *siteServer) handleRobots(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", publicCacheControl)
	w.Write(site.RenderRobots(s.baseURL, s.enableIndexing))
}

func (s *siteServer) handleSitemap(w http.ResponseWriter, r *http.Request) {
	sitemap, err := site.RenderSitemap(s.baseURL, s.enableIndexing)
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: s.baseURL,
			status:  http.StatusInternalServerError,
			message: err.Error(),
		})
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", publicCacheControl)
	w.Write(sitemap)
}

func (s *siteServer) handleLargeLanguageModelGuide(
	w http.ResponseWriter, r *http.Request,
) {
	guide, err := site.RenderLargeLanguageModelGuide(s.baseURL)
	if err != nil {
		addLog(r.Context(), "error", err.Error())
		renderErrorPage(w, r, renderErrorPageOptions{
			baseURL: s.baseURL,
			status:  http.StatusInternalServerError,
			message: err.Error(),
		})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", publicCacheControl)
	w.Write(guide)
}

func (s *siteServer) handleSecurityText(
	w http.ResponseWriter, r *http.Request,
) {
	expires := s.clock.Now().AddDate(0, 6, 0)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", publicCacheControl)
	w.Write(site.RenderSecurityText(s.baseURL, expires))
}
