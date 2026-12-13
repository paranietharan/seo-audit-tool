package crawler

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/paranietharan/seo-audit-tool/audit-service/internal/scraper"
)

const (
	defaultMaxPages = 10
	hardMaxPages    = 25
)

var nonHTMLAssetExts = map[string]struct{}{
	".pdf": {}, ".png": {}, ".jpg": {}, ".jpeg": {}, ".gif": {},
	".svg": {}, ".webp": {}, ".ico": {}, ".zip": {}, ".tar": {},
	".gz": {}, ".css": {}, ".js": {}, ".json": {}, ".xml": {},
	".mp4": {}, ".mp3": {}, ".woff": {}, ".woff2": {}, ".ttf": {},
	".eot": {}, ".avif": {},
}

var trackingQueryParams = map[string]struct{}{
	"fbclid": {},
	"gclid":  {},
	"mc_cid": {},
	"mc_eid": {},
	"_ga":    {},
	"_gl":    {},
}

// PageScraper abstracts headless page scraping for crawler unit testing.
type PageScraper interface {
	Scrape(ctx context.Context, targetURL string) (*scraper.ScrapeResult, error)
}

// DuplicateGroup lists multiple pages sharing the same title or meta description.
type DuplicateGroup struct {
	Value string   `json:"value"`
	Pages []string `json:"pages"`
}

// PageRedirectChain captures redirect hops observed for a specific page URL.
type PageRedirectChain struct {
	URL      string                `json:"url"`
	FinalURL string                `json:"final_url"`
	Hops     []scraper.RedirectHop `json:"hops"`
}

// SiteSummary aggregates site-wide technical SEO metrics across crawled pages.
type SiteSummary struct {
	SeedURL                   string              `json:"seed_url"`
	FinalSeedURL              string              `json:"final_seed_url"`
	PagesCrawled              int                 `json:"pages_crawled"`
	Robots                    RobotsInfo          `json:"robots"`
	Sitemap                   SitemapInfo         `json:"sitemap"`
	BrokenLinks               []BrokenLink        `json:"broken_links"`
	DuplicateTitles           []DuplicateGroup    `json:"duplicate_titles"`
	DuplicateMetaDescriptions []DuplicateGroup    `json:"duplicate_meta_descriptions"`
	NoindexPages              []string            `json:"noindex_pages"`
	MissingCanonicalPages     []string            `json:"missing_canonical_pages"`
	RedirectChains            []PageRedirectChain `json:"redirect_chains"`
	AvgLoadMs                 int64               `json:"avg_load_ms"`
	AvgTTFBMs                 int64               `json:"avg_ttfb_ms"`
	TotalMissingAlt           int                 `json:"total_missing_alt"`
}

// CrawlResult wraps the site-wide summary and individual page scrape results.
type CrawlResult struct {
	Summary SiteSummary             `json:"summary"`
	Pages   []*scraper.ScrapeResult `json:"pages"`
}

// ProgressEvent reports incremental crawling stages for SSE consumers.
type ProgressEvent struct {
	Stage        string `json:"stage"`
	ProgressPct  int    `json:"progress_pct"`
	PagesCrawled int    `json:"pages_crawled"`
	MaxPages     int    `json:"max_pages"`
	CurrentURL   string `json:"current_url,omitempty"`
}

// Crawler performs bounded BFS technical SEO audits across an origin.
type Crawler struct {
	scraper         PageScraper
	httpClient      *http.Client
	politenessDelay time.Duration
}

// NewCrawler constructs a Crawler backed by a PageScraper and SSRF-safe HTTP client.
func NewCrawler(pageScraper PageScraper, httpClient *http.Client) *Crawler {
	if httpClient == nil {
		httpClient = scraper.NewPublicHTTPClient(8*time.Second, scraper.NewPublicTransport())
	}
	return &Crawler{
		scraper:         pageScraper,
		httpClient:      httpClient,
		politenessDelay: 150 * time.Millisecond,
	}
}

// SetPolitenessDelay overrides the per-host delay between page requests (useful in tests).
func (c *Crawler) SetPolitenessDelay(delay time.Duration) {
	c.politenessDelay = delay
}

// CanonicalizeCrawlURL normalizes URLs for BFS deduplication by stripping fragments and tracking params.
func CanonicalizeCrawlURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty URL", scraper.ErrInvalidURL)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %v", scraper.ErrInvalidURL, err)
	}

	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = normalizeOriginHost(parsed.Scheme, parsed.Host)
	parsed.Fragment = ""

	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("%w: unsupported scheme %q", scraper.ErrInvalidURL, parsed.Scheme)
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("%w: empty host", scraper.ErrInvalidURL)
	}

	if parsed.Path == "" {
		parsed.Path = "/"
	} else if len(parsed.Path) > 1 {
		parsed.Path = strings.TrimRight(parsed.Path, "/")
		if parsed.Path == "" {
			parsed.Path = "/"
		}
	}

	q := parsed.Query()
	for key := range q {
		lowerKey := strings.ToLower(key)
		if strings.HasPrefix(lowerKey, "utm_") {
			q.Del(key)
			continue
		}
		if _, tracked := trackingQueryParams[lowerKey]; tracked {
			q.Del(key)
		}
	}
	parsed.RawQuery = q.Encode()
	return parsed.String(), nil
}

func normalizeOriginHost(scheme, host string) string {
	host = strings.ToLower(host)
	if scheme == "http" {
		return strings.TrimSuffix(host, ":80")
	}
	if scheme == "https" {
		return strings.TrimSuffix(host, ":443")
	}
	return host
}

// Crawl executes a bounded BFS site crawl starting at seedURL up to maxPages.
func (c *Crawler) Crawl(
	ctx context.Context,
	seedURL string,
	maxPages int,
	onProgress func(ProgressEvent),
) (*CrawlResult, error) {
	if maxPages <= 0 {
		maxPages = defaultMaxPages
	}
	if maxPages > hardMaxPages {
		maxPages = hardMaxPages
	}

	canonicalSeed, err := CanonicalizeCrawlURL(seedURL)
	if err != nil {
		return nil, err
	}

	emitProgress(onProgress, ProgressEvent{
		Stage:       "robots_and_sitemap",
		ProgressPct: 10,
		MaxPages:    maxPages,
		CurrentURL:  canonicalSeed,
	})

	robots, sitemap := FetchRobotsAndSitemap(ctx, c.httpClient, canonicalSeed)

	effectiveDelay := c.politenessDelay
	if robotsDelay := time.Duration(robots.CrawlDelayMs) * time.Millisecond; robotsDelay > effectiveDelay {
		effectiveDelay = robotsDelay
	}
	pacer := &hostPacer{delay: effectiveDelay}

	emitProgress(onProgress, ProgressEvent{
		Stage:       "crawling_pages",
		ProgressPct: 15,
		MaxPages:    maxPages,
		CurrentURL:  canonicalSeed,
	})

	// Scrape seed page first to learn final post-redirect origin before expanding BFS.
	seedPage, err := c.scraper.Scrape(ctx, canonicalSeed)
	if err != nil {
		return nil, err
	}

	pages := []*scraper.ScrapeResult{seedPage}
	visited := map[string]struct{}{canonicalSeed: {}}
	if seedPage.FinalURL != "" {
		if canonFinal, canonErr := CanonicalizeCrawlURL(seedPage.FinalURL); canonErr == nil {
			visited[canonFinal] = struct{}{}
		}
	}

	emitProgress(onProgress, ProgressEvent{
		Stage:        "crawling_pages",
		ProgressPct:  crawlStagePct(len(pages), maxPages),
		PagesCrawled: len(pages),
		MaxPages:     maxPages,
		CurrentURL:   seedPage.FinalURL,
	})

	originBase := canonicalSeed
	if seedPage.FinalURL != "" {
		originBase = seedPage.FinalURL
	}
	originParsed, _ := url.Parse(originBase)

	var queue []string
	enqueueLinks := func(links []scraper.Link) {
		for _, link := range links {
			canon, canonErr := CanonicalizeCrawlURL(link.Href)
			if canonErr != nil {
				continue
			}
			if _, seen := visited[canon]; seen {
				continue
			}
			u, _ := url.Parse(canon)
			if !sameOriginHost(u, originParsed) || isNonHTMLAsset(u.Path) {
				continue
			}
			if !robots.IsAllowed(u.Path) {
				continue
			}
			visited[canon] = struct{}{}
			queue = append(queue, canon)
		}
	}
	enqueueLinks(seedPage.InternalLinks)

	workerCap := min(maxPages, 3)
	for len(pages) < maxPages && len(queue) > 0 && ctx.Err() == nil {
		remaining := maxPages - len(pages)
		batchSize := min(workerCap, min(remaining, len(queue)))
		batch := queue[:batchSize]
		queue = queue[batchSize:]

		results := c.scrapeBatch(ctx, batch, pacer)
		for _, page := range results {
			if page == nil {
				continue
			}
			pages = append(pages, page)
			emitProgress(onProgress, ProgressEvent{
				Stage:        "crawling_pages",
				ProgressPct:  crawlStagePct(len(pages), maxPages),
				PagesCrawled: len(pages),
				MaxPages:     maxPages,
				CurrentURL:   page.URL,
			})
			if len(pages) < maxPages {
				enqueueLinks(page.InternalLinks)
			}
		}
	}

	emitProgress(onProgress, ProgressEvent{
		Stage:        "checking_links",
		ProgressPct:  75,
		PagesCrawled: len(pages),
		MaxPages:     maxPages,
	})

	linksBySource := make(map[string][]string, len(pages))
	for _, p := range pages {
		src := p.FinalURL
		if src == "" {
			src = p.URL
		}
		targets := make([]string, 0, len(p.InternalLinks)+len(p.ExternalLinks))
		for _, l := range p.InternalLinks {
			targets = append(targets, l.Href)
		}
		for _, l := range p.ExternalLinks {
			targets = append(targets, l.Href)
		}
		linksBySource[src] = targets
	}

	brokenLinks := CheckLinks(ctx, c.httpClient, linksBySource, 100, 8)

	emitProgress(onProgress, ProgressEvent{
		Stage:        "aggregating",
		ProgressPct:  90,
		PagesCrawled: len(pages),
		MaxPages:     maxPages,
	})

	summary := buildSiteSummary(canonicalSeed, seedPage.FinalURL, robots, sitemap, pages, brokenLinks)
	return &CrawlResult{
		Summary: summary,
		Pages:   pages,
	}, nil
}

func (c *Crawler) scrapeBatch(ctx context.Context, urls []string, pacer *hostPacer) []*scraper.ScrapeResult {
	results := make([]*scraper.ScrapeResult, len(urls))
	var wg sync.WaitGroup
	for idx, target := range urls {
		wg.Add(1)
		go func(i int, u string) {
			defer wg.Done()
			if err := pacer.Wait(ctx); err != nil {
				return
			}
			res, err := c.scraper.Scrape(ctx, u)
			if err != nil {
				return
			}
			results[i] = res
		}(idx, target)
	}
	wg.Wait()
	return results
}

func buildSiteSummary(
	seedURL string,
	finalSeedURL string,
	robots RobotsInfo,
	sitemap SitemapInfo,
	pages []*scraper.ScrapeResult,
	brokenLinks []BrokenLink,
) SiteSummary {
	if finalSeedURL == "" {
		finalSeedURL = seedURL
	}
	if brokenLinks == nil {
		brokenLinks = make([]BrokenLink, 0)
	}

	titlePages := make(map[string][]string)
	metaPages := make(map[string][]string)
	noindexPages := make([]string, 0)
	missingCanonicalPages := make([]string, 0)
	redirectChains := make([]PageRedirectChain, 0)

	var totalLoadMs, totalTTFBMs int64
	totalMissingAlt := 0

	for _, p := range pages {
		pageURL := p.FinalURL
		if pageURL == "" {
			pageURL = p.URL
		}
		if t := strings.TrimSpace(p.Title); t != "" {
			titlePages[t] = append(titlePages[t], pageURL)
		}
		if m := strings.TrimSpace(p.MetaDescription); m != "" {
			metaPages[m] = append(metaPages[m], pageURL)
		}
		if hasNoindex(p.RobotsMeta) || hasNoindex(p.XRobotsTag) {
			noindexPages = append(noindexPages, pageURL)
		}
		if strings.TrimSpace(p.CanonicalURL) == "" {
			missingCanonicalPages = append(missingCanonicalPages, pageURL)
		}
		if len(p.RedirectChain) > 0 {
			redirectChains = append(redirectChains, PageRedirectChain{
				URL:      p.URL,
				FinalURL: p.FinalURL,
				Hops:     p.RedirectChain,
			})
		}
		totalLoadMs += p.PageLoadMs
		totalTTFBMs += p.TTFBMs
		totalMissingAlt += len(p.ImagesMissingAlt)
	}

	var avgLoadMs, avgTTFBMs int64
	if len(pages) > 0 {
		avgLoadMs = totalLoadMs / int64(len(pages))
		avgTTFBMs = totalTTFBMs / int64(len(pages))
	}

	return SiteSummary{
		SeedURL:                   seedURL,
		FinalSeedURL:              finalSeedURL,
		PagesCrawled:              len(pages),
		Robots:                    robots,
		Sitemap:                   sitemap,
		BrokenLinks:               brokenLinks,
		DuplicateTitles:           collectDuplicates(titlePages),
		DuplicateMetaDescriptions: collectDuplicates(metaPages),
		NoindexPages:              noindexPages,
		MissingCanonicalPages:     missingCanonicalPages,
		RedirectChains:            redirectChains,
		AvgLoadMs:                 avgLoadMs,
		AvgTTFBMs:                 avgTTFBMs,
		TotalMissingAlt:           totalMissingAlt,
	}
}

func collectDuplicates(groups map[string][]string) []DuplicateGroup {
	dups := make([]DuplicateGroup, 0)
	for value, urls := range groups {
		if len(urls) > 1 {
			sortedURLs := append([]string(nil), urls...)
			sort.Strings(sortedURLs)
			dups = append(dups, DuplicateGroup{
				Value: value,
				Pages: sortedURLs,
			})
		}
	}
	sort.Slice(dups, func(i, j int) bool {
		return dups[i].Value < dups[j].Value
	})
	return dups
}

func hasNoindex(directive string) bool {
	return strings.Contains(strings.ToLower(directive), "noindex")
}

func sameOriginHost(candidate, origin *url.URL) bool {
	if candidate == nil || origin == nil {
		return false
	}
	return normalizeOriginHost(candidate.Scheme, candidate.Host) == normalizeOriginHost(origin.Scheme, origin.Host)
}

func isNonHTMLAsset(urlPath string) bool {
	ext := strings.ToLower(path.Ext(urlPath))
	if ext == "" {
		return false
	}
	_, isAsset := nonHTMLAssetExts[ext]
	return isAsset
}

func crawlStagePct(crawled, maxPages int) int {
	if maxPages <= 0 {
		return 70
	}
	pct := 15 + (55*crawled)/maxPages
	if pct > 70 {
		return 70
	}
	return pct
}

func emitProgress(fn func(ProgressEvent), ev ProgressEvent) {
	if fn != nil {
		fn(ev)
	}
}

type hostPacer struct {
	mu          sync.Mutex
	delay       time.Duration
	nextAllowed time.Time
}

func (p *hostPacer) Wait(ctx context.Context) error {
	if p.delay <= 0 {
		return ctx.Err()
	}
	p.mu.Lock()
	now := time.Now()
	if now.Before(p.nextAllowed) {
		waitUntil := p.nextAllowed
		p.nextAllowed = waitUntil.Add(p.delay)
		p.mu.Unlock()

		timer := time.NewTimer(time.Until(waitUntil))
		defer timer.Stop()
		select {
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	p.nextAllowed = now.Add(p.delay)
	p.mu.Unlock()
	return nil
}
