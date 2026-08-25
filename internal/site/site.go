package site

import (
	"bytes"
	"embed"
	"html/template"
)

//go:embed templates/*.html
var templateFiles embed.FS

//go:embed site.css
var styleSheet string

//go:embed author-photo.webp
var authorPhoto []byte

//go:embed inter.woff2
var font []byte

func AuthorPhoto() []byte {
	return authorPhoto
}

func Font() []byte {
	return font
}

func parsePage(name string) *template.Template {
	page := template.Must(template.ParseFS(
		templateFiles, "templates/layout.html", "templates/"+name+".html",
	))
	return template.Must(
		page.New("style").Parse("<style>" + styleSheet + "</style>"),
	)
}

var (
	indexTemplate           = parsePage("index")
	emailAddressTemplate    = parsePage("email-address")
	oneTimePasswordTemplate = parsePage("one-time-password")
	consentTemplate         = parsePage("consent")
	errorTemplate           = parsePage("error")
	storiesTemplate         = parsePage("stories")
	mascotTemplate          = parsePage("mascot")
	termsTemplate           = parsePage("terms")
	privacyTemplate         = parsePage("privacy")
)

func renderPage(t *template.Template, data any) ([]byte, error) {
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "page", data); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func RenderIndex() ([]byte, error) {
	return renderPage(indexTemplate, nil)
}

func RenderTerms() ([]byte, error) {
	return renderPage(termsTemplate, nil)
}

func RenderPrivacy() ([]byte, error) {
	return renderPage(privacyTemplate, nil)
}

type EmailAddressPage struct {
	Next string
}

func RenderEmailAddress(in EmailAddressPage) ([]byte, error) {
	return renderPage(emailAddressTemplate, in)
}

type OneTimePasswordPage struct {
	EmailAddress string
	Next         string
	Request      string
}

func RenderOneTimePassword(in OneTimePasswordPage) ([]byte, error) {
	return renderPage(oneTimePasswordTemplate, in)
}

type ConsentPage struct {
	Client   string
	ClientId string
	Redirect string
	Request  string
}

func RenderConsent(in ConsentPage) ([]byte, error) {
	return renderPage(consentTemplate, in)
}

type ErrorPage struct {
	Message string
}

func RenderError(in ErrorPage) ([]byte, error) {
	return renderPage(errorTemplate, in)
}

func RenderMascot() ([]byte, error) {
	return renderPage(mascotTemplate, nil)
}
