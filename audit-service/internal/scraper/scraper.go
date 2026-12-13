package scraper

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
)

// Link represents an anchor tag extracted from a crawled document.
type Link struct {
	Href string `json:"href"`
	Text string `json:"text"`
}

// RedirectHop records a single HTTP redirect observed during navigation.
type RedirectHop struct {
	URL        string `json:"url"`
	StatusCode int    `json:"status_code"`
}

// PageMeta captures transport- and CDP-level metadata gathered while loading a page.
type PageMeta struct {
	StatusCode         int
	FinalURL           string
	RedirectChain      []RedirectHop
	XRobotsTag         string
	PageLoadMs         int64
	TTFBMs             int64
	DOMContentLoadedMs int64
	FCPMs              int64
	TransferBytes      int64
}

// ScrapeResult contains all extracted technical SEO metrics for a single page.
type ScrapeResult struct {
	URL                string        `json:"url"`
	FinalURL           string        `json:"final_url"`
	RedirectChain      []RedirectHop `json:"redirect_chain"`
	Title              string        `json:"title"`
	MetaDescription    string        `json:"meta_description"`
	MetaKeywords       string        `json:"meta_keywords"`
	CanonicalURL       string        `json:"canonical_url"`
	RobotsMeta         string        `json:"robots_meta"`
	XRobotsTag         string        `json:"x_robots_tag"`
	ViewportMeta       string        `json:"viewport_meta"`
	FaviconURL         string        `json:"favicon_url"`
	OGTitle            string        `json:"og_title"`
	OGDescription      string        `json:"og_description"`
	OGImage            string        `json:"og_image"`
	TwitterCard        string        `json:"twitter_card"`
	TwitterTitle       string        `json:"twitter_title"`
	TwitterImage       string        `json:"twitter_image"`
	H1Count            int           `json:"h1_count"`
	H2Count            int           `json:"h2_count"`
	H3Count            int           `json:"h3_count"`
	H4Count            int           `json:"h4_count"`
	H5Count            int           `json:"h5_count"`
	H6Count            int           `json:"h6_count"`
	HeadingIssues      []string      `json:"heading_issues"`
	InternalLinks      []Link        `json:"internal_links"`
	ExternalLinks      []Link        `json:"external_links"`
	ImagesMissingAlt   []string      `json:"images_missing_alt"`
	ImagesEmptyAlt     []string      `json:"images_empty_alt"`
	WordCount          int           `json:"word_count"`
	PageLoadMs         int64         `json:"page_load_ms"`
	TTFBMs             int64         `json:"ttfb_ms"`
	DOMContentLoadedMs int64         `json:"dom_content_loaded_ms"`
	FCPMs              int64         `json:"fcp_ms"`
	TransferBytes      int64         `json:"transfer_bytes"`
	StatusCode         int           `json:"status_code"`
	HasStructuredData  bool          `json:"has_structured_data"`
}

// Scraper manages a headless Chromium browser pinned behind the SSRF egress proxy.
type Scraper struct {
	binPath    string
	transport  *http.Transport
	proxyURL   string
	closeProxy func()
	launcher   *launcher.Launcher
	browser    *rod.Browser
	semaphore  chan struct{}
	mu         sync.Mutex
}

// NewScraper initializes the SSRF egress proxy and launches headless Chromium.
func NewScraper() (*Scraper, error) {
	return NewScraperWithConfig("", 4)
}

// NewScraperWithConfig initializes a Scraper with an optional Chromium binary path and concurrency cap.
func NewScraperWithConfig(binPath string, maxConcurrentTabs int) (*Scraper, error) {
	if binPath == "" {
		binPath = detectChromiumBinary()
	}
	if maxConcurrentTabs <= 0 {
		maxConcurrentTabs = 4
	}

	transport := NewPublicTransport()
	proxyURL, closeProxy, err := startBrowserProxy(transport)
	if err != nil {
		return nil, err
	}

	s := &Scraper{
		binPath:    binPath,
		transport:  transport,
		proxyURL:   proxyURL,
		closeProxy: closeProxy,
		semaphore:  make(chan struct{}, maxConcurrentTabs),
	}

	if err := s.launchBrowser(); err != nil {
		closeProxy()
		return nil, err
	}

	return s, nil
}

func detectChromiumBinary() string {
	if envPath := strings.TrimSpace(os.Getenv("CHROMIUM_PATH")); envPath != "" {
		return envPath
	}
	for _, path := range []string{
		"/headless-shell/headless-shell",
		"/usr/bin/chromium",
		"/usr/bin/chromium-browser",
		"/usr/bin/google-chrome",
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
	} {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

func (s *Scraper) launchBrowser() error {
	if s.browser != nil {
		_ = s.browser.Close()
		s.browser = nil
	}
	if s.launcher != nil {
		s.launcher.Kill()
		s.launcher.Cleanup()
		s.launcher = nil
	}

	l := launcher.New().
		Proxy(s.proxyURL).
		Set("proxy-bypass-list", "<-loopback>").
		Set("disable-quic").
		Set("force-webrtc-ip-handling-policy", "disable_non_proxied_udp")

	if s.binPath != "" {
		l = l.Bin(s.binPath)
	}
	l = l.NoSandbox(true).
		Set("disable-setuid-sandbox").
		Set("disable-dev-shm-usage").
		Set("disable-gpu").
		Headless(true)

	controlURL, err := l.Launch()
	if err != nil {
		return fmt.Errorf("%w: failed to launch chromium: %v", ErrBrowserUnavailable, err)
	}

	browser := rod.New().ControlURL(controlURL)
	if err := browser.Connect(); err != nil {
		l.Kill()
		l.Cleanup()
		return fmt.Errorf("%w: failed to connect to chromium: %v", ErrBrowserUnavailable, err)
	}

	s.launcher = l
	s.browser = browser
	return nil
}

func (s *Scraper) ensureBrowser(ctx context.Context) (*rod.Browser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.browser != nil {
		pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := s.browser.Context(pingCtx).Version()
		cancel()
		if err == nil {
			return s.browser, nil
		}
	}

	if err := s.launchBrowser(); err != nil {
		return nil, err
	}
	return s.browser, nil
}

func (s *Scraper) relaunchBrowser() (*rod.Browser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.launchBrowser(); err != nil {
		return nil, err
	}
	return s.browser, nil
}

// Healthy verifies that the underlying Chromium browser responds to CDP commands.
func (s *Scraper) Healthy(ctx context.Context) error {
	s.mu.Lock()
	browser := s.browser
	s.mu.Unlock()

	if browser == nil {
		return ErrBrowserUnavailable
	}
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := browser.Context(pingCtx).Version(); err != nil {
		return fmt.Errorf("%w: %v", ErrBrowserUnavailable, err)
	}
	return nil
}

// Transport returns the scraper's SSRF-hardened HTTP transport for reuse by crawler components.
func (s *Scraper) Transport() *http.Transport {
	return s.transport
}

// Close shuts down the Chromium process and egress proxy.
func (s *Scraper) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.browser != nil {
		_ = s.browser.Close()
		s.browser = nil
	}
	if s.launcher != nil {
		s.launcher.Kill()
		s.launcher.Cleanup()
		s.launcher = nil
	}
	if s.closeProxy != nil {
		s.closeProxy()
	}
}

// Scrape loads targetURL in a sandboxed headless tab and extracts technical SEO signals.
func (s *Scraper) Scrape(parent context.Context, targetURL string) (*ScrapeResult, error) {
	ctx, cancel := context.WithTimeout(parent, 40*time.Second)
	defer cancel()

	normalized, _, err := NormalizeAndValidateURL(ctx, targetURL)
	if err != nil {
		return nil, err
	}

	select {
	case s.semaphore <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-s.semaphore }()

	page, err := s.openPageWithRecovery(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = page.Context(context.Background()).Timeout(3 * time.Second).Close()
	}()

	_ = proto.NetworkEnable{}.Call(page)

	var (
		netMu              sync.Mutex
		statusCode         = 0
		finalURL           = normalized
		xRobotsTag         string
		redirectChain      = make([]RedirectHop, 0)
		transferBytes      int64
		blockedRedirectErr error
	)

	eventCtx, cancelEvents := context.WithCancel(ctx)
	eventsDone := make(chan struct{})
	waitEvents := page.Context(eventCtx).EachEvent(
		func(e *proto.NetworkRequestWillBeSent) {
			if e.Type != proto.NetworkResourceTypeDocument {
				return
			}
			if e.RedirectResponse != nil {
				netMu.Lock()
				redirectChain = append(redirectChain, RedirectHop{
					URL:        e.RedirectResponse.URL,
					StatusCode: e.RedirectResponse.Status,
				})
				if e.Request != nil {
					if _, valErr := ValidatePublicURL(ctx, e.Request.URL); valErr != nil && blockedRedirectErr == nil {
						blockedRedirectErr = valErr
					}
				}
				netMu.Unlock()
			}
		},
		func(e *proto.NetworkResponseReceived) {
			if e.Type != proto.NetworkResourceTypeDocument || e.Response == nil {
				return
			}
			netMu.Lock()
			statusCode = e.Response.Status
			if e.Response.URL != "" {
				finalURL = e.Response.URL
			}
			for k, v := range e.Response.Headers {
				if strings.EqualFold(k, "x-robots-tag") {
					xRobotsTag = strings.TrimSpace(v.String())
				}
			}
			netMu.Unlock()
		},
		func(e *proto.NetworkLoadingFinished) {
			netMu.Lock()
			transferBytes += int64(e.EncodedDataLength)
			netMu.Unlock()
		},
	)
	go func() {
		defer close(eventsDone)
		waitEvents()
	}()

	navStart := time.Now()
	if err := page.Navigate(normalized); err != nil {
		cancelEvents()
		<-eventsDone
		return nil, classifyContextErr(ctx, ErrNavigationFailed, "navigate", err)
	}
	if err := page.WaitLoad(); err != nil {
		cancelEvents()
		<-eventsDone
		return nil, classifyContextErr(ctx, ErrNavigationFailed, "wait for page load", err)
	}

	// Bounded wait to allow SPA hydration requests to settle without stalling on long-polling.
	idleWindow := 3 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < idleWindow {
			idleWindow = remaining
		}
	}
	if idleWindow > 200*time.Millisecond {
		idleCtx, cancelIdle := context.WithTimeout(ctx, idleWindow)
		waitIdle := page.Context(idleCtx).WaitRequestIdle(400*time.Millisecond, nil, nil, nil)
		waitIdle()
		cancelIdle()
	}
	fallbackLoadMs := time.Since(navStart).Milliseconds()

	timings := extractNavTimings(page, fallbackLoadMs)

	if info, infoErr := page.Info(); infoErr == nil && info != nil && info.URL != "" {
		if _, valErr := ValidatePublicURL(ctx, info.URL); valErr != nil {
			cancelEvents()
			<-eventsDone
			return nil, valErr
		}
		netMu.Lock()
		finalURL = info.URL
		netMu.Unlock()
	}

	cancelEvents()
	<-eventsDone

	netMu.Lock()
	meta := PageMeta{
		StatusCode:         statusCode,
		FinalURL:           finalURL,
		RedirectChain:      redirectChain,
		XRobotsTag:         xRobotsTag,
		PageLoadMs:         timings.LoadMs,
		TTFBMs:             timings.TTFBMs,
		DOMContentLoadedMs: timings.DOMContentLoadedMs,
		FCPMs:              timings.FCPMs,
		TransferBytes:      transferBytes,
	}
	redirErr := blockedRedirectErr
	netMu.Unlock()

	if redirErr != nil {
		return nil, redirErr
	}
	if meta.StatusCode == 0 {
		meta.StatusCode = 200
	}

	html, err := page.HTML()
	if err != nil {
		return nil, classifyContextErr(ctx, ErrNavigationFailed, "extract HTML", err)
	}

	return ParseHTML(html, normalized, meta)
}

func (s *Scraper) openPageWithRecovery(ctx context.Context) (*rod.Page, error) {
	browser, err := s.ensureBrowser(ctx)
	if err != nil {
		return nil, err
	}

	page, err := browser.Context(ctx).Page(proto.TargetCreateTarget{})
	if err == nil {
		return page, nil
	}
	if ctx.Err() != nil {
		return nil, classifyContextErr(ctx, ErrBrowserUnavailable, "open page", err)
	}

	// Browser may have crashed; relaunch once before failing.
	browser, relaunchErr := s.relaunchBrowser()
	if relaunchErr != nil {
		return nil, relaunchErr
	}
	page, err = browser.Context(ctx).Page(proto.TargetCreateTarget{})
	if err != nil {
		return nil, fmt.Errorf("%w: open page after relaunch: %v", ErrBrowserUnavailable, err)
	}
	return page, nil
}

func classifyContextErr(ctx context.Context, fallback error, op string, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: %s: %v", ErrTimeout, op, ctx.Err())
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %s: %v", fallback, op, err)
}

type navTimings struct {
	TTFBMs             int64 `json:"ttfb_ms"`
	DOMContentLoadedMs int64 `json:"dom_content_loaded_ms"`
	LoadMs             int64 `json:"load_ms"`
	FCPMs              int64 `json:"fcp_ms"`
}

func extractNavTimings(page *rod.Page, fallbackLoadMs int64) navTimings {
	var timings navTimings
	res, err := page.Eval(`() => {
		const nav = performance.getEntriesByType('navigation')[0];
		const paints = performance.getEntriesByType('paint') || [];
		const fcp = paints.find(p => p.name === 'first-contentful-paint');
		const round = (v) => (typeof v === 'number' && isFinite(v) && v > 0) ? Math.round(v) : 0;
		return {
			ttfb_ms: nav ? round(nav.responseStart - nav.requestStart) : 0,
			dom_content_loaded_ms: nav ? round(nav.domContentLoadedEventEnd) : 0,
			load_ms: nav ? round(nav.loadEventEnd) : 0,
			fcp_ms: fcp ? round(fcp.startTime) : 0
		};
	}`)
	if err == nil && res != nil {
		_ = res.Value.Unmarshal(&timings)
	}
	if timings.LoadMs <= 0 {
		timings.LoadMs = fallbackLoadMs
	}
	return timings
}

// ParseHTML parses rendered HTML into a ScrapeResult using post-redirect base resolution.
func ParseHTML(html, requestedURL string, meta PageMeta) (*ScrapeResult, error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return nil, fmt.Errorf("failed to parse HTML DOM: %w", err)
	}

	effectiveFinalURL := strings.TrimSpace(meta.FinalURL)
	if effectiveFinalURL == "" {
		effectiveFinalURL = requestedURL
	}
	redirectChain := meta.RedirectChain
	if redirectChain == nil {
		redirectChain = make([]RedirectHop, 0)
	}

	result := &ScrapeResult{
		URL:                requestedURL,
		FinalURL:           effectiveFinalURL,
		RedirectChain:      redirectChain,
		XRobotsTag:         meta.XRobotsTag,
		HeadingIssues:      make([]string, 0),
		InternalLinks:      make([]Link, 0),
		ExternalLinks:      make([]Link, 0),
		ImagesMissingAlt:   make([]string, 0),
		ImagesEmptyAlt:     make([]string, 0),
		PageLoadMs:         meta.PageLoadMs,
		TTFBMs:             meta.TTFBMs,
		DOMContentLoadedMs: meta.DOMContentLoadedMs,
		FCPMs:              meta.FCPMs,
		TransferBytes:      meta.TransferBytes,
		StatusCode:         meta.StatusCode,
	}

	finalParsed, _ := url.Parse(effectiveFinalURL)
	resolveBase := resolveDocumentBase(doc, finalParsed)
	finalOriginHost := normalizedHost(finalParsed)

	result.Title = strings.TrimSpace(doc.Find("title").First().Text())

	extractMetaTags(doc, resolveBase, result)
	extractLinkTags(doc, resolveBase, result)
	extractHeadings(doc, result)
	result.HasStructuredData = doc.Find("script[type='application/ld+json']").Length() > 0
	extractLinks(doc, resolveBase, finalOriginHost, result)
	extractImages(doc, resolveBase, result)
	result.WordCount = countBodyWords(doc)

	return result, nil
}

func resolveDocumentBase(doc *goquery.Document, finalParsed *url.URL) *url.URL {
	resolveBase := finalParsed
	if baseHref, exists := doc.Find("base[href]").First().Attr("href"); exists {
		resolved := resolveURL(baseHref, finalParsed)
		if baseParsed, err := url.Parse(resolved); err == nil {
			scheme := strings.ToLower(baseParsed.Scheme)
			if (scheme == "http" || scheme == "https") && baseParsed.Host != "" {
				resolveBase = baseParsed
			}
		}
	}
	return resolveBase
}

func extractMetaTags(doc *goquery.Document, resolveBase *url.URL, result *ScrapeResult) {
	doc.Find("meta").Each(func(_ int, sel *goquery.Selection) {
		name := strings.ToLower(strings.TrimSpace(sel.AttrOr("name", "")))
		property := strings.ToLower(strings.TrimSpace(sel.AttrOr("property", "")))
		content := strings.TrimSpace(sel.AttrOr("content", ""))

		switch name {
		case "description":
			result.MetaDescription = content
		case "keywords":
			result.MetaKeywords = content
		case "robots":
			result.RobotsMeta = content
		case "viewport":
			result.ViewportMeta = content
		case "twitter:card":
			result.TwitterCard = content
		case "twitter:title":
			result.TwitterTitle = content
		case "twitter:image":
			result.TwitterImage = resolveURL(content, resolveBase)
		}

		switch property {
		case "og:title":
			result.OGTitle = content
		case "og:description":
			result.OGDescription = content
		case "og:image":
			result.OGImage = resolveURL(content, resolveBase)
		}
	})
}

func extractLinkTags(doc *goquery.Document, resolveBase *url.URL, result *ScrapeResult) {
	doc.Find("link[rel]").Each(func(_ int, sel *goquery.Selection) {
		rel := strings.ToLower(strings.TrimSpace(sel.AttrOr("rel", "")))
		href, exists := sel.Attr("href")
		if !exists || strings.TrimSpace(href) == "" {
			return
		}
		tokens := strings.Fields(rel)
		for _, tok := range tokens {
			if tok == "canonical" && result.CanonicalURL == "" {
				result.CanonicalURL = resolveURL(href, resolveBase)
			}
			if (tok == "icon" || strings.Contains(tok, "icon")) && result.FaviconURL == "" {
				result.FaviconURL = resolveURL(href, resolveBase)
			}
		}
	})
}

func extractHeadings(doc *goquery.Document, result *ScrapeResult) {
	result.H1Count = doc.Find("h1").Length()
	result.H2Count = doc.Find("h2").Length()
	result.H3Count = doc.Find("h3").Length()
	result.H4Count = doc.Find("h4").Length()
	result.H5Count = doc.Find("h5").Length()
	result.H6Count = doc.Find("h6").Length()

	if result.H1Count == 0 {
		result.HeadingIssues = append(result.HeadingIssues, "Missing primary <h1> heading tag")
	} else if result.H1Count > 1 {
		result.HeadingIssues = append(result.HeadingIssues, fmt.Sprintf("Multiple (%d) <h1> tags detected", result.H1Count))
	}

	prevLevel := 0
	seenSkipped := make(map[string]struct{})
	doc.Find("h1, h2, h3, h4, h5, h6").Each(func(_ int, sel *goquery.Selection) {
		tag := strings.ToLower(goquery.NodeName(sel))
		if len(tag) != 2 || tag[0] != 'h' {
			return
		}
		level := int(tag[1] - '0')
		if prevLevel > 0 && level > prevLevel+1 {
			msg := fmt.Sprintf("Skipped heading level: <h%d> follows <h%d>", level, prevLevel)
			if _, ok := seenSkipped[msg]; !ok {
				seenSkipped[msg] = struct{}{}
				result.HeadingIssues = append(result.HeadingIssues, msg)
			}
		}
		prevLevel = level
	})
}

func extractLinks(doc *goquery.Document, resolveBase *url.URL, finalOriginHost string, result *ScrapeResult) {
	doc.Find("a").Each(func(_ int, sel *goquery.Selection) {
		href, exists := sel.Attr("href")
		if !exists {
			return
		}
		href = strings.TrimSpace(href)
		lower := strings.ToLower(href)
		if href == "" ||
			strings.HasPrefix(lower, "javascript:") ||
			strings.HasPrefix(lower, "mailto:") ||
			strings.HasPrefix(lower, "tel:") ||
			strings.HasPrefix(lower, "#") {
			return
		}

		text := strings.TrimSpace(sel.Text())
		resolved := resolveURL(href, resolveBase)
		linkItem := Link{Href: resolved, Text: text}

		if isInternalLink(resolved, finalOriginHost) {
			result.InternalLinks = append(result.InternalLinks, linkItem)
		} else {
			result.ExternalLinks = append(result.ExternalLinks, linkItem)
		}
	})
}

func extractImages(doc *goquery.Document, resolveBase *url.URL, result *ScrapeResult) {
	doc.Find("img").Each(func(_ int, sel *goquery.Selection) {
		rawSrc := extractImageSrc(sel)
		if rawSrc == "" {
			return
		}
		cleanSrc := resolveURL(rawSrc, resolveBase)
		alt, altExists := sel.Attr("alt")
		if !altExists {
			result.ImagesMissingAlt = append(result.ImagesMissingAlt, cleanSrc)
		} else if strings.TrimSpace(alt) == "" {
			result.ImagesEmptyAlt = append(result.ImagesEmptyAlt, cleanSrc)
		}
	})
}

func extractImageSrc(sel *goquery.Selection) string {
	for _, attr := range []string{"src", "data-src", "data-lazy-src"} {
		if val, ok := sel.Attr(attr); ok {
			trimmed := strings.TrimSpace(val)
			if trimmed != "" {
				return trimmed
			}
		}
	}
	for _, attr := range []string{"srcset", "data-srcset"} {
		if val, ok := sel.Attr(attr); ok {
			if candidate := firstSrcsetURL(val); candidate != "" {
				return candidate
			}
		}
	}
	return ""
}

func firstSrcsetURL(srcset string) string {
	for _, entry := range strings.Split(srcset, ",") {
		fields := strings.Fields(strings.TrimSpace(entry))
		if len(fields) > 0 && fields[0] != "" {
			return fields[0]
		}
	}
	return ""
}

func countBodyWords(doc *goquery.Document) int {
	cleanDoc := goquery.CloneDocument(doc)
	cleanDoc.Find("script, style, noscript, svg, iframe, nav, footer, header").Remove()
	bodyText := cleanDoc.Find("body").Text()
	return len(strings.Fields(bodyText))
}

func resolveURL(href string, base *url.URL) string {
	href = strings.TrimSpace(href)
	if href == "" || base == nil {
		return href
	}
	parsedHref, err := url.Parse(href)
	if err != nil {
		return href
	}
	if parsedHref.IsAbs() {
		return href
	}
	return base.ResolveReference(parsedHref).String()
}

func normalizedHost(u *url.URL) string {
	if u == nil {
		return ""
	}
	host := strings.ToLower(u.Host)
	scheme := strings.ToLower(u.Scheme)
	if scheme == "http" && strings.HasSuffix(host, ":80") {
		return strings.TrimSuffix(host, ":80")
	}
	if scheme == "https" && strings.HasSuffix(host, ":443") {
		return strings.TrimSuffix(host, ":443")
	}
	return host
}

func isInternalLink(linkStr, finalOriginHost string) bool {
	u, err := url.Parse(linkStr)
	if err != nil {
		return false
	}
	if u.Host == "" {
		return true
	}
	if finalOriginHost == "" {
		return false
	}
	return normalizedHost(u) == finalOriginHost
}
