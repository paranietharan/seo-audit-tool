package scraper

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestNormalizeAndValidateURL(t *testing.T) {
	t.Run("normalizes uppercase scheme and host", func(t *testing.T) {
		norm, parsed, err := NormalizeAndValidateURL(context.Background(), "HTTPS://1.1.1.1/Audit?a=1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if norm != "https://1.1.1.1/Audit?a=1" {
			t.Fatalf("unexpected normalized URL: %s", norm)
		}
		if parsed.Scheme != "https" || parsed.Host != "1.1.1.1" {
			t.Fatalf("unexpected parsed components: %+v", parsed)
		}
	})

	t.Run("prepends https when scheme missing", func(t *testing.T) {
		norm, _, err := NormalizeAndValidateURL(context.Background(), "1.1.1.1/path")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if norm != "https://1.1.1.1/path" {
			t.Fatalf("expected https://1.1.1.1/path, got %s", norm)
		}
	})

	disallowedURLs := []struct {
		name      string
		input     string
		wantError error
	}{
		{"empty", "   ", ErrInvalidURL},
		{"ftp", "ftp://1.1.1.1/file", ErrInvalidURL},
		{"file", "file:///etc/passwd", ErrInvalidURL},
		{"javascript", "javascript:alert(1)", ErrInvalidURL},
		{"data", "data:text/html,<h1>hi</h1>", ErrInvalidURL},
		{"chrome", "chrome://settings", ErrInvalidURL},
		{"localhost", "http://localhost:8080", ErrBlockedTarget},
		{"subdomain_local", "https://api.service.local", ErrBlockedTarget},
		{"internal", "https://metadata.internal/latest", ErrBlockedTarget},
		{"loopback_v4", "http://127.0.0.1/admin", ErrBlockedTarget},
		{"loopback_v6", "http://[::1]/admin", ErrBlockedTarget},
		{"link_local_imds", "http://169.254.169.254/latest/meta-data/", ErrBlockedTarget},
		{"cgnat", "https://100.64.0.1/", ErrBlockedTarget},
		{"benchmark", "https://198.18.0.1/", ErrBlockedTarget},
		{"mapped_v4", "http://[::ffff:127.0.0.1]/", ErrBlockedTarget},
	}

	for _, tc := range disallowedURLs {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := NormalizeAndValidateURL(context.Background(), tc.input)
			if err == nil {
				t.Fatalf("expected error for %q, got nil", tc.input)
			}
			if !errors.Is(err, tc.wantError) {
				t.Fatalf("for %q expected %v, got %v", tc.input, tc.wantError, err)
			}
		})
	}
}

func TestPublicAddressExtendedRanges(t *testing.T) {
	blocked := []string{
		"0.0.0.1",
		"10.20.30.40",
		"172.16.0.1",
		"192.168.1.1",
		"100.64.0.5",
		"198.18.0.1",
		"240.0.0.1",
		"64:ff9b::1.1.1.1",
		"2002::1",
		"2001::1",
		"::1",
	}
	for _, addr := range blocked {
		if publicAddress(netip.MustParseAddr(addr)) {
			t.Errorf("expected %s to be blocked as non-public", addr)
		}
	}
	if !publicAddress(netip.MustParseAddr("8.8.8.8")) {
		t.Error("expected 8.8.8.8 to be allowed")
	}
}

func TestBrowserProxyConnectHalfCloseAndSSRF(t *testing.T) {
	// Real TCP echo-with-delay server to verify client CloseWrite doesn't abort downstream reads.
	upstreamLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upstreamLn.Close()

	go func() {
		conn, acceptErr := upstreamLn.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		reqBytes, _ := io.ReadAll(conn)
		time.Sleep(40 * time.Millisecond)
		_, _ = conn.Write([]byte("ACK:" + string(reqBytes)))
	}()

	dialLocalForTest := func(ctx context.Context, network, address string) (net.Conn, error) {
		if strings.HasPrefix(address, "blocked.internal") {
			return nil, ErrBlockedTarget
		}
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, upstreamLn.Addr().String())
	}

	proxyURL, closeProxy, err := startBrowserProxyWithDialer(NewPublicTransport(), dialLocalForTest)
	if err != nil {
		t.Fatalf("startBrowserProxyWithDialer: %v", err)
	}
	defer closeProxy()

	proxyAddr := strings.TrimPrefix(proxyURL, "http://")

	t.Run("half-close preserves downstream bytes", func(t *testing.T) {
		rawConn, dialErr := net.DialTimeout("tcp4", proxyAddr, 2*time.Second)
		if dialErr != nil {
			t.Fatalf("dial proxy: %v", dialErr)
		}
		defer rawConn.Close()
		tcpConn := rawConn.(*net.TCPConn)

		_, _ = io.WriteString(tcpConn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
		reader := bufio.NewReader(tcpConn)
		statusLine, readErr := reader.ReadString('\n')
		if readErr != nil || !strings.Contains(statusLine, "200") {
			t.Fatalf("expected 200 Connection Established, got %q (err=%v)", statusLine, readErr)
		}
		// Consume remaining blank header line
		for {
			line, _ := reader.ReadString('\n')
			if line == "\r\n" || line == "" {
				break
			}
		}

		// Send request payload and immediately half-close write direction.
		_, _ = io.WriteString(tcpConn, "HELLO-TUNNEL")
		if cwErr := tcpConn.CloseWrite(); cwErr != nil {
			t.Fatalf("CloseWrite: %v", cwErr)
		}

		respBytes, respErr := io.ReadAll(reader)
		if respErr != nil {
			t.Fatalf("read tunnel response: %v", respErr)
		}
		if string(respBytes) != "ACK:HELLO-TUNNEL" {
			t.Fatalf("expected ACK:HELLO-TUNNEL, got %q", string(respBytes))
		}
	})

	t.Run("blocked upstream returns 502", func(t *testing.T) {
		rawConn, dialErr := net.DialTimeout("tcp4", proxyAddr, 2*time.Second)
		if dialErr != nil {
			t.Fatalf("dial proxy: %v", dialErr)
		}
		defer rawConn.Close()

		_, _ = io.WriteString(rawConn, "CONNECT blocked.internal:443 HTTP/1.1\r\nHost: blocked.internal:443\r\n\r\n")
		reader := bufio.NewReader(rawConn)
		statusLine, _ := reader.ReadString('\n')
		if !strings.Contains(statusLine, "502") {
			t.Fatalf("expected 502 Bad Gateway, got %q", statusLine)
		}
	})
}

func TestPublicHTTPClientBlocksPrivateRedirect(t *testing.T) {
	privateTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret"))
	}))
	defer privateTarget.Close()

	client := NewPublicHTTPClient(2*time.Second, NewPublicTransport())
	_, err := client.Get(privateTarget.URL)
	if err == nil {
		t.Fatal("expected public HTTP client to block loopback test server")
	}
	if !errors.Is(err, ErrBlockedTarget) {
		t.Fatalf("expected ErrBlockedTarget, got %v", err)
	}
}

func TestParseHTMLPostRedirectLinksAltAndNonNilSlices(t *testing.T) {
	html := `<!doctype html>
<html>
<head>
  <title>  Example Redirected Page  </title>
  <base href="/docs/">
  <meta name="description" content="SEO summary">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <link rel="canonical" href="guide.html">
  <link rel="icon" href="/favicon.ico">
</head>
<body>
  <h1>Main Heading</h1>
  <h3>Skipped Heading</h3>
  <a href="intro.html">Intro</a>
  <a href="https://www.example.com/pricing">Pricing</a>
  <a href="https://otherdomain.org/blog">External Blog</a>
  <a href="javascript:void(0)">Ignore JS</a>
  <img src="/hero.png">
  <img data-src="banner.webp" alt="">
  <img srcset="/lazy-1x.jpg 1x, /lazy-2x.jpg 2x">
  <img src="/ok.jpg" alt="Valid alt">
  <p>Clean body content words for counting.</p>
</body>
</html>`

	res, err := ParseHTML(html, "https://example.com", PageMeta{
		StatusCode: 200,
		FinalURL:   "https://www.example.com/",
		RedirectChain: []RedirectHop{
			{URL: "https://example.com", StatusCode: 301},
		},
		XRobotsTag:         "index, follow",
		PageLoadMs:         420,
		TTFBMs:             80,
		DOMContentLoadedMs: 250,
		FCPMs:              310,
		TransferBytes:      1024,
	})
	if err != nil {
		t.Fatalf("ParseHTML failed: %v", err)
	}

	if res.FinalURL != "https://www.example.com/" {
		t.Fatalf("unexpected FinalURL: %s", res.FinalURL)
	}
	if res.CanonicalURL != "https://www.example.com/docs/guide.html" {
		t.Fatalf("unexpected CanonicalURL: %s", res.CanonicalURL)
	}
	if len(res.InternalLinks) != 2 {
		t.Fatalf("expected 2 internal links after redirect+base, got %+v", res.InternalLinks)
	}
	if res.InternalLinks[0].Href != "https://www.example.com/docs/intro.html" {
		t.Fatalf("expected resolved relative link against base, got %s", res.InternalLinks[0].Href)
	}
	if len(res.ExternalLinks) != 1 || res.ExternalLinks[0].Href != "https://otherdomain.org/blog" {
		t.Fatalf("unexpected external links: %+v", res.ExternalLinks)
	}
	if len(res.ImagesMissingAlt) != 2 {
		t.Fatalf("expected 2 images missing alt (not counting decorative alt=''), got %+v", res.ImagesMissingAlt)
	}
	if len(res.ImagesEmptyAlt) != 1 || res.ImagesEmptyAlt[0] != "https://www.example.com/docs/banner.webp" {
		t.Fatalf("expected 1 decorative empty-alt image, got %+v", res.ImagesEmptyAlt)
	}
	if len(res.HeadingIssues) != 1 || !strings.Contains(res.HeadingIssues[0], "Skipped heading level") {
		t.Fatalf("expected skipped heading issue, got %+v", res.HeadingIssues)
	}

	// Verify empty slices serialize as [] rather than null
	emptyRes, err := ParseHTML("<html><body><h1>Hi</h1></body></html>", "https://example.com", PageMeta{FinalURL: "https://example.com"})
	if err != nil {
		t.Fatalf("ParseHTML empty failed: %v", err)
	}
	rawJSON, err := json.Marshal(emptyRes)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	jsonStr := string(rawJSON)
	for _, field := range []string{
		`"heading_issues":[]`,
		`"internal_links":[]`,
		`"external_links":[]`,
		`"images_missing_alt":[]`,
		`"images_empty_alt":[]`,
		`"redirect_chain":[]`,
	} {
		if !strings.Contains(jsonStr, field) {
			t.Errorf("expected %s in JSON output, got %s", field, jsonStr)
		}
	}
}
