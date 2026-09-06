package site

import (
	"bytes"
	_ "embed"
	"encoding/xml"
	"strings"
	"text/template"
	"time"
)

//go:embed llms.txt
var largeLanguageModelGuide string

var largeLanguageModelTemplate = template.Must(
	template.New("llms").Parse(largeLanguageModelGuide),
)

var indexablePaths = []string{"/", "/start", "/terms", "/privacy"}

var crawlablePaths = []string{
	"/.well-known/security.txt",
	"/apple-touch-icon.png",
	"/author-photo.webp",
	"/favicon.ico",
	"/icon.svg",
	"/inter.woff2",
	"/llms.txt",
	"/og-image.png",
	"/screenshots/",
	"/sitemap.xml",
}

func RenderRobots(baseURL string, enableIndexing bool) []byte {
	var b strings.Builder
	b.WriteString("User-agent: *\n")
	if !enableIndexing {
		b.WriteString("Disallow: /\n")
		return []byte(b.String())
	}
	for _, path := range indexablePaths {
		if path == "/" {
			b.WriteString("Allow: /$\n")
			continue
		}
		b.WriteString("Allow: " + path + "\n")
	}
	for _, path := range crawlablePaths {
		b.WriteString("Allow: " + path + "\n")
	}
	b.WriteString("Disallow: /\n")
	b.WriteString("\nSitemap: " + baseURL + "/sitemap.xml\n")
	return []byte(b.String())
}

type sitemapLocation struct {
	Loc string `xml:"loc"`
}

type sitemapURLSet struct {
	XMLName   xml.Name          `xml:"urlset"`
	Namespace string            `xml:"xmlns,attr"`
	Locations []sitemapLocation `xml:"url"`
}

func RenderSitemap(baseURL string, enableIndexing bool) ([]byte, error) {
	set := sitemapURLSet{
		Namespace: "http://www.sitemaps.org/schemas/sitemap/0.9",
	}
	if enableIndexing {
		for _, path := range indexablePaths {
			set.Locations = append(
				set.Locations, sitemapLocation{Loc: baseURL + path},
			)
		}
	}
	body, err := xml.MarshalIndent(set, "", "  ")
	if err != nil {
		return nil, err
	}
	return []byte(xml.Header + string(body) + "\n"), nil
}

func RenderSecurityText(baseURL string, expires time.Time) []byte {
	fields := []string{
		"Contact: mailto:info@knowlark.com",
		"Expires: " + expires.UTC().Format(time.RFC3339),
		"Preferred-Languages: en",
		"Canonical: " + baseURL + "/.well-known/security.txt",
	}
	return []byte(strings.Join(fields, "\n") + "\n")
}

func RenderLargeLanguageModelGuide(baseURL string) ([]byte, error) {
	var buf bytes.Buffer
	data := struct{ BaseURL string }{BaseURL: baseURL}
	if err := largeLanguageModelTemplate.Execute(&buf, data); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
