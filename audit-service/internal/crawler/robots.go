package crawler

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	maxRobotsBytes  = 512 * 1024
	maxSitemapBytes = 2 * 1024 * 1024
)

// RobotsInfo summarizes parsed robots.txt directives for the target origin.
type RobotsInfo struct {
	Found           bool     `json:"found"`
	URL             string   `json:"url"`
	StatusCode      int      `json:"status_code"`
	DisallowedPaths []string `json:"disallowed_paths"`
	AllowedPaths    []string `json:"allowed_paths"`
	Sitemaps        []string `json:"sitemaps"`
	CrawlDelayMs    int64    `json:"crawl_delay_ms"`
}

// SitemapInfo summarizes sitemap.xml discovery and URL count.
type SitemapInfo struct {
	Found      bool   `json:"found"`
	URL        string `json:"url"`
	StatusCode int    `json:"status_code"`
	URLCount   int    `json:"url_count"`
}

// IsAllowed checks whether path is permitted according to longest-prefix matching.
func (r RobotsInfo) IsAllowed(path string) bool {
	if !r.Found {
		return true
	}
	if path == "" {
		path = "/"
	}

	bestAllow := -1
	for _, rule := range r.AllowedPaths {
		if matchesRobotRule(path, rule) && len(rule) > bestAllow {
			bestAllow = len(rule)
		}
	}

	bestDisallow := -1
	for _, rule := range r.DisallowedPaths {
		if matchesRobotRule(path, rule) && len(rule) > bestDisallow {
			bestDisallow = len(rule)
		}
	}

	if bestDisallow < 0 {
		return true
	}
	// Equal-length Allow overrides Disallow per robots.txt standard.
	return bestAllow >= bestDisallow
}

func matchesRobotRule(path, rule string) bool {
	if rule == "" {
		return false
	}
	// Support simple wildcard suffix/prefix matching.
	cleanRule := strings.TrimSuffix(rule, "$")
	if strings.Contains(cleanRule, "*") {
		prefix, _, _ := strings.Cut(cleanRule, "*")
		return strings.HasPrefix(path, prefix)
	}
	return strings.HasPrefix(path, cleanRule)
}

// FetchRobotsAndSitemap fetches /robots.txt and an associated sitemap.xml for baseURL.
func FetchRobotsAndSitemap(ctx context.Context, httpClient *http.Client, baseURL string) (RobotsInfo, SitemapInfo) {
	robots := RobotsInfo{
		DisallowedPaths: make([]string, 0),
		AllowedPaths:    make([]string, 0),
		Sitemaps:        make([]string, 0),
	}
	sitemap := SitemapInfo{}

	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return robots, sitemap
	}
	origin := parsed.Scheme + "://" + parsed.Host
	robots.URL = origin + "/robots.txt"

	if httpClient == nil {
		return robots, sitemap
	}

	reqCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	if status, body, ok := fetchLimited(reqCtx, httpClient, robots.URL, maxRobotsBytes); ok {
		robots.StatusCode = status
		if status >= 200 && status < 300 {
			robots.Found = true
			parseRobotsTxt(string(body), &robots)
		}
	}

	sitemapURL := origin + "/sitemap.xml"
	if len(robots.Sitemaps) > 0 {
		sitemapURL = robots.Sitemaps[0]
	}
	sitemap.URL = sitemapURL

	smCtx, smCancel := context.WithTimeout(ctx, 8*time.Second)
	defer smCancel()

	if status, body, ok := fetchLimited(smCtx, httpClient, sitemapURL, maxSitemapBytes); ok {
		sitemap.StatusCode = status
		if status >= 200 && status < 300 {
			if count, valid := countSitemapURLs(body); valid {
				sitemap.Found = true
				sitemap.URLCount = count
			}
		}
	}

	return robots, sitemap
}

func fetchLimited(ctx context.Context, client *http.Client, targetURL string, limit int64) (int, []byte, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, nil, false
	}
	req.Header.Set("User-Agent", "SitePulseSEOAuditBot/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, false
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return resp.StatusCode, nil, false
	}
	return resp.StatusCode, data, true
}

func parseRobotsTxt(content string, info *RobotsInfo) {
	scanner := bufio.NewScanner(strings.NewReader(content))
	inWildcardGroup := false
	seenGroupRule := false

	for scanner.Scan() {
		line := scanner.Text()
		if idx := strings.Index(line, "#"); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		directive := strings.ToLower(strings.TrimSpace(key))
		value := strings.TrimSpace(val)

		switch directive {
		case "user-agent":
			// Consecutive User-agent lines share the same rule block.
			if seenGroupRule {
				inWildcardGroup = false
				seenGroupRule = false
			}
			if value == "*" {
				inWildcardGroup = true
			}
		case "disallow":
			seenGroupRule = true
			if inWildcardGroup && value != "" {
				info.DisallowedPaths = append(info.DisallowedPaths, value)
			}
		case "allow":
			seenGroupRule = true
			if inWildcardGroup && value != "" {
				info.AllowedPaths = append(info.AllowedPaths, value)
			}
		case "crawl-delay":
			seenGroupRule = true
			if inWildcardGroup {
				if sec, err := strconv.ParseFloat(value, 64); err == nil && sec > 0 {
					ms := int64(sec * 1000)
					if ms > 5000 {
						ms = 5000 // Cap crawl-delay to prevent worker starvation
					}
					info.CrawlDelayMs = ms
				}
			}
		case "sitemap":
			if parsed, err := url.Parse(value); err == nil {
				scheme := strings.ToLower(parsed.Scheme)
				if (scheme == "http" || scheme == "https") && parsed.Host != "" {
					info.Sitemaps = append(info.Sitemaps, value)
				}
			}
		}
	}
}

func countSitemapURLs(data []byte) (int, bool) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	isSitemap := false
	locCount := 0
	for {
		tok, err := decoder.Token()
		if err != nil {
			break
		}
		if se, ok := tok.(xml.StartElement); ok {
			name := strings.ToLower(se.Name.Local)
			if name == "urlset" || name == "sitemapindex" {
				isSitemap = true
			} else if name == "loc" {
				locCount++
			}
		}
	}
	return locCount, isSitemap
}
