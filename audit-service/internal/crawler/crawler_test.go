package crawler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/paranietharan/seo-audit-tool/audit-service/internal/scraper"
)

type muxRoundTripper struct {
	handler http.Handler
}

func (m *muxRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	m.handler.ServeHTTP(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

type mockPageScraper struct {
	client *http.Client
}

func (m *mockPageScraper) Scrape(ctx context.Context, targetURL string) (*scraper.ScrapeResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	finalURL := targetURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	var chain []scraper.RedirectHop
	if finalURL != targetURL {
		chain = []scraper.RedirectHop{{URL: targetURL, StatusCode: http.StatusMovedPermanently}}
	}

	return scraper.ParseHTML(string(body), targetURL, scraper.PageMeta{
		StatusCode:    resp.StatusCode,
		FinalURL:      finalURL,
		RedirectChain: chain,
		XRobotsTag:    resp.Header.Get("X-Robots-Tag"),
		PageLoadMs:    120,
		TTFBMs:        30,
	})
}

func newTestSiteHandler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "User-agent: *\nDisallow: /admin\nAllow: /admin/public\nSitemap: https://example.test/sitemap.xml\n")
	})

	mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<urlset>
  <url><loc>https://example.test/</loc></url>
  <url><loc>https://example.test/page-a</loc></url>
  <url><loc>https://example.test/page-b</loc></url>
</urlset>`)
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `<!doctype html><html><head>
			<title>Home Page</title>
			<meta name="description" content="Home description">
			<link rel="canonical" href="https://example.test/">
		</head><body>
			<h1>Home</h1>
			<a href="/page-a#top">Page A</a>
			<a href="/page-b?utm_source=newsletter">Page B</a>
			<a href="/noindex-page">Noindex</a>
			<a href="/admin">Admin Disallowed</a>
			<a href="/missing-404">Broken Link</a>
			<a href="/brochure.pdf">PDF Asset</a>
		</body></html>`)
	})

	mux.HandleFunc("/page-a", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `<!doctype html><html><head>
			<title>Shared Duplicate Title</title>
			<meta name="description" content="Shared Meta Description">
		</head><body><h1>Page A</h1><a href="/extra-1">Extra 1</a></body></html>`)
	})

	mux.HandleFunc("/page-b", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `<!doctype html><html><head>
			<title>Shared Duplicate Title</title>
			<meta name="description" content="Shared Meta Description">
			<link rel="canonical" href="https://example.test/page-b">
		</head><body><h1>Page B</h1><img src="/a.png"></body></html>`)
	})

	mux.HandleFunc("/noindex-page", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `<!doctype html><html><head>
			<title>Noindex Page</title>
			<meta name="robots" content="noindex, nofollow">
		</head><body><h1>Private</h1></body></html>`)
	})

	mux.HandleFunc("/admin", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Admin</title></head><body><h1>Admin</h1></body></html>`)
	})

	mux.HandleFunc("/extra-1", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Extra 1</title></head><body><h1>Extra 1</h1></body></html>`)
	})

	mux.HandleFunc("/brochure.pdf", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	return mux
}

func TestCrawlerBFSBoundsRobotsDuplicatesAndBrokenLinks(t *testing.T) {
	httpClient := &http.Client{Transport: &muxRoundTripper{handler: newTestSiteHandler()}}
	crawler := NewCrawler(&mockPageScraper{client: httpClient}, httpClient)
	crawler.SetPolitenessDelay(0)

	var (
		mu     sync.Mutex
		stages []ProgressEvent
	)

	res, err := crawler.Crawl(context.Background(), "https://example.test", 5, func(ev ProgressEvent) {
		mu.Lock()
		stages = append(stages, ev)
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("Crawl failed: %v", err)
	}

	if res.Summary.PagesCrawled != 5 {
		t.Fatalf("expected PagesCrawled=5 (capped by maxPages), got %d", res.Summary.PagesCrawled)
	}
	if !res.Summary.Robots.Found {
		t.Fatal("expected robots.txt to be detected")
	}
	if !res.Summary.Sitemap.Found || res.Summary.Sitemap.URLCount != 3 {
		t.Fatalf("expected sitemap with 3 URLs, got %+v", res.Summary.Sitemap)
	}

	for _, p := range res.Pages {
		if strings.HasSuffix(p.URL, "/admin") || strings.HasSuffix(p.URL, "/brochure.pdf") {
			t.Fatalf("crawler should have skipped %s", p.URL)
		}
	}

	if len(res.Summary.DuplicateTitles) != 1 || res.Summary.DuplicateTitles[0].Value != "Shared Duplicate Title" {
		t.Fatalf("expected duplicate title group, got %+v", res.Summary.DuplicateTitles)
	}
	if len(res.Summary.DuplicateMetaDescriptions) != 1 || res.Summary.DuplicateMetaDescriptions[0].Value != "Shared Meta Description" {
		t.Fatalf("expected duplicate meta description group, got %+v", res.Summary.DuplicateMetaDescriptions)
	}
	if len(res.Summary.NoindexPages) != 1 || !strings.HasSuffix(res.Summary.NoindexPages[0], "/noindex-page") {
		t.Fatalf("expected /noindex-page flagged, got %+v", res.Summary.NoindexPages)
	}
	if len(res.Summary.BrokenLinks) != 1 || res.Summary.BrokenLinks[0].StatusCode != 404 {
		t.Fatalf("expected 1 broken 404 link, got %+v", res.Summary.BrokenLinks)
	}
	if res.Summary.TotalMissingAlt != 1 {
		t.Fatalf("expected TotalMissingAlt=1, got %d", res.Summary.TotalMissingAlt)
	}

	// Ensure progress callbacks fired across stages
	if len(stages) < 4 {
		t.Fatalf("expected multiple progress events, got %+v", stages)
	}

	// Ensure non-nil slices serialize cleanly
	raw, err := json.Marshal(res.Summary)
	if err != nil {
		t.Fatalf("Marshal SiteSummary: %v", err)
	}
	if strings.Contains(string(raw), ":null") {
		t.Fatalf("SiteSummary JSON should not contain null slices: %s", string(raw))
	}
}

func TestRobotsIsAllowedPrecedence(t *testing.T) {
	info := RobotsInfo{
		Found:           true,
		DisallowedPaths: []string{"/admin"},
		AllowedPaths:    []string{"/admin/public"},
	}
	if info.IsAllowed("/admin/users") {
		t.Error("expected /admin/users to be disallowed")
	}
	if !info.IsAllowed("/admin/public/docs") {
		t.Error("expected longer Allow rule /admin/public to permit /admin/public/docs")
	}
	if !info.IsAllowed("/pricing") {
		t.Error("expected /pricing to be allowed")
	}
}

func TestCanonicalizeCrawlURL(t *testing.T) {
	got, err := CanonicalizeCrawlURL("HTTPS://Example.COM:443/blog/?utm_source=x&id=2#section")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "https://example.com/blog?id=2" {
		t.Fatalf("unexpected canonical URL: %s", got)
	}
}
