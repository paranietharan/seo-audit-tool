package middleware

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/time/rate"
)

const RequestIDKey = "request_id"

type ctxKey struct{}

// WithRequestID returns a child context carrying requestID.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, ctxKey{}, requestID)
}

// GetRequestID retrieves the correlation request ID from a context or Gin context.
func GetRequestID(c *gin.Context) string {
	if v, ok := c.Get(RequestIDKey); ok {
		if id, ok := v.(string); ok {
			return id
		}
	}
	return ""
}

// CORS enforces an explicit origin allowlist with Vary: Origin to avoid cache poisoning.
func CORS(allowedOrigins []string) gin.HandlerFunc {
	allowed := make(map[string]struct{}, len(allowedOrigins))
	allowAny := false
	for _, origin := range allowedOrigins {
		trimmed := strings.TrimSpace(origin)
		if trimmed == "*" {
			allowAny = true
			continue
		}
		if trimmed != "" {
			allowed[trimmed] = struct{}{}
		}
	}

	return func(c *gin.Context) {
		c.Writer.Header().Add("Vary", "Origin")
		origin := strings.TrimSpace(c.Request.Header.Get("Origin"))

		if allowAny {
			c.Writer.Header().Set("Access-Control-Allow-Origin", "*")
		} else if origin != "" {
			if _, ok := allowed[origin]; ok {
				c.Writer.Header().Set("Access-Control-Allow-Origin", origin)
			}
		}

		c.Writer.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-API-Key, X-Request-ID, Accept, Cache-Control")
		c.Writer.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		c.Writer.Header().Set("Access-Control-Expose-Headers", "X-Request-ID, X-RateLimit-Limit, X-RateLimit-Remaining, Retry-After")

		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

// RequestID ensures every request has a bounded X-Request-ID correlation header.
func RequestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		reqID := sanitizeHeaderID(c.GetHeader("X-Request-ID"))
		if reqID == "" {
			reqID = uuid.NewString()
		}
		c.Set(RequestIDKey, reqID)
		c.Writer.Header().Set("X-Request-ID", reqID)
		c.Request = c.Request.WithContext(WithRequestID(c.Request.Context(), reqID))
		c.Next()
	}
}

func sanitizeHeaderID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > 64 {
		return ""
	}
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
		if !isAlphaNum && ch != '-' && ch != '_' && ch != '.' {
			return ""
		}
	}
	return trimmed
}

// StructuredLogger records HTTP requests as structured JSON via slog.
func StructuredLogger(logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()

		path := c.FullPath()
		if path == "" {
			path = c.Request.URL.Path
		}

		logger.Info("http_request",
			"request_id", GetRequestID(c),
			"method", c.Request.Method,
			"path", path,
			"status", c.Writer.Status(),
			"duration_ms", time.Since(start).Milliseconds(),
			"client_ip", c.ClientIP(),
		)
	}
}

// BodyLimit caps incoming HTTP request body size.
func BodyLimit(maxBytes int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Body != nil && maxBytes > 0 {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
		}
		c.Next()
	}
}

// RouteTimeout applies a bounded deadline to non-streaming HTTP handlers.
func RouteTimeout(d time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), d)
		defer cancel()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// WindowCounter abstracts atomic Redis fixed-window increments for rate limiting.
type WindowCounter interface {
	IncrementWindow(ctx context.Context, key string, window time.Duration) (int64, error)
}

// RateLimiter applies per-IP limits with elevated tiers for valid X-API-Key callers.
type RateLimiter struct {
	counter    WindowCounter
	defaultRPM int
	apiKeyRPM  int
	apiKeys    []string
	mu         sync.Mutex
	local      map[string]*localBucket
}

type localBucket struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// NewRateLimiter constructs a distributed Redis rate limiter with in-memory token-bucket fallback.
func NewRateLimiter(counter WindowCounter, defaultRPM, apiKeyRPM int, apiKeys map[string]struct{}) *RateLimiter {
	if defaultRPM <= 0 {
		defaultRPM = 20
	}
	if apiKeyRPM <= 0 {
		apiKeyRPM = 120
	}
	keys := make([]string, 0, len(apiKeys))
	for k := range apiKeys {
		keys = append(keys, k)
	}
	return &RateLimiter{
		counter:    counter,
		defaultRPM: defaultRPM,
		apiKeyRPM:  apiKeyRPM,
		apiKeys:    keys,
		local:      make(map[string]*localBucket),
	}
}

func (rl *RateLimiter) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		subject := "ip:" + c.ClientIP()
		limit := rl.defaultRPM

		if providedKey := strings.TrimSpace(c.GetHeader("X-API-Key")); providedKey != "" {
			if !rl.validAPIKey(providedKey) {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
					"error":  "invalid_api_key",
					"detail": "Provided X-API-Key is invalid",
				})
				return
			}
			sum := sha256.Sum256([]byte(providedKey))
			subject = "key:" + hex.EncodeToString(sum[:8])
			limit = rl.apiKeyRPM
		}

		allowed, remaining := rl.allow(c.Request.Context(), subject, limit)
		c.Writer.Header().Set("X-RateLimit-Limit", strconv.Itoa(limit))
		c.Writer.Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))

		if !allowed {
			c.Writer.Header().Set("Retry-After", "60")
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
				"error":  "rate_limit_exceeded",
				"detail": "Too many audit requests; please retry shortly",
			})
			return
		}
		c.Next()
	}
}

func (rl *RateLimiter) validAPIKey(candidate string) bool {
	for _, key := range rl.apiKeys {
		if subtle.ConstantTimeCompare([]byte(candidate), []byte(key)) == 1 {
			return true
		}
	}
	return false
}

func (rl *RateLimiter) allow(ctx context.Context, subject string, rpm int) (bool, int) {
	if rl.counter != nil {
		bucket := time.Now().UTC().Unix() / 60
		key := fmt.Sprintf("rl:%s:%d", subject, bucket)
		count, err := rl.counter.IncrementWindow(ctx, key, 65*time.Second)
		if err == nil {
			rem := rpm - int(count)
			if rem < 0 {
				rem = 0
			}
			return int(count) <= rpm, rem
		}
	}

	// Fallback to in-memory token bucket when Redis is unavailable.
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	if len(rl.local) > 2048 {
		for k, entry := range rl.local {
			if now.Sub(entry.lastSeen) > 5*time.Minute {
				delete(rl.local, k)
			}
		}
	}

	entry, exists := rl.local[subject]
	if !exists {
		perSec := rate.Limit(float64(rpm) / 60.0)
		entry = &localBucket{limiter: rate.NewLimiter(perSec, rpm)}
		rl.local[subject] = entry
	}
	entry.lastSeen = now

	if entry.limiter.Allow() {
		approxRem := int(entry.limiter.Tokens())
		if approxRem < 0 {
			approxRem = 0
		}
		return true, approxRem
	}
	return false, 0
}
