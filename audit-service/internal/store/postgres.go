package store

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/paranietharan/seo-audit-tool/audit-service/internal/crawler"
)

// JobStore persists crawl progress, crawled pages, and site summaries.
type JobStore interface {
	UpdateStage(ctx context.Context, auditID, status, stage string, pagesCrawled int) error
	SaveCrawlResults(ctx context.Context, auditID string, result *crawler.CrawlResult) error
	MarkFailed(ctx context.Context, auditID, errorCode, errorMessage string) error
	Ping(ctx context.Context) error
}

// PostgresStore implements JobStore using pgxpool.
type PostgresStore struct {
	pool *pgxpool.Pool
}

// NewPostgresStore creates and verifies a PostgreSQL connection pool.
func NewPostgresStore(ctx context.Context, databaseURL string) (*PostgresStore, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return &PostgresStore{pool: pool}, nil
}

// Close closes the database pool.
func (s *PostgresStore) Close() {
	if s.pool != nil {
		s.pool.Close()
	}
}

// Ping checks PostgreSQL health.
func (s *PostgresStore) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

// UpdateStage updates current audit job status, stage, and crawled page counter.
func (s *PostgresStore) UpdateStage(ctx context.Context, auditID, status, stage string, pagesCrawled int) error {
	const q = `
		UPDATE audits
		SET status = $2,
		    current_stage = $3,
		    pages_crawled = $4,
		    updated_at = NOW()
		WHERE id = $1::uuid
	`
	_, err := s.pool.Exec(ctx, q, auditID, status, stage, pagesCrawled)
	return err
}

// SaveCrawlResults atomically writes crawled page rows and advances the job to analyzing.
func (s *PostgresStore) SaveCrawlResults(ctx context.Context, auditID string, result *crawler.CrawlResult) error {
	summaryJSON, err := json.Marshal(result.Summary)
	if err != nil {
		return err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `DELETE FROM audit_pages WHERE audit_id = $1::uuid`, auditID); err != nil {
		return err
	}

	const insertPage = `
		INSERT INTO audit_pages (audit_id, url, final_url, status_code, load_ms, ttfb_ms, metrics_json)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7::jsonb)
	`
	for _, page := range result.Pages {
		pageJSON, marshalErr := json.Marshal(page)
		if marshalErr != nil {
			return marshalErr
		}
		if _, execErr := tx.Exec(
			ctx,
			insertPage,
			auditID,
			page.URL,
			page.FinalURL,
			page.StatusCode,
			int(page.PageLoadMs),
			int(page.TTFBMs),
			string(pageJSON),
		); execErr != nil {
			return execErr
		}
	}

	const updateAudit = `
		UPDATE audits
		SET status = 'analyzing',
		    current_stage = 'queued_for_report',
		    pages_crawled = $2,
		    site_summary_json = $3::jsonb,
		    updated_at = NOW()
		WHERE id = $1::uuid
	`
	if _, err := tx.Exec(ctx, updateAudit, auditID, result.Summary.PagesCrawled, string(summaryJSON)); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// MarkFailed marks an audit job as failed with a sanitized error code and message.
func (s *PostgresStore) MarkFailed(ctx context.Context, auditID, errorCode, errorMessage string) error {
	const q = `
		UPDATE audits
		SET status = 'failed',
		    current_stage = 'failed',
		    error_code = $2,
		    error_message = $3,
		    updated_at = NOW(),
		    completed_at = NOW()
		WHERE id = $1::uuid
	`
	_, err := s.pool.Exec(ctx, q, auditID, errorCode, errorMessage)
	return err
}
