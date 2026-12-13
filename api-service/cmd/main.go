package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/paranietharan/seo-audit-tool/api-service/internal/config"
	"github.com/paranietharan/seo-audit-tool/api-service/internal/handler"
	"github.com/paranietharan/seo-audit-tool/api-service/internal/middleware"
	"github.com/paranietharan/seo-audit-tool/api-service/internal/queue"
	"github.com/paranietharan/seo-audit-tool/api-service/internal/store"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg := config.Load()

	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelStartup()

	repo, err := store.NewPostgresStore(startupCtx, cfg.DatabaseURL)
	if err != nil {
		logger.Error("failed to connect to postgresql", "error", err)
		os.Exit(1)
	}
	defer repo.Close()

	if err := repo.EnsureSchema(startupCtx); err != nil {
		logger.Error("failed to initialize database schema", "error", err)
		os.Exit(1)
	}

	redisClient, err := queue.NewRedisClient(startupCtx, cfg.RedisURL)
	if err != nil {
		logger.Error("failed to connect to redis", "error", err)
		os.Exit(1)
	}
	defer redisClient.Close()

	if !cfg.Debug {
		gin.SetMode(gin.ReleaseMode)
	}
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(middleware.RequestID())
	r.Use(middleware.StructuredLogger(logger))
	r.Use(middleware.CORS(cfg.AllowedOrigins))
	r.Use(middleware.BodyLimit(cfg.MaxBodyBytes))

	rl := middleware.NewRateLimiter(redisClient, cfg.RateLimitRPM, cfg.APIKeyRateLimitRPM, cfg.APIKeys)
	h := handler.NewAuditHandler(repo, redisClient, cfg, logger)

	r.GET("/healthz", h.Healthz)
	r.GET("/readyz", h.Readyz)

	v1 := r.Group("/api/v1")
	{
		v1.POST("/audits", middleware.RouteTimeout(10*time.Second), rl.Middleware(), h.CreateAudit)
		v1.GET("/audits", middleware.RouteTimeout(10*time.Second), h.ListAuditsByURL)
		v1.GET("/audits/:id", middleware.RouteTimeout(10*time.Second), h.GetAudit)
		v1.GET("/audits/:id/stream", h.StreamAudit)
	}

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      0, // Required so long-lived SSE streams are not terminated prematurely
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		logger.Info("api-service starting", "port", cfg.Port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("api-service HTTP listener failed", "error", err)
			os.Exit(1)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	logger.Info("shutting down api-service")

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("api-service forced shutdown", "error", err)
		os.Exit(1)
	}
	logger.Info("api-service exited gracefully")
}
