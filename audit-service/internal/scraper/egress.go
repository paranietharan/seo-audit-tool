package scraper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var (
	// ErrInvalidURL indicates malformed input or a disallowed URL scheme.
	ErrInvalidURL = errors.New("invalid URL")
	// ErrBlockedTarget indicates the target host or resolved IP is outside the public network.
	ErrBlockedTarget = errors.New("target blocked by SSRF policy")
	// ErrTimeout indicates navigation or page load exceeded the allowed deadline.
	ErrTimeout = errors.New("scrape timed out")
	// ErrBrowserUnavailable indicates the headless Chromium process could not be reached.
	ErrBrowserUnavailable = errors.New("browser unavailable")
	// ErrNavigationFailed indicates Chromium failed while navigating or extracting DOM state.
	ErrNavigationFailed = errors.New("navigation failed")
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

type closeWriter interface {
	CloseWrite() error
}

// NormalizeAndValidateURL normalizes a user-supplied URL and verifies that its scheme,
// hostname, and resolved IP addresses comply with public-network egress policy.
func NormalizeAndValidateURL(ctx context.Context, rawURL string) (string, *url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", nil, fmt.Errorf("%w: URL cannot be empty", ErrInvalidURL)
	}
	lowerTrimmed := strings.ToLower(trimmed)
	for _, disallowed := range []string{"javascript:", "data:", "vbscript:", "file:", "about:", "chrome:", "blob:", "mailto:", "tel:"} {
		if strings.HasPrefix(lowerTrimmed, disallowed) {
			return "", nil, fmt.Errorf("%w: unsupported scheme", ErrInvalidURL)
		}
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "https://" + trimmed
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}

	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)

	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", nil, fmt.Errorf("%w: unsupported scheme %q", ErrInvalidURL, parsed.Scheme)
	}

	hostname := parsed.Hostname()
	if hostname == "" {
		return "", nil, fmt.Errorf("%w: empty hostname in URL", ErrInvalidURL)
	}

	if err := validatePublicHost(ctx, hostname); err != nil {
		return "", nil, err
	}

	return parsed.String(), parsed, nil
}

// ValidatePublicURL parses and validates targetURL against SSRF rules without adding a scheme.
func ValidatePublicURL(ctx context.Context, targetURL string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)

	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("%w: unsupported scheme %q", ErrInvalidURL, parsed.Scheme)
	}

	hostname := parsed.Hostname()
	if hostname == "" {
		return nil, fmt.Errorf("%w: empty hostname in URL", ErrInvalidURL)
	}

	if err := validatePublicHost(ctx, hostname); err != nil {
		return nil, err
	}
	return parsed, nil
}

func validatePublicHost(ctx context.Context, hostname string) error {
	lowerHost := strings.ToLower(strings.TrimSuffix(hostname, "."))
	if lowerHost == "localhost" ||
		strings.HasSuffix(lowerHost, ".localhost") ||
		strings.HasSuffix(lowerHost, ".local") ||
		strings.HasSuffix(lowerHost, ".internal") {
		return fmt.Errorf("%w: private or local host %q", ErrBlockedTarget, hostname)
	}

	if ip, err := netip.ParseAddr(hostname); err == nil {
		if !publicAddress(ip) {
			return fmt.Errorf("%w: non-public IP %s", ErrBlockedTarget, ip.String())
		}
		return nil
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", hostname)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("failed to resolve host %s: %w", hostname, err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("no IP addresses resolved for host %s", hostname)
	}

	for _, ip := range ips {
		if !publicAddress(ip) {
			return fmt.Errorf("%w: resolved IP %s is outside public network", ErrBlockedTarget, ip.String())
		}
	}
	return nil
}

func publicAddress(ip netip.Addr) bool {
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

// NewPublicTransport returns an HTTP transport pinned to public-network dial validation.
func NewPublicTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = dialPublic
	return transport
}

// NewPublicHTTPClient returns an HTTP client whose requests and redirects are SSRF-validated.
func NewPublicHTTPClient(timeout time.Duration, transport *http.Transport) *http.Client {
	if transport == nil {
		transport = NewPublicTransport()
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			_, err := ValidatePublicURL(req.Context(), req.URL.String())
			return err
		},
	}
}

// Pin the connection to the address that passed validation. Chromium uses the
// same gate for navigations, redirects and page subresources.
func dialPublic(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}

	var ips []netip.Addr
	if literal, parseErr := netip.ParseAddr(host); parseErr == nil {
		ips = []netip.Addr{literal}
	} else {
		ips, err = net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
	}

	for _, ip := range ips {
		if !publicAddress(ip) {
			return nil, fmt.Errorf("%w: destination is outside the public network", ErrBlockedTarget)
		}
	}

	dialer := net.Dialer{Timeout: 10 * time.Second}
	for _, ip := range ips {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, fmt.Errorf("could not connect to public destination")
}

func startBrowserProxy(transport *http.Transport) (string, func(), error) {
	return startBrowserProxyWithDialer(transport, dialPublic)
}

func startBrowserProxyWithDialer(
	transport *http.Transport,
	dialFn func(context.Context, string, string) (net.Conn, error),
) (string, func(), error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}

	forward := httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(req *httputil.ProxyRequest) {
			req.Out.Host = req.Out.URL.Host
			req.Out.Header.Del("Proxy-Authorization")
		},
	}

	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				if r.URL.Scheme != "http" || r.URL.Host == "" {
					http.Error(w, "HTTP target required", http.StatusBadRequest)
					return
				}
				forward.ServeHTTP(w, r)
				return
			}

			upstream, err := dialFn(r.Context(), "tcp", r.Host)
			if err != nil {
				http.Error(w, "Destination unavailable", http.StatusBadGateway)
				return
			}
			defer upstream.Close()

			client, buffer, err := http.NewResponseController(w).Hijack()
			if err != nil {
				http.Error(w, "Proxy hijack failed", http.StatusBadGateway)
				return
			}
			defer client.Close()

			deadline := time.Now().Add(time.Minute)
			_ = client.SetDeadline(deadline)
			_ = upstream.SetDeadline(deadline)

			if _, err = buffer.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
				return
			}
			if err = buffer.Flush(); err != nil {
				return
			}

			// Half-close each direction independently so a client FIN does not
			// drop remaining downstream response bytes still in flight.
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = io.Copy(upstream, buffer.Reader)
				if cw, ok := upstream.(closeWriter); ok {
					_ = cw.CloseWrite()
				} else {
					_ = upstream.Close()
				}
			}()

			_, _ = io.Copy(client, upstream)
			if cw, ok := client.(closeWriter); ok {
				_ = cw.CloseWrite()
			}
			_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
			<-done
		}),
	}

	go func() {
		_ = server.Serve(listener)
	}()

	closeProxy := func() {
		_ = server.Close()
		if transport != nil {
			transport.CloseIdleConnections()
		}
	}
	return "http://" + listener.Addr().String(), closeProxy, nil
}
