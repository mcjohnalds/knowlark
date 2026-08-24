package knowlark

import (
	_ "embed"
	"net/http"
)

//go:embed site/index.html
var indexPageContent string

var indexTmpl = newPageTemplate("index", indexPageContent)

func handleSite(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		renderErrorPage(w, r, http.StatusNotFound, "page not found")
		return
	}
	if err := writePage(w, writePageOptions{
		status:       http.StatusOK,
		cacheControl: publicCacheControl,
		template:     indexTmpl,
	}); err != nil {
		addLog(r.Context(), "error", err.Error())
	}
}
