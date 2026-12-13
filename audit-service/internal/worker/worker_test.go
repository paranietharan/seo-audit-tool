package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/paranietharan/seo-audit-tool/audit-service/internal/crawler"
	"github.com/paranietharan/seo-audit-tool/audit-service/internal/scraper"
)

type memQueue struct {
	mu          sync.Mutex
	acked       []string
	dlq         []StreamMessage
	reportJobs  []string
	events      []AuditEvent
	deletedKeys []string
}

func (m *memQueue) EnsureConsumerGroup(context.Context) error { return nil }
func (m *memQueue) ReadJob(context.Context, string, time.Duration) (*StreamMessage, error) {
	return nil, nil
}
func (m *memQueue) ClaimStaleJobs(context.Context, string, time.Duration, int64) ([]StreamMessage, error) {
	return nil, nil
}
func (m *memQueue) AckJob(_ context.Context, msgID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.acked = append(m.acked, msgID)
	return nil
}
func (m *memQueue) SendToDLQ(_ context.Context, msg StreamMessage, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dlq = append(m.dlq, msg)
	return nil
}
func (m *memQueue) EnqueueReportJob(_ context.Context, auditID, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reportJobs = append(m.reportJobs, auditID)
	return nil
}
func (m *memQueue) PublishEvent(_ context.Context, ev AuditEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, ev)
	return nil
}
func (m *memQueue) DeleteCacheIfMatches(_ context.Context, cacheKey, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deletedKeys = append(m.deletedKeys, cacheKey)
	return nil
}
func (m *memQueue) Ping(context.Context) error { return nil }

type memStore struct {
	mu           sync.Mutex
	saved        map[string]*crawler.CrawlResult
	failedCode   string
	failedMsg    string
	stageUpdates []string
}

func newMemStore() *memStore {
	return &memStore{saved: make(map[string]*crawler.CrawlResult)}
}
func (m *memStore) UpdateStage(_ context.Context, _, _, stage string, _ int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stageUpdates = append(m.stageUpdates, stage)
	return nil
}
func (m *memStore) SaveCrawlResults(_ context.Context, auditID string, res *crawler.CrawlResult) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saved[auditID] = res
	return nil
}
func (m *memStore) MarkFailed(_ context.Context, _, code, msg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failedCode = code
	m.failedMsg = msg
	return nil
}
func (m *memStore) Ping(context.Context) error { return nil }

type fakeCrawler struct {
	fn func(ctx context.Context, seedURL string, maxPages int, onProgress func(crawler.ProgressEvent)) (*crawler.CrawlResult, error)
}

func (f *fakeCrawler) Crawl(ctx context.Context, seedURL string, maxPages int, onProgress func(crawler.ProgressEvent)) (*crawler.CrawlResult, error) {
	return f.fn(ctx, seedURL, maxPages, onProgress)
}

func TestWorkerProcessesJobAndEnqueuesReport(t *testing.T) {
	q := &memQueue{}
	st := newMemStore()
	c := &fakeCrawler{
		fn: func(_ context.Context, seedURL string, maxPages int, onProgress func(crawler.ProgressEvent)) (*crawler.CrawlResult, error) {
			onProgress(crawler.ProgressEvent{Stage: "crawling_pages", ProgressPct: 45, PagesCrawled: 1, MaxPages: maxPages, CurrentURL: seedURL})
			return &crawler.CrawlResult{
				Summary: crawler.SiteSummary{SeedURL: seedURL, PagesCrawled: 1},
				Pages:   []*scraper.ScrapeResult{{URL: seedURL, FinalURL: seedURL, StatusCode: 200}},
			}, nil
		},
	}

	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	w := NewWorker(q, st, c, logger, "test-worker", 1, 10*time.Second)
	w.ProcessMessage(context.Background(), StreamMessage{
		ID:        "1-0",
		AuditID:   "audit-123",
		URL:       "https://example.com/",
		MaxPages:  5,
		RequestID: "req-1",
	})

	if len(q.acked) != 1 || q.acked[0] != "1-0" {
		t.Fatalf("expected job acked, got %+v", q.acked)
	}
	if len(q.reportJobs) != 1 || q.reportJobs[0] != "audit-123" {
		t.Fatalf("expected report job enqueued, got %+v", q.reportJobs)
	}
	if st.saved["audit-123"] == nil {
		t.Fatal("expected crawl result persisted")
	}
	if len(q.events) < 3 || q.events[len(q.events)-1].Status != "analyzing" {
		t.Fatalf("expected terminal analyzing event, got %+v", q.events)
	}
}

func TestWorkerHandlesBlockedTargetWithoutRetrying(t *testing.T) {
	q := &memQueue{}
	st := newMemStore()
	calls := 0
	c := &fakeCrawler{
		fn: func(context.Context, string, int, func(crawler.ProgressEvent)) (*crawler.CrawlResult, error) {
			calls++
			return nil, errors.Join(scraper.ErrBlockedTarget, errors.New("internal private ip 10.0.0.1"))
		},
	}

	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	w := NewWorker(q, st, c, logger, "test-worker", 1, 10*time.Second)
	w.ProcessMessage(context.Background(), StreamMessage{
		ID:       "2-0",
		AuditID:  "audit-ssrf",
		URL:      "https://evil.test/",
		MaxPages: 5,
	})

	if calls != 1 {
		t.Fatalf("expected SSRF failure not to retry, got %d calls", calls)
	}
	if st.failedCode != "blocked_target" {
		t.Fatalf("expected error_code blocked_target, got %q", st.failedCode)
	}
	if len(q.deletedKeys) != 1 {
		t.Fatalf("expected cache key cleared on failure, got %+v", q.deletedKeys)
	}
	if len(q.dlq) != 1 || len(q.acked) != 1 {
		t.Fatalf("expected message sent to DLQ and acked, dlq=%d acked=%d", len(q.dlq), len(q.acked))
	}
}
