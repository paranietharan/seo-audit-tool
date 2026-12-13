package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/paranietharan/seo-audit-tool/audit-service/config"
	"github.com/paranietharan/seo-audit-tool/audit-service/internal/crawler"
	"github.com/paranietharan/seo-audit-tool/audit-service/internal/scraper"
	"github.com/paranietharan/seo-audit-tool/audit-service/internal/store"
	"github.com/paranietharan/seo-audit-tool/audit-service/internal/worker"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--readycheck" {
		runReadyCheck()
		return
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg := config.NewConfig()

	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelStartup()

	scraperInstance, err := scraper.NewScraperWithConfig(cfg.ChromiumPath, cfg.WorkerConcurrency*3)
	if err != nil {
		logger.Error("failed to initialize headless chromium scraper", "error", err)
		os.Exit(1)
	}
	defer scraperInstance.Close()

	dbStore, err := store.NewPostgresStore(startupCtx, cfg.DatabaseURL)
	if err != nil {
		logger.Error("failed to connect to postgresql", "error", err)
		os.Exit(1)
	}
	defer dbStore.Close()

	redisQueue, err := worker.NewRedisQueue(startupCtx, cfg.RedisURL)
	if err != nil {
		logger.Error("failed to connect to redis", "error", err)
		os.Exit(1)
	}
	defer redisQueue.Close()

	httpClient := scraper.NewPublicHTTPClient(8*time.Second, scraperInstance.Transport())
	siteCrawler := crawler.NewCrawler(scraperInstance, httpClient)

	crawlWorker := worker.NewWorker(
		redisQueue,
		dbStore,
		siteCrawler,
		logger,
		cfg.ConsumerName,
		cfg.WorkerConcurrency,
		cfg.CrawlTimeout,
	)

	workerCtx, cancelWorker := context.WithCancel(context.Background())
	defer cancelWorker()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "service": "audit-service"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		checkCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()

		if err := dbStore.Ping(checkCtx); err != nil {
			logger.Warn("readiness check failed: postgres unreachable", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "dependency": "postgres"})
			return
		}
		if err := redisQueue.Ping(checkCtx); err != nil {
			logger.Warn("readiness check failed: redis unreachable", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "dependency": "redis"})
			return
		}
		if err := scraperInstance.Healthy(checkCtx); err != nil {
			logger.Warn("readiness check failed: chromium unhealthy", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "dependency": "chromium"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready", "service": "audit-service"})
	})

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
	}

	go func() {
		logger.Info("audit-service probe HTTP server starting", "port", cfg.Port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("probe server failed", "error", err)
			os.Exit(1)
		}
	}()

	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		logger.Info("audit-service crawl worker starting", "concurrency", cfg.WorkerConcurrency)
		if err := crawlWorker.Run(workerCtx); err != nil {
			logger.Error("crawl worker exited with error", "error", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	logger.Info("shutting down audit-service")

	cancelWorker()
	<-workerDone

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelShutdown()
	_ = srv.Shutdown(shutdownCtx)

	logger.Info("audit-service exited gracefully")
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func runReadyCheck() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8081"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/readyz")
	if err != nil {
		os.Exit(1)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		os.Exit(1)
	}
}
