package knowlark

import (
	_ "embed"
	"html/template"
	"net/http"
)

const (
	privateCacheControl = "private, no-store"
	publicCacheControl  = "public, max-age=300"
)

//go:embed site/layout.html
var pageLayout string

func newPageTemplate(name, content string) *template.Template {
	return template.Must(template.New(name).Parse(pageLayout + content))
}

func writePage(
	w http.ResponseWriter, status int, cacheControl string,
	t *template.Template, data any,
) error {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", cacheControl)
	w.WriteHeader(status)
	return t.ExecuteTemplate(w, "page", data)
}

var errorTmpl = newPageTemplate("error", `
{{define "title"}}Error &mdash; Knowlark{{end}}
{{define "body"}}
	<div class="wrap">
	  <h1>Error</h1>
	  <p class="lead">{{.}}</p>
	</div>
{{end}}
`)

func renderErrorPage(
	w http.ResponseWriter, r *http.Request, status int, msg string,
) {
	addLog(r.Context(), "error", msg)
	writePage(w, status, privateCacheControl, errorTmpl, msg)
}
