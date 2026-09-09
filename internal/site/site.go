package site

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"html/template"
	"path"
	"strings"
)

//go:embed templates/*.html
var templateFiles embed.FS

//go:embed site.css
var styleSheet string

//go:embed proof-of-work.js
var ProofOfWorkScript []byte

//go:embed sha256.js
var SHA256Script []byte

//go:embed site.js
var Script []byte

//go:embed lark.svg
var larkImage string

//go:embed author-photo.webp
var authorPhoto []byte

//go:embed inter.woff2
var font []byte

//go:embed favicon.ico
var Favicon []byte

//go:embed apple-touch-icon.png
var AppleTouchIcon []byte

//go:embed og-image.png
var OpenGraphImage []byte

//go:embed screenshots/*.webp
var screenshotFiles embed.FS

func Screenshot(name string) ([]byte, error) {
	return screenshotFiles.ReadFile("screenshots/" + path.Base(name))
}

const (
	iconBackground = "#1d6b4f"
	iconForeground = "#fbfaf6"
)

var Icon = newIcon()

func newIcon() []byte {
	lark := strings.NewReplacer(
		"currentColor", iconForeground,
		"var(--accent-foreground)", iconBackground,
	).Replace(larkImage)
	return fmt.Appendf(nil, `
<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 120 120">
  <rect width="120" height="120" rx="30" fill="%s" />
  <g transform="translate(9 11) scale(0.86)">
%s
  </g>
</svg>
`, iconBackground, lark)
}

func AuthorPhoto() []byte {
	return authorPhoto
}

func Font() []byte {
	return font
}

func parsePage(name string) *template.Template {
	page := template.Must(template.ParseFS(
		templateFiles,
		"templates/layout.html",
		"templates/protection.html",
		"templates/"+name+".html",
	))
	page = template.Must(
		page.New("style").Parse("<style>" + styleSheet + "</style>"),
	)
	page = template.Must(page.New("script").Parse(
		`<script src="` + scriptURL() + `" defer></script>`,
	))
	return template.Must(page.New("lark").Parse(larkImage))
}

func scriptURL() string {
	sum := sha256.Sum256(Script)
	return "/site.js?v=" + hex.EncodeToString(sum[:8])
}

var (
	indexTemplate           = parsePage("index")
	startTemplate           = parsePage("start")
	emailAddressTemplate    = parsePage("email-address")
	oneTimePasswordTemplate = parsePage("one-time-password")
	consentTemplate         = parsePage("consent")
	accountTemplate         = parsePage("account")
	errorTemplate           = parsePage("error")
	storiesTemplate         = parsePage("stories")
	mascotTemplate          = parsePage("mascot")
	termsTemplate           = parsePage("terms")
	privacyTemplate         = parsePage("privacy")
	faviconTemplate         = parsePage("favicon")
)

type head struct {
	Title       string
	OGTitle     string
	Description string
	URL         string
	Image       string
	Robots      string
}

type pageData struct {
	Head     head
	Data     any
	SignedIn bool
}

type Route struct {
	BaseURL string
	Path    string
	Robots  string
}

type newHeadOptions struct {
	route       Route
	title       string
	ogTitle     string
	description string
}

func newHead(in newHeadOptions) head {
	return head{
		Title:       in.title,
		OGTitle:     in.ogTitle,
		Description: in.description,
		URL:         in.route.BaseURL + in.route.Path,
		Image:       in.route.BaseURL + "/og-image.png",
		Robots:      in.route.Robots,
	}
}

func renderPage(t *template.Template, h head, data any) ([]byte, error) {
	return executePage(t, pageData{Head: h, Data: data})
}

func renderSignedInPage(
	t *template.Template, h head, data any,
) ([]byte, error) {
	return executePage(t, pageData{Head: h, Data: data, SignedIn: true})
}

func executePage(t *template.Template, page pageData) ([]byte, error) {
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "page", page); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

type StartPage struct {
	ClaudeInstallURL string
	ServerURL        string
	Prompt           string
	StudyPrompt      string
}

func RenderIndex(route Route) ([]byte, error) {
	return renderPage(indexTemplate, newHead(newHeadOptions{
		route:   route,
		title:   "Knowlark",
		ogTitle: "Walk into the exam knowing you'll pass",
		description: "This MCP turns your AI into a personal tutor, " +
			"resurfacing knowledge just before you forget. Study less. " +
			"Remember more.",
	}), nil)
}

func RenderStart(route Route) ([]byte, error) {
	return renderPage(startTemplate, newHead(newHeadOptions{
		route:       route,
		title:       "Quick start guide — Knowlark",
		ogTitle:     "Quick start guide — Knowlark",
		description: "Connect your AI to Knowlark and start studying.",
	}), StartPage{
		ClaudeInstallURL: "https://claude.ai/customize/connectors" +
			"?modal=add-custom-connector&connectorName=Knowlark" +
			"&connectorUrl=https%3A%2F%2Fknowlark.com%2Fmcp",
		ServerURL:   route.BaseURL + "/mcp",
		Prompt:      "Add this MCP server: " + route.BaseURL + "/mcp",
		StudyPrompt: "Help me study for the AWS CCP exam with Knowlark",
	})
}

func RenderTerms(route Route) ([]byte, error) {
	return renderPage(termsTemplate, newHead(newHeadOptions{
		route:       route,
		title:       "Terms — Knowlark",
		ogTitle:     "Terms — Knowlark",
		description: "The terms of service for Knowlark.",
	}), nil)
}

func RenderPrivacy(route Route) ([]byte, error) {
	return renderPage(privacyTemplate, newHead(newHeadOptions{
		route:       route,
		title:       "Privacy — Knowlark",
		ogTitle:     "Privacy — Knowlark",
		description: "How Knowlark collects, stores, and deletes your data.",
	}), nil)
}

type ProofOfWork struct {
	Challenge string
	Nonce     string
	Bits      int
}

type EmailAddressPage struct {
	Next        string
	ProofOfWork ProofOfWork
}

func RenderEmailAddress(
	route Route, in EmailAddressPage,
) ([]byte, error) {
	return renderPage(emailAddressTemplate, newHead(newHeadOptions{
		route:       route,
		title:       "Sign in — Knowlark",
		ogTitle:     "Sign in — Knowlark",
		description: "Sign in to Knowlark.",
	}), in)
}

type OneTimePasswordPage struct {
	EmailAddress string
	Next         string
	Request      string
	Message      string
	ProofOfWork  ProofOfWork
}

func RenderOneTimePassword(
	route Route, in OneTimePasswordPage,
) ([]byte, error) {
	return renderPage(oneTimePasswordTemplate, newHead(newHeadOptions{
		route:       route,
		title:       "One-time password — Knowlark",
		ogTitle:     "One-time password — Knowlark",
		description: "Enter the one-time password we emailed to you.",
	}), in)
}

type ConsentPage struct {
	Client   string
	ClientId string
	Redirect string
	Request  string
}

func RenderConsent(route Route, in ConsentPage) ([]byte, error) {
	return renderSignedInPage(consentTemplate, newHead(newHeadOptions{
		route:       route,
		title:       "Authorize " + in.Client + " — Knowlark",
		ogTitle:     "Authorize " + in.Client + " — Knowlark",
		description: "Let an AI client use your Knowlark account.",
	}), in)
}

type AccountPage struct {
	EmailAddress string
}

func RenderAccount(route Route, in AccountPage) ([]byte, error) {
	return renderSignedInPage(accountTemplate, newHead(newHeadOptions{
		route:       route,
		title:       "Your account — Knowlark",
		ogTitle:     "Your account — Knowlark",
		description: "The email address your Knowlark account uses.",
	}), in)
}

type ErrorPage struct {
	Message string
}

func RenderError(route Route, in ErrorPage) ([]byte, error) {
	return renderPage(errorTemplate, newHead(newHeadOptions{
		route:       route,
		title:       "Error — Knowlark",
		ogTitle:     "Error — Knowlark",
		description: "Knowlark could not serve this page.",
	}), in)
}

func RenderMascot(route Route) ([]byte, error) {
	return renderPage(mascotTemplate, newHead(newHeadOptions{
		route:       route,
		title:       "Mascot — Knowlark",
		ogTitle:     "Mascot — Knowlark",
		description: "The lark that Knowlark uses as a mascot.",
	}), nil)
}

func RenderFavicon(route Route) ([]byte, error) {
	return renderPage(faviconTemplate, newHead(newHeadOptions{
		route:       route,
		title:       "Favicon — Knowlark",
		ogTitle:     "Favicon — Knowlark",
		description: "The icons a browser tab and a phone home screen show.",
	}), nil)
}
