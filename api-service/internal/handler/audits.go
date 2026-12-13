package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/paranietharan/seo-audit-tool/api-service/internal/config"
	"github.com/paranietharan/seo-audit-tool/api-service/internal/middleware"
	"github.com/paranietharan/seo-audit-tool/api-service/internal/queue"
	"github.com/paranietharan/seo-audit-tool/api-service/internal/store"
	"github.com/paranietharan/seo-audit-tool/api-service/internal/urlnorm"
)

// AuditHandler implements the v1 async audit, SSE stream, history, and health endpoints.
type AuditHandler struct {
	repo   store.AuditRepository
	queue  queue.QueueClient
	cfg    *config.Config
	logger *slog.Logger
}

// NewAuditHandler creates an AuditHandler wired to Postgres, Redis, and config.
func NewAuditHandler(
	repo store.AuditRepository,
	q queue.QueueClient,
	cfg *config.Config,
	logger *slog.Logger,
) *AuditHandler {
	return &AuditHandler{
		repo:   repo,
		queue:  q,
		cfg:    cfg,
		logger: logger,
	}
}

type createAuditRequest struct {
	URL          string `json:"url" binding:"required"`
	MaxPages     int    `json:"max_pages"`
	ForceRefresh bool   `json:"force_refresh"`
}

// CreateAudit validates, deduplicates via Redis idempotency, persists to Postgres, and dispatches a crawl job.
func (h *AuditHandler) CreateAudit(c *gin.Context) {
	var req createAuditRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":  "invalid_request",
			"detail": "Request body must be valid JSON with a required 'url' field",
		})
		return
	}

	normalizedURL, err := urlnorm.NormalizeAndValidate(req.URL)
	if err != nil {
		status := http.StatusBadRequest
		code := "invalid_url"
		if errors.Is(err, urlnorm.ErrBlockedTarget) {
			status = http.StatusUnprocessableEntity
			code = "blocked_target"
		}
		c.JSON(status, gin.H{
			"error":  code,
			"detail": err.Error(),
		})
		return
	}

	maxPages := req.MaxPages
	if maxPages <= 0 {
		maxPages = h.cfg.DefaultMaxPages
	}
	if maxPages > h.cfg.MaxPagesLimit {
		maxPages = h.cfg.MaxPagesLimit
	}

	ctx := c.Request.Context()
	cacheKey := urlnorm.CacheKey(normalizedURL, maxPages)

	if !req.ForceRefresh {
		if existing, hit := h.lookupReusableCache(ctx, cacheKey); hit {
			c.JSON(http.StatusAccepted, gin.H{
				"audit_id":       existing.ID,
				"status":         existing.Status,
				"normalized_url": existing.NormalizedURL,
				"max_pages":      existing.MaxPages,
				"cached":         true,
				"stream_url":     fmt.Sprintf("/api/v1/audits/%s/stream", existing.ID),
			})
			return
		}
	}

	auditID := uuid.NewString()
	lockTTL := 180 * time.Second

	if !req.ForceRefresh {
		acquired, lockErr := h.queue.AcquireIdempotency(ctx, cacheKey, auditID, lockTTL)
		if lockErr == nil && !acquired {
			if existing, hit := h.lookupReusableCache(ctx, cacheKey); hit {
				c.JSON(http.StatusAccepted, gin.H{
					"audit_id":       existing.ID,
					"status":         existing.Status,
					"normalized_url": existing.NormalizedURL,
					"max_pages":      existing.MaxPages,
					"cached":         true,
					"stream_url":     fmt.Sprintf("/api/v1/audits/%s/stream", existing.ID),
				})
				return
			}
		}
	} else {
		_ = h.queue.SetCache(ctx, cacheKey, auditID, lockTTL)
	}

	reqID := middleware.GetRequestID(c)
	detail, err := h.repo.CreateAudit(ctx, store.AuditCreateParams{
		ID:            auditID,
		URL:           req.URL,
		NormalizedURL: normalizedURL,
		MaxPages:      maxPages,
		RequestID:     reqID,
	})
	if err != nil {
		_ = h.queue.DeleteCache(ctx, cacheKey)
		h.logger.Error("failed to create audit record", "request_id", reqID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{
			"error":  "persistence_failed",
			"detail": "Unable to persist audit job",
		})
		return
	}

	err = h.queue.EnqueueCrawlJob(ctx, queue.CrawlJob{
		AuditID:   detail.ID,
		URL:       detail.NormalizedURL,
		MaxPages:  detail.MaxPages,
		RequestID: reqID,
	})
	if err != nil {
		_ = h.queue.DeleteCache(ctx, cacheKey)
		h.logger.Error("failed to enqueue crawl job", "request_id", reqID, "audit_id", detail.ID, "error", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error":  "queue_unavailable",
			"detail": "Unable to enqueue audit job",
		})
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"audit_id":       detail.ID,
		"status":         detail.Status,
		"normalized_url": detail.NormalizedURL,
		"max_pages":      detail.MaxPages,
		"cached":         false,
		"stream_url":     fmt.Sprintf("/api/v1/audits/%s/stream", detail.ID),
	})
}

func (h *AuditHandler) lookupReusableCache(ctx context.Context, cacheKey string) (*store.AuditDetail, bool) {
	cachedID, err := h.queue.GetCachedAuditID(ctx, cacheKey)
	if err != nil || cachedID == "" {
		return nil, false
	}
	detail, err := h.repo.GetAuditByID(ctx, cachedID)
	if err != nil || detail.Status == "failed" {
		_ = h.queue.DeleteCache(ctx, cacheKey)
		return nil, false
	}
	return detail, true
}

// GetAudit returns full job metadata, site summary, crawled pages, and SEO report.
func (h *AuditHandler) GetAudit(c *gin.Context) {
	auditID := c.Param("id")
	if _, err := uuid.Parse(auditID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_audit_id", "detail": "Audit ID must be a valid UUID"})
		return
	}

	detail, err := h.repo.GetAuditByID(c.Request.Context(), auditID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found", "detail": "Audit job not found"})
			return
		}
		h.logger.Error("failed to fetch audit", "audit_id", auditID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal_error", "detail": "Unable to fetch audit"})
		return
	}

	c.JSON(http.StatusOK, detail)
}

// ListAuditsByURL returns historical audit runs for a URL including score deltas.
func (h *AuditHandler) ListAuditsByURL(c *gin.Context) {
	rawURL := c.Query("url")
	normalizedURL, err := urlnorm.NormalizeAndValidate(rawURL)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_url", "detail": err.Error()})
		return
	}

	limit := 20
	if rawLimit := c.Query("limit"); rawLimit != "" {
		if parsed, parseErr := strconv.Atoi(rawLimit); parseErr == nil && parsed > 0 {
			limit = parsed
		}
	}

	items, err := h.repo.ListAuditsByURL(c.Request.Context(), normalizedURL, limit)
	if err != nil {
		h.logger.Error("failed to list audit history", "normalized_url", normalizedURL, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal_error", "detail": "Unable to fetch audit history"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"normalized_url": normalizedURL,
		"items":          items,
	})
}

// StreamAudit streams real-time audit progress via Server-Sent Events (SSE).
func (h *AuditHandler) StreamAudit(c *gin.Context) {
	auditID := c.Param("id")
	if _, err := uuid.Parse(auditID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_audit_id", "detail": "Audit ID must be a valid UUID"})
		return
	}

	ctx := c.Request.Context()
	detail, err := h.repo.GetAuditByID(ctx, auditID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found", "detail": "Audit job not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal_error", "detail": "Unable to open stream"})
		return
	}

	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)

	if isTerminalStatus(detail.Status) {
		writeSSEEvent(c.Writer, "audit_status", eventFromDetail(detail))
		c.Writer.Flush()
		return
	}

	// Subscribe before re-reading DB state to avoid missing transitions between read and subscribe.
	sub, err := h.queue.SubscribeAuditEvents(ctx, auditID)
	if err != nil {
		writeSSEEvent(c.Writer, "audit_status", eventFromDetail(detail))
		c.Writer.Flush()
		return
	}
	defer sub.Close()

	if refreshed, refreshErr := h.repo.GetAuditByID(ctx, auditID); refreshErr == nil {
		detail = refreshed
	}
	writeSSEEvent(c.Writer, "audit_status", eventFromDetail(detail))
	c.Writer.Flush()

	if isTerminalStatus(detail.Status) {
		return
	}

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	maxStream := time.NewTimer(5 * time.Minute)
	defer maxStream.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-maxStream.C:
			return
		case <-heartbeat.C:
			_, _ = fmt.Fprint(c.Writer, ": ping\n\n")
			c.Writer.Flush()
		case ev, ok := <-sub.Events():
			if !ok {
				return
			}
			writeSSEEvent(c.Writer, "audit_status", ev)
			c.Writer.Flush()
			if isTerminalStatus(ev.Status) {
				return
			}
		}
	}
}

// Healthz reports process liveness.
func (h *AuditHandler) Healthz(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok", "service": "api-service"})
}

// Readyz verifies downstream PostgreSQL and Redis connectivity.
func (h *AuditHandler) Readyz(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()

	if err := h.repo.Ping(ctx); err != nil {
		h.logger.Warn("readiness check failed: postgres unreachable", "error", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unavailable", "dependency": "postgres"})
		return
	}
	if err := h.queue.Ping(ctx); err != nil {
		h.logger.Warn("readiness check failed: redis unreachable", "error", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unavailable", "dependency": "redis"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ready", "service": "api-service"})
}

func isTerminalStatus(status string) bool {
	return status == "completed" || status == "failed"
}

func eventFromDetail(d *store.AuditDetail) queue.AuditEvent {
	progress := 0
	switch d.Status {
	case "queued":
		progress = 5
	case "crawling":
		progress = 40
	case "analyzing":
		progress = 92
	case "completed", "failed":
		progress = 100
	}
	return queue.AuditEvent{
		AuditID:      d.ID,
		Status:       d.Status,
		Stage:        d.CurrentStage,
		Progress:     progress,
		PagesCrawled: d.PagesCrawled,
		MaxPages:     d.MaxPages,
		Score:        d.Score,
		ErrorCode:    d.ErrorCode,
		ErrorMessage: d.ErrorMessage,
		Timestamp:    time.Now().UTC().Format(time.RFC3339),
	}
}

func writeSSEEvent(w http.ResponseWriter, eventName string, payload queue.AuditEvent) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventName, data)
}
