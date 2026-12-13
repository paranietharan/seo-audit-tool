package config

import (
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// Config holds runtime configuration for the audit-service crawler worker.
type Config struct {
	Port              string
	DatabaseURL       string
	RedisURL          string
	ChromiumPath      string
	WorkerConcurrency int
	CrawlTimeout      time.Duration
	ConsumerName      string
	Debug             bool
}

// NewConfig loads environment variables (and optional .env) into Config.
func NewConfig() *Config {
	_ = godotenv.Load()

	hostname, err := os.Hostname()
	if err != nil || strings.TrimSpace(hostname) == "" {
		hostname = "audit-worker-1"
	}

	return &Config{
		Port:              getEnv("PORT", "8081"),
		DatabaseURL:       getEnv("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/seo_audit?sslmode=disable"),
		RedisURL:          getEnv("REDIS_URL", "redis://localhost:6379/0"),
		ChromiumPath:      strings.TrimSpace(os.Getenv("CHROMIUM_PATH")),
		WorkerConcurrency: getInt("WORKER_CONCURRENCY", 2),
		CrawlTimeout:      time.Duration(getInt("CRAWL_TIMEOUT_SECONDS", 120)) * time.Second,
		ConsumerName:      getEnv("CONSUMER_NAME", hostname),
		Debug:             strings.EqualFold(getEnv("DEBUG", "false"), "true"),
	}
}

func getEnv(key, defaultValue string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return defaultValue
}

func getInt(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}
