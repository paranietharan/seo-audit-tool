package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

type fakeCounter struct {
	mu     sync.Mutex
	counts map[string]int64
	err    error
}

func (f *fakeCounter) IncrementWindow(_ context.Context, key string, _ time.Duration) (int64, error) {
	if f.err != nil {
		return 0, f.err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.counts == nil {
		f.counts = make(map[string]int64)
	}
	f.counts[key]++
	return f.counts[key], nil
}

func TestCORSAllowlistAndVary(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(CORS([]string{"https://app.example.com"}))
	r.GET("/ping", func(c *gin.Context) { c.Status(http.StatusOK) })

	// Allowed origin
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.Header.Set("Origin", "https://app.example.com")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Fatalf("expected allowed origin header, got %q", got)
	}
	if got := rec.Header().Get("Vary"); got != "Origin" {
		t.Fatalf("expected Vary: Origin, got %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("did not expect Allow-Credentials header, got %q", got)
	}

	// Disallowed origin must not be reflected
	reqBad := httptest.NewRequest(http.MethodGet, "/ping", nil)
	reqBad.Header.Set("Origin", "https://evil.example.com")
	recBad := httptest.NewRecorder()
	r.ServeHTTP(recBad, reqBad)

	if got := recBad.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("expected empty Allow-Origin for disallowed origin, got %q", got)
	}
	if got := recBad.Header().Get("Vary"); got != "Origin" {
		t.Fatalf("expected Vary: Origin on disallowed request, got %q", got)
	}
}

func TestRateLimiterIPAndAPIKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	counter := &fakeCounter{}
	rl := NewRateLimiter(counter, 2, 5, map[string]struct{}{"secret-ci-key": {}})

	r := gin.New()
	r.Use(rl.Middleware())
	r.POST("/audit", func(c *gin.Context) { c.Status(http.StatusAccepted) })

	for i := range 2 {
		req := httptest.NewRequest(http.MethodPost, "/audit", nil)
		req.RemoteAddr = "203.0.113.10:1234"
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("request %d expected 202, got %d", i+1, rec.Code)
		}
	}

	// 3rd anonymous request hits limit (429)
	req3 := httptest.NewRequest(http.MethodPost, "/audit", nil)
	req3.RemoteAddr = "203.0.113.10:1234"
	rec3 := httptest.NewRecorder()
	r.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after limit exceeded, got %d", rec3.Code)
	}

	// Valid API key gets elevated tier (5 RPM)
	reqKey := httptest.NewRequest(http.MethodPost, "/audit", nil)
	reqKey.RemoteAddr = "203.0.113.10:1234"
	reqKey.Header.Set("X-API-Key", "secret-ci-key")
	recKey := httptest.NewRecorder()
	r.ServeHTTP(recKey, reqKey)
	if recKey.Code != http.StatusAccepted {
		t.Fatalf("expected valid API key to pass with 202, got %d", recKey.Code)
	}

	// Invalid API key gets 401
	reqBadKey := httptest.NewRequest(http.MethodPost, "/audit", nil)
	reqBadKey.Header.Set("X-API-Key", "wrong-key")
	recBadKey := httptest.NewRecorder()
	r.ServeHTTP(recBadKey, reqBadKey)
	if recBadKey.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid API key, got %d", recBadKey.Code)
	}
}

func TestRateLimiterFallbackOnRedisError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rl := NewRateLimiter(&fakeCounter{err: errors.New("redis down")}, 1, 5, nil)

	r := gin.New()
	r.Use(rl.Middleware())
	r.GET("/test", func(c *gin.Context) { c.Status(http.StatusOK) })

	req1 := httptest.NewRequest(http.MethodGet, "/test", nil)
	req1.RemoteAddr = "198.51.100.1:4444"
	rec1 := httptest.NewRecorder()
	r.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("expected 200 on first request, got %d", rec1.Code)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/test", nil)
	req2.RemoteAddr = "198.51.100.1:4444"
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 from fallback limiter, got %d", rec2.Code)
	}
}
