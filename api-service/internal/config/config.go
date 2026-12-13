package config

import (
	"os"
	"strconv"
	"strings"
)

// Config holds runtime configuration for api-service.
type Config struct {
	Port               string
	DatabaseURL        string
	RedisURL           string
	AllowedOrigins     []string
	RateLimitRPM       int
	APIKeyRateLimitRPM int
	APIKeys            map[string]struct{}
	AuditCacheTTLSecs  int
	MaxBodyBytes       int64
	DefaultMaxPages    int
	MaxPagesLimit      int
	Debug              bool
}

// Load reads environment variables into a Config with safe production defaults.
func Load() *Config {
	origins := splitCSV(getEnv("ALLOWED_ORIGINS", "http://localhost:3000,http://127.0.0.1:3000"))
	apiKeysList := splitCSV(os.Getenv("API_KEYS"))
	apiKeys := make(map[string]struct{}, len(apiKeysList))
	for _, k := range apiKeysList {
		apiKeys[k] = struct{}{}
	}

	return &Config{
		Port:               getEnv("PORT", "8080"),
		DatabaseURL:        getEnv("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/seo_audit?sslmode=disable"),
		RedisURL:           getEnv("REDIS_URL", "redis://localhost:6379/0"),
		AllowedOrigins:     origins,
		RateLimitRPM:       getInt("RATE_LIMIT_RPM", 20),
		APIKeyRateLimitRPM: getInt("API_KEY_RATE_LIMIT_RPM", 120),
		APIKeys:            apiKeys,
		AuditCacheTTLSecs:  getInt("AUDIT_CACHE_TTL_SECONDS", 900),
		MaxBodyBytes:       int64(getInt("MAX_BODY_BYTES", 65536)),
		DefaultMaxPages:    getInt("DEFAULT_MAX_PAGES", 10),
		MaxPagesLimit:      getInt("MAX_PAGES_LIMIT", 25),
		Debug:              strings.EqualFold(os.Getenv("DEBUG"), "true"),
	}
}

func getEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func getInt(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func splitCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
