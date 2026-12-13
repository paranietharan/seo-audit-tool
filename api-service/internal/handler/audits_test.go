package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/paranietharan/seo-audit-tool/api-service/internal/config"
	"github.com/paranietharan/seo-audit-tool/api-service/internal/middleware"
	"github.com/paranietharan/seo-audit-tool/api-service/internal/queue"
	"github.com/paranietharan/seo-audit-tool/api-service/internal/store"
)

type memRepo struct {
	mu      sync.Mutex
	audits  map[string]*store.AuditDetail
	pingErr error
}

func newMemRepo() *memRepo {
	return &memRepo{audits: make(map[string]*store.AuditDetail)}
}

func (m *memRepo) CreateAudit(_ context.Context, p store.AuditCreateParams) (*store.AuditDetail, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	d := &store.AuditDetail{
		ID:            p.ID,
		URL:           p.URL,
		NormalizedURL: p.NormalizedURL,
		MaxPages:      p.MaxPages,
		Status:        "queued",
		CurrentStage:  "queued",
		Pages:         make([]json.RawMessage, 0),
		RequestID:     p.RequestID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	m.audits[p.ID] = d
	return d, nil
}

func (m *memRepo) GetAuditByID(_ context.Context, id string) (*store.AuditDetail, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.audits[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *d
	return &cp, nil
}

func (m *memRepo) ListAuditsByURL(_ context.Context, normalizedURL string, _ int) ([]store.AuditHistoryItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := make([]store.AuditHistoryItem, 0)
	for _, a := range m.audits {
		if a.NormalizedURL == normalizedURL {
			items = append(items, store.AuditHistoryItem{
				AuditID:       a.ID,
				URL:           a.URL,
				NormalizedURL: a.NormalizedURL,
				MaxPages:      a.MaxPages,
				Status:        a.Status,
				PagesCrawled:  a.PagesCrawled,
				Score:         a.Score,
				CreatedAt:     a.CreatedAt,
			})
		}
	}
	store.ComputeScoreDeltas(items)
	return items, nil
}

func (m *memRepo) Ping(_ context.Context) error { return m.pingErr }

type memQueue struct {
	mu      sync.Mutex
	cache   map[string]string
	jobs    []queue.CrawlJob
	subCh   chan queue.AuditEvent
	pingErr error
}

func newMemQueue() *memQueue {
	return &memQueue{
		cache: make(map[string]string),
		subCh: make(chan queue.AuditEvent, 8),
	}
}

func (q *memQueue) GetCachedAuditID(_ context.Context, key string) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.cache[key], nil
}

func (q *memQueue) AcquireIdempotency(_ context.Context, key, auditID string, _ time.Duration) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, exists := q.cache[key]; exists {
		return false, nil
	}
	q.cache[key] = auditID
	return true, nil
}

func (q *memQueue) SetCache(_ context.Context, key, auditID string, _ time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.cache[key] = auditID
	return nil
}

func (q *memQueue) DeleteCache(_ context.Context, key string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.cache, key)
	return nil
}

func (q *memQueue) EnqueueCrawlJob(_ context.Context, job queue.CrawlJob) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.jobs = append(q.jobs, job)
	return nil
}

type memSub struct {
	ch chan queue.AuditEvent
}

func (s *memSub) Events() <-chan queue.AuditEvent { return s.ch }
func (s *memSub) Close() error                    { return nil }

func (q *memQueue) SubscribeAuditEvents(_ context.Context, _ string) (queue.EventSubscription, error) {
	return &memSub{ch: q.subCh}, nil
}

func (q *memQueue) IncrementWindow(_ context.Context, _ string, _ time.Duration) (int64, error) {
	return 1, nil
}

func (q *memQueue) Ping(_ context.Context) error { return q.pingErr }

func setupRouter(repo *memRepo, q *memQueue) *gin.Engine {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{DefaultMaxPages: 10, MaxPagesLimit: 25}
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	h := NewAuditHandler(repo, q, cfg, logger)

	r := gin.New()
	r.Use(middleware.RequestID())
	r.POST("/api/v1/audits", h.CreateAudit)
	r.GET("/api/v1/audits/:id", h.GetAudit)
	r.GET("/api/v1/audits/:id/stream", h.StreamAudit)
	r.GET("/api/v1/audits", h.ListAuditsByURL)
	r.GET("/healthz", h.Healthz)
	r.GET("/readyz", h.Readyz)
	return r
}

func TestCreateAuditValidationAndIdempotency(t *testing.T) {
	repo := newMemRepo()
	q := newMemQueue()
	r := setupRouter(repo, q)

	// Blocked SSRF target returns 422
	reqSSRF := httptest.NewRequest(http.MethodPost, "/api/v1/audits", bytes.NewBufferString(`{"url":"http://127.0.0.1/admin"}`))
	reqSSRF.Header.Set("Content-Type", "application/json")
	recSSRF := httptest.NewRecorder()
	r.ServeHTTP(recSSRF, reqSSRF)
	if recSSRF.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for loopback target, got %d", recSSRF.Code)
	}

	// First valid submission returns 202 with cached=false
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/audits", bytes.NewBufferString(`{"url":"HTTPS://Example.com/?utm_source=x"}`))
	req1.Header.Set("Content-Type", "application/json")
	rec1 := httptest.NewRecorder()
	r.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d (%s)", rec1.Code, rec1.Body.String())
	}

	var body1 map[string]any
	_ = json.Unmarshal(rec1.Body.Bytes(), &body1)
	if body1["cached"] != false {
		t.Fatalf("expected cached=false on first call, got %v", body1["cached"])
	}
	if body1["normalized_url"] != "https://example.com/" {
		t.Fatalf("expected normalized_url https://example.com/, got %v", body1["normalized_url"])
	}

	// Duplicate submission hits idempotency cache (cached=true, only 1 job enqueued)
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/audits", bytes.NewBufferString(`{"url":"https://example.com"}`))
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on duplicate, got %d", rec2.Code)
	}
	var body2 map[string]any
	_ = json.Unmarshal(rec2.Body.Bytes(), &body2)
	if body2["cached"] != true || body2["audit_id"] != body1["audit_id"] {
		t.Fatalf("expected cached hit returning original audit_id, got %+v", body2)
	}
	if len(q.jobs) != 1 {
		t.Fatalf("expected only 1 enqueued crawl job, got %d", len(q.jobs))
	}

	// force_refresh=true enqueues a new job
	req3 := httptest.NewRequest(http.MethodPost, "/api/v1/audits", bytes.NewBufferString(`{"url":"https://example.com","force_refresh":true}`))
	req3.Header.Set("Content-Type", "application/json")
	rec3 := httptest.NewRecorder()
	r.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on force_refresh, got %d", rec3.Code)
	}
	if len(q.jobs) != 2 {
		t.Fatalf("expected 2 enqueued crawl jobs after force_refresh, got %d", len(q.jobs))
	}
}

func TestStreamAuditLifecycleAndReadyz(t *testing.T) {
	repo := newMemRepo()
	q := newMemQueue()
	r := setupRouter(repo, q)

	auditID := uuid.NewString()
	_, _ = repo.CreateAudit(context.Background(), store.AuditCreateParams{
		ID:            auditID,
		URL:           "https://example.com",
		NormalizedURL: "https://example.com/",
		MaxPages:      5,
	})

	score := 88
	q.subCh <- queue.AuditEvent{
		AuditID:  auditID,
		Status:   "crawling",
		Stage:    "crawling_pages",
		Progress: 50,
	}
	q.subCh <- queue.AuditEvent{
		AuditID:  auditID,
		Status:   "completed",
		Stage:    "completed",
		Progress: 100,
		Score:    &score,
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/audits/"+auditID+"/stream", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 SSE response, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream Content-Type, got %q", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"stage":"queued"`) || !strings.Contains(body, `"status":"completed"`) {
		t.Fatalf("expected initial queued and terminal completed SSE events, got %s", body)
	}

	// Readyz reports 503 without leaking connection strings when Redis is down
	q.pingErr = errors.New("redis://secret-host:6379 refused")
	reqReady := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	recReady := httptest.NewRecorder()
	r.ServeHTTP(recReady, reqReady)
	if recReady.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when redis down, got %d", recReady.Code)
	}
	if strings.Contains(recReady.Body.String(), "secret-host") {
		t.Fatalf("readyz leaked internal dependency details: %s", recReady.Body.String())
	}
}

func TestScoreDeltasHistory(t *testing.T) {
	s1, s2 := 89, 72
	items := []store.AuditHistoryItem{
		{AuditID: "2", Score: &s1},
		{AuditID: "running", Score: nil},
		{AuditID: "1", Score: &s2},
	}
	store.ComputeScoreDeltas(items)

	if items[0].PreviousScore == nil || *items[0].PreviousScore != 72 {
		t.Fatalf("expected previous score 72, got %+v", items[0].PreviousScore)
	}
	if items[0].ScoreDelta == nil || *items[0].ScoreDelta != 17 {
		t.Fatalf("expected score delta +17, got %+v", items[0].ScoreDelta)
	}
}
