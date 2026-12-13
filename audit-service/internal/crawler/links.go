package crawler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/paranietharan/seo-audit-tool/audit-service/internal/scraper"
)

// BrokenLink records an unreachable or 4xx/5xx link discovered during a site crawl.
type BrokenLink struct {
	URL         string   `json:"url"`
	StatusCode  int      `json:"status_code"`
	SourcePages []string `json:"source_pages"`
	Error       string   `json:"error,omitempty"`
}

// CheckLinks deduplicates discovered URLs across pages and checks HTTP status codes concurrently.
func CheckLinks(
	ctx context.Context,
	httpClient *http.Client,
	linksBySource map[string][]string,
	maxLinks int,
	concurrency int,
) []BrokenLink {
	if httpClient == nil || len(linksBySource) == 0 {
		return make([]BrokenLink, 0)
	}
	if maxLinks <= 0 {
		maxLinks = 100
	}
	if concurrency <= 0 {
		concurrency = 8
	}

	sourcesByURL := deduplicateSources(linksBySource)
	targets := make([]string, 0, len(sourcesByURL))
	for target := range sourcesByURL {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	if len(targets) > maxLinks {
		targets = targets[:maxLinks]
	}

	jobs := make(chan string, len(targets))
	for _, target := range targets {
		jobs <- target
	}
	close(jobs)

	var (
		mu     sync.Mutex
		broken = make([]BrokenLink, 0)
		wg     sync.WaitGroup
	)

	workerCount := min(concurrency, len(targets))
	for range workerCount {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for target := range jobs {
				if ctx.Err() != nil {
					return
				}
				statusCode, errReason := probeLink(ctx, httpClient, target)
				if statusCode >= 400 || errReason != "" {
					sources := append([]string(nil), sourcesByURL[target]...)
					sort.Strings(sources)
					mu.Lock()
					broken = append(broken, BrokenLink{
						URL:         target,
						StatusCode:  statusCode,
						SourcePages: sources,
						Error:       errReason,
					})
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()

	sort.Slice(broken, func(i, j int) bool {
		return broken[i].URL < broken[j].URL
	})
	return broken
}

func deduplicateSources(linksBySource map[string][]string) map[string][]string {
	sourcesByURL := make(map[string][]string)
	seenPair := make(map[string]map[string]struct{})

	for source, links := range linksBySource {
		for _, raw := range links {
			parsed, err := url.Parse(strings.TrimSpace(raw))
			if err != nil {
				continue
			}
			scheme := strings.ToLower(parsed.Scheme)
			if (scheme != "http" && scheme != "https") || parsed.Host == "" {
				continue
			}
			parsed.Fragment = ""
			cleanTarget := parsed.String()

			if seenPair[cleanTarget] == nil {
				seenPair[cleanTarget] = make(map[string]struct{})
			}
			if _, ok := seenPair[cleanTarget][source]; ok {
				continue
			}
			seenPair[cleanTarget][source] = struct{}{}
			sourcesByURL[cleanTarget] = append(sourcesByURL[cleanTarget], source)
		}
	}
	return sourcesByURL
}

func probeLink(ctx context.Context, client *http.Client, targetURL string) (int, string) {
	status, err := doProbeRequest(ctx, client, http.MethodHead, targetURL)
	if err == nil && status < 400 {
		return status, ""
	}
	if errors.Is(err, context.Canceled) {
		return 0, ""
	}
	// Many servers reject HEAD (405/403/501) or fail cleanly only on GET.
	if err != nil || status == http.StatusMethodNotAllowed || status == http.StatusForbidden || status == http.StatusNotImplemented {
		getStatus, getErr := doProbeRequest(ctx, client, http.MethodGet, targetURL)
		if getErr == nil {
			return getStatus, ""
		}
		if errors.Is(getErr, context.Canceled) {
			return 0, ""
		}
		return 0, sanitizeProbeError(getErr)
	}
	return status, ""
}

func doProbeRequest(ctx context.Context, client *http.Client, method, targetURL string) (int, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, targetURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "SitePulseSEOAuditBot/1.0")

	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	return resp.StatusCode, nil
}

func sanitizeProbeError(err error) string {
	switch {
	case errors.Is(err, scraper.ErrBlockedTarget):
		return "blocked by SSRF policy"
	case errors.Is(err, context.DeadlineExceeded):
		return "request timed out"
	default:
		return "connection failed"
	}
}
