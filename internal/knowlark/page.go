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

type writePageOptions struct {
	status       int
	cacheControl string
	template     *template.Template
	data         any
}

func writePage(w http.ResponseWriter, opts writePageOptions) error {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", opts.cacheControl)
	w.WriteHeader(opts.status)
	return opts.template.ExecuteTemplate(w, "page", opts.data)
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
	writePage(w, writePageOptions{
		status:       status,
		cacheControl: privateCacheControl,
		template:     errorTmpl,
		data:         msg,
	})
}
