package knowlark

import (
	_ "embed"
	"net/http"
)

//go:embed site/index.html
var indexPage []byte

//go:embed site/404.html
var notFoundPage []byte

func handleSite(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeSitePage(w, http.StatusNotFound, notFoundPage)
		return
	}
	writeSitePage(w, http.StatusOK, indexPage)
}

func writeSitePage(w http.ResponseWriter, status int, page []byte) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.WriteHeader(status)
	w.Write(page)
}
