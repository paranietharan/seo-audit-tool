package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/paranietharan/seo-audit-tool/audit-service/internal/crawler"
	"github.com/paranietharan/seo-audit-tool/audit-service/internal/scraper"
	"github.com/paranietharan/seo-audit-tool/audit-service/internal/store"
)

// CrawlerRunner abstracts crawler.Crawler for worker unit testing.
type CrawlerRunner interface {
	Crawl(ctx context.Context, seedURL string, maxPages int, onProgress func(crawler.ProgressEvent)) (*crawler.CrawlResult, error)
}

// Worker consumes crawl jobs from Redis Streams, persists pages, and dispatches report jobs.
type Worker struct {
	queue        QueueClient
	store        store.JobStore
	crawler      CrawlerRunner
	logger       *slog.Logger
	consumerName string
	concurrency  int
	crawlTimeout time.Duration
	maxRetries   int
}

// NewWorker constructs a crawl Worker.
func NewWorker(
	q QueueClient,
	st store.JobStore,
	c CrawlerRunner,
	logger *slog.Logger,
	consumerName string,
	concurrency int,
	crawlTimeout time.Duration,
) *Worker {
	if concurrency <= 0 {
		concurrency = 2
	}
	if crawlTimeout <= 0 {
		crawlTimeout = 120 * time.Second
	}
	if consumerName == "" {
		consumerName = "audit-worker-1"
	}
	return &Worker{
		queue:        q,
		store:        st,
		crawler:      c,
		logger:       logger,
		consumerName: consumerName,
		concurrency:  concurrency,
		crawlTimeout: crawlTimeout,
		maxRetries:   2,
	}
}

// Run starts consumer goroutines and blocks until ctx is cancelled and in-flight crawls drain.
func (w *Worker) Run(ctx context.Context) error {
	if err := w.queue.EnsureConsumerGroup(ctx); err != nil {
		return err
	}

	var wg sync.WaitGroup

	// Reclaim stale pending jobs periodically in case a previous worker crashed mid-crawl.
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				msgs, err := w.queue.ClaimStaleJobs(ctx, w.consumerName, 3*time.Minute, 5)
				if err != nil {
					if ctx.Err() == nil {
						w.logger.Warn("failed to claim stale crawl jobs", "error", err)
					}
					continue
				}
				for _, msg := range msgs {
					w.ProcessMessage(ctx, msg)
				}
			}
		}
	}()

	for i := 0; i < w.concurrency; i++ {
		workerID := fmt.Sprintf("%s-%d", w.consumerName, i+1)
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			w.consumeLoop(ctx, name)
		}(workerID)
	}

	<-ctx.Done()
	wg.Wait()
	return nil
}

func (w *Worker) consumeLoop(ctx context.Context, consumer string) {
	for {
		if ctx.Err() != nil {
			return
		}
		msg, err := w.queue.ReadJob(ctx, consumer, 2*time.Second)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			w.logger.Warn("error reading crawl_jobs stream", "consumer", consumer, "error", err)
			select {
			case <-time.After(1 * time.Second):
			case <-ctx.Done():
				return
			}
			continue
		}
		if msg == nil {
			continue
		}
		w.ProcessMessage(ctx, *msg)
	}
}

// ProcessMessage executes one crawl job end-to-end, handling stage events, retries, and DLQ fallback.
func (w *Worker) ProcessMessage(parentCtx context.Context, msg StreamMessage) {
	if msg.AuditID == "" || msg.URL == "" {
		_ = w.queue.SendToDLQ(context.Background(), msg, "malformed_message")
		_ = w.queue.AckJob(context.Background(), msg.ID)
		return
	}

	maxPages := msg.MaxPages
	if maxPages <= 0 {
		maxPages = 10
	}

	log := w.logger.With("audit_id", msg.AuditID, "request_id", msg.RequestID, "url", msg.URL)

	if msg.DeliveryCount > int64(w.maxRetries+1) {
		w.failJob(msg, "crawl_failed", "Exceeded maximum crawl delivery retries", true)
		return
	}

	_ = w.store.UpdateStage(parentCtx, msg.AuditID, "crawling", "starting_crawl", 0)
	_ = w.queue.PublishEvent(parentCtx, AuditEvent{
		AuditID:      msg.AuditID,
		Status:       "crawling",
		Stage:        "starting_crawl",
		Progress:     8,
		PagesCrawled: 0,
		MaxPages:     maxPages,
		Message:      "Starting technical SEO crawl",
		Timestamp:    time.Now().UTC().Format(time.RFC3339),
	})

	var (
		result  *crawler.CrawlResult
		lastErr error
	)

	maxAttempts := 1 + w.maxRetries
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if parentCtx.Err() != nil {
			return
		}

		crawlCtx, cancel := context.WithTimeout(parentCtx, w.crawlTimeout)
		lastStage := ""
		result, lastErr = w.crawler.Crawl(crawlCtx, msg.URL, maxPages, func(ev crawler.ProgressEvent) {
			if ev.Stage != lastStage || ev.PagesCrawled > 0 {
				lastStage = ev.Stage
				_ = w.store.UpdateStage(crawlCtx, msg.AuditID, "crawling", ev.Stage, ev.PagesCrawled)
			}
			_ = w.queue.PublishEvent(crawlCtx, AuditEvent{
				AuditID:      msg.AuditID,
				Status:       "crawling",
				Stage:        ev.Stage,
				Progress:     ev.ProgressPct,
				PagesCrawled: ev.PagesCrawled,
				MaxPages:     ev.MaxPages,
				Message:      ev.CurrentURL,
				Timestamp:    time.Now().UTC().Format(time.RFC3339),
			})
		})
		cancel()

		if lastErr == nil {
			break
		}
		if parentCtx.Err() != nil {
			// Worker shutting down; leave message unacked for recovery.
			return
		}

		code, _, permanent := classifyCrawlError(lastErr)
		log.Warn("crawl attempt failed", "attempt", attempt, "error_code", code, "permanent", permanent, "error", lastErr)
		if permanent || attempt == maxAttempts {
			break
		}

		select {
		case <-time.After(time.Duration(attempt) * time.Second):
		case <-parentCtx.Done():
			return
		}
	}

	if lastErr != nil {
		code, safeMsg, _ := classifyCrawlError(lastErr)
		w.failJob(msg, code, safeMsg, true)
		return
	}

	saveCtx, cancelSave := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelSave()

	if err := w.store.SaveCrawlResults(saveCtx, msg.AuditID, result); err != nil {
		log.Error("failed to save crawl results", "error", err)
		w.failJob(msg, "persistence_failed", "Unable to store crawled page metrics", true)
		return
	}

	if err := w.queue.EnqueueReportJob(saveCtx, msg.AuditID, msg.RequestID); err != nil {
		log.Error("failed to enqueue report job", "error", err)
		w.failJob(msg, "queue_failed", "Unable to schedule report generation", true)
		return
	}

	_ = w.queue.PublishEvent(saveCtx, AuditEvent{
		AuditID:      msg.AuditID,
		Status:       "analyzing",
		Stage:        "queued_for_report",
		Progress:     92,
		PagesCrawled: result.Summary.PagesCrawled,
		MaxPages:     maxPages,
		Message:      "Crawl complete; generating AI SEO report",
		Timestamp:    time.Now().UTC().Format(time.RFC3339),
	})

	if err := w.queue.AckJob(saveCtx, msg.ID); err != nil {
		log.Warn("failed to ack crawl job", "message_id", msg.ID, "error", err)
	}
	log.Info("crawl job completed", "pages_crawled", result.Summary.PagesCrawled)
}

func (w *Worker) failJob(msg StreamMessage, errorCode, safeMsg string, sendDLQ bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_ = w.store.MarkFailed(ctx, msg.AuditID, errorCode, safeMsg)
	_ = w.queue.DeleteCacheIfMatches(ctx, cacheKeyForURL(msg.URL, msg.MaxPages), msg.AuditID)
	_ = w.queue.PublishEvent(ctx, AuditEvent{
		AuditID:      msg.AuditID,
		Status:       "failed",
		Stage:        "failed",
		Progress:     100,
		MaxPages:     msg.MaxPages,
		ErrorCode:    errorCode,
		ErrorMessage: safeMsg,
		Message:      safeMsg,
		Timestamp:    time.Now().UTC().Format(time.RFC3339),
	})
	if sendDLQ {
		_ = w.queue.SendToDLQ(ctx, msg, errorCode)
	}
	_ = w.queue.AckJob(ctx, msg.ID)
}

func classifyCrawlError(err error) (code string, safeMessage string, permanent bool) {
	switch {
	case errors.Is(err, scraper.ErrInvalidURL):
		return "invalid_url", "Invalid or unsupported target URL", true
	case errors.Is(err, scraper.ErrBlockedTarget):
		return "blocked_target", "Target host or resolved IP is blocked by security policy", true
	case errors.Is(err, scraper.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return "crawl_timeout", "Target website timed out while loading", true
	default:
		return "crawl_failed", "Failed to crawl target website", false
	}
}

func cacheKeyForURL(normalizedURL string, maxPages int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d", normalizedURL, maxPages)))
	return "cache:audit:" + hex.EncodeToString(sum[:])
}
