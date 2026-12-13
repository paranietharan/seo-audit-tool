package urlnorm

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
)

var (
	ErrInvalidURL    = errors.New("invalid URL")
	ErrBlockedTarget = errors.New("target blocked by SSRF policy")
)

var nonPublicRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("2001::/32"),
}

var trackingParams = map[string]struct{}{
	"fbclid": {},
	"gclid":  {},
	"mc_cid": {},
	"mc_eid": {},
	"_ga":    {},
	"_gl":    {},
}

// NormalizeAndValidate validates a submitted URL, enforces public HTTP/HTTPS rules,
// and strips fragments and tracking parameters for consistent caching and history queries.
func NormalizeAndValidate(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", fmt.Errorf("%w: URL cannot be empty", ErrInvalidURL)
	}

	lowerTrimmed := strings.ToLower(trimmed)
	for _, disallowed := range []string{"javascript:", "data:", "vbscript:", "file:", "about:", "chrome:", "blob:", "mailto:", "tel:"} {
		if strings.HasPrefix(lowerTrimmed, disallowed) {
			return "", fmt.Errorf("%w: unsupported URL scheme", ErrInvalidURL)
		}
	}

	if !strings.Contains(trimmed, "://") {
		trimmed = "https://" + trimmed
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}

	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Fragment = ""

	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("%w: unsupported scheme %q", ErrInvalidURL, parsed.Scheme)
	}

	hostname := parsed.Hostname()
	if hostname == "" {
		return "", fmt.Errorf("%w: empty hostname", ErrInvalidURL)
	}

	lowerHost := strings.TrimSuffix(strings.ToLower(hostname), ".")
	if lowerHost == "localhost" ||
		strings.HasSuffix(lowerHost, ".localhost") ||
		strings.HasSuffix(lowerHost, ".local") ||
		strings.HasSuffix(lowerHost, ".internal") {
		return "", fmt.Errorf("%w: private or local host %q", ErrBlockedTarget, hostname)
	}

	if ip, err := netip.ParseAddr(hostname); err == nil {
		if !isPublicAddr(ip) {
			return "", fmt.Errorf("%w: non-public IP %s", ErrBlockedTarget, ip.String())
		}
	}

	if parsed.Scheme == "http" {
		parsed.Host = strings.TrimSuffix(parsed.Host, ":80")
	} else if parsed.Scheme == "https" {
		parsed.Host = strings.TrimSuffix(parsed.Host, ":443")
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
	for k := range q {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "utm_") {
			q.Del(k)
			continue
		}
		if _, ok := trackingParams[lk]; ok {
			q.Del(k)
		}
	}
	parsed.RawQuery = q.Encode()

	return parsed.String(), nil
}

// CacheKey computes the deterministic Redis cache/idempotency key for a normalized URL and crawl budget.
func CacheKey(normalizedURL string, maxPages int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d", normalizedURL, maxPages)))
	return "cache:audit:" + hex.EncodeToString(sum[:])
}

func isPublicAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() ||
		!ip.IsGlobalUnicast() ||
		ip.IsPrivate() ||
		ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified() {
		return false
	}
	for _, prefix := range nonPublicRanges {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}
