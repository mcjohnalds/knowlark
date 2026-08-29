package site

import (
	"strings"
	"testing"
	"time"
)

func TestRobotsLetsCrawlersReadEveryPublicPage(t *testing.T) {
	robots := string(RenderRobots(testBaseURL, true))
	for _, line := range []string{
		"User-agent: *\n",
		"Allow: /$\n",
		"Allow: /terms\n",
		"Allow: /privacy\n",
	} {
		if !strings.Contains(robots, line) {
			t.Errorf("robots.txt has no %q", line)
		}
	}
}

func TestRobotsLetsCrawlersReadTheOpenGraphImage(t *testing.T) {
	robots := string(RenderRobots(testBaseURL, true))
	if !strings.Contains(robots, "Allow: /og-image.png\n") {
		t.Error("robots.txt blocks the Open Graph image")
	}
}

func TestRobotsLetsCrawlersReadTheSitemapAndTheGuide(t *testing.T) {
	robots := string(RenderRobots(testBaseURL, true))
	for _, line := range []string{
		"Allow: /sitemap.xml\n",
		"Allow: /llms.txt\n",
	} {
		if !strings.Contains(robots, line) {
			t.Errorf("robots.txt has no %q", line)
		}
	}
}

func TestRobotsBlocksEveryOtherPath(t *testing.T) {
	robots := string(RenderRobots(testBaseURL, true))
	if !strings.Contains(robots, "Disallow: /\n") {
		t.Fatal("robots.txt has no Disallow: /")
	}
	for _, path := range []string{
		"/authorize", "/consent", "/sign-in", "/sign-out", "/mcp", "/stories",
		"/token",
	} {
		if strings.Contains(robots, "Allow: "+path) {
			t.Errorf("robots.txt allows %s", path)
		}
	}
}

func TestRobotsPointsAtTheSitemap(t *testing.T) {
	robots := string(RenderRobots(testBaseURL, true))
	want := "Sitemap: " + testBaseURL + "/sitemap.xml\n"
	if !strings.Contains(robots, want) {
		t.Errorf("robots.txt has no %q", want)
	}
}

func TestRobotsBlocksEveryPathWhenIndexingIsOff(t *testing.T) {
	robots := string(RenderRobots(testBaseURL, false))
	if robots != "User-agent: *\nDisallow: /\n" {
		t.Errorf("robots.txt = %q", robots)
	}
}

func TestSitemapListsEveryPublicPage(t *testing.T) {
	sitemap, err := RenderSitemap(testBaseURL, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"<loc>" + testBaseURL + "/</loc>",
		"<loc>" + testBaseURL + "/terms</loc>",
		"<loc>" + testBaseURL + "/privacy</loc>",
	} {
		if !strings.Contains(string(sitemap), line) {
			t.Errorf("the sitemap has no %q", line)
		}
	}
}

func TestSitemapUsesTheSitemapSchema(t *testing.T) {
	sitemap, err := RenderSitemap(testBaseURL, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		`<?xml version="1.0" encoding="UTF-8"?>`,
		`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`,
		"</urlset>",
	} {
		if !strings.Contains(string(sitemap), line) {
			t.Errorf("the sitemap has no %q", line)
		}
	}
}

func TestSitemapLeavesOutPrivatePages(t *testing.T) {
	sitemap, err := RenderSitemap(testBaseURL, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/sign-in", "/mcp", "/stories"} {
		if strings.Contains(string(sitemap), testBaseURL+path) {
			t.Errorf("the sitemap lists %s", path)
		}
	}
}

func TestSitemapIsEmptyWhenIndexingIsOff(t *testing.T) {
	sitemap, err := RenderSitemap(testBaseURL, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sitemap), "<loc>") {
		t.Errorf("the sitemap lists a page: %s", sitemap)
	}
}

func TestSecurityTextTellsResearchersWhoToContact(t *testing.T) {
	expires := time.Date(2027, 2, 25, 10, 0, 0, 0, time.UTC)
	text := string(RenderSecurityText(testBaseURL, expires))
	want := "Contact: mailto:info@knowlark.com\n"
	if !strings.Contains(text, want) {
		t.Errorf("security.txt has no %q", want)
	}
}

func TestSecurityTextExpires(t *testing.T) {
	expires := time.Date(2027, 2, 25, 10, 0, 0, 0, time.UTC)
	text := string(RenderSecurityText(testBaseURL, expires))
	want := "Expires: 2027-02-25T10:00:00Z\n"
	if !strings.Contains(text, want) {
		t.Errorf("security.txt has no %q", want)
	}
}

func TestSecurityTextNamesItsOwnLocation(t *testing.T) {
	expires := time.Date(2027, 2, 25, 10, 0, 0, 0, time.UTC)
	text := string(RenderSecurityText(testBaseURL, expires))
	want := "Canonical: " + testBaseURL + "/.well-known/security.txt\n"
	if !strings.Contains(text, want) {
		t.Errorf("security.txt has no %q", want)
	}
}

func TestGuideNamesTheMCPServer(t *testing.T) {
	guide, err := RenderLargeLanguageModelGuide(testBaseURL)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"# Knowlark\n",
		"MCP server at " + testBaseURL + "/mcp",
	} {
		if !strings.Contains(string(guide), line) {
			t.Errorf("llms.txt has no %q", line)
		}
	}
}

func TestGuideFillsInEveryPlaceholder(t *testing.T) {
	guide, err := RenderLargeLanguageModelGuide(testBaseURL)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(guide), "{{") {
		t.Error("llms.txt still has a template placeholder")
	}
}
