package store

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed sql/001_init.sql
var initSchemaSQL string

// PostgresStore implements AuditRepository using pgxpool.
type PostgresStore struct {
	pool *pgxpool.Pool
}

// NewPostgresStore connects to PostgreSQL and configures a connection pool.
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

// Close releases all pooled database connections.
func (s *PostgresStore) Close() {
	if s.pool != nil {
		s.pool.Close()
	}
}

// EnsureSchema runs idempotent DDL setup for local/dev startup safety.
func (s *PostgresStore) EnsureSchema(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, initSchemaSQL)
	return err
}

// Ping checks PostgreSQL connectivity.
func (s *PostgresStore) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

// CreateAudit inserts a new queued audit row.
func (s *PostgresStore) CreateAudit(ctx context.Context, params AuditCreateParams) (*AuditDetail, error) {
	const query = `
		INSERT INTO audits (id, url, normalized_url, max_pages, status, current_stage, request_id)
		VALUES ($1, $2, $3, $4, 'queued', 'queued', $5)
		RETURNING id::text, url, normalized_url, max_pages, status, current_stage, pages_crawled, created_at, updated_at
	`
	detail := &AuditDetail{
		Pages: make([]json.RawMessage, 0),
	}
	err := s.pool.QueryRow(ctx, query,
		params.ID,
		params.URL,
		params.NormalizedURL,
		params.MaxPages,
		params.RequestID,
	).Scan(
		&detail.ID,
		&detail.URL,
		&detail.NormalizedURL,
		&detail.MaxPages,
		&detail.Status,
		&detail.CurrentStage,
		&detail.PagesCrawled,
		&detail.CreatedAt,
		&detail.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	detail.RequestID = params.RequestID
	return detail, nil
}

// GetAuditByID loads audit metadata, crawled page metrics, and the AI/fallback report.
func (s *PostgresStore) GetAuditByID(ctx context.Context, auditID string) (*AuditDetail, error) {
	const auditQuery = `
		SELECT
			a.id::text,
			a.url,
			a.normalized_url,
			a.max_pages,
			a.status,
			a.current_stage,
			a.pages_crawled,
			a.score,
			COALESCE(ar.provider_used, ''),
			COALESCE(ar.site_summary_json, a.site_summary_json),
			ar.report_json,
			COALESCE(a.error_code, ''),
			COALESCE(a.error_message, ''),
			a.request_id,
			a.created_at,
			a.updated_at,
			a.completed_at
		FROM audits a
		LEFT JOIN audit_reports ar ON ar.audit_id = a.id
		WHERE a.id = $1::uuid
	`

	detail := &AuditDetail{
		Pages: make([]json.RawMessage, 0),
	}
	var summaryBytes, reportBytes []byte

	err := s.pool.QueryRow(ctx, auditQuery, auditID).Scan(
		&detail.ID,
		&detail.URL,
		&detail.NormalizedURL,
		&detail.MaxPages,
		&detail.Status,
		&detail.CurrentStage,
		&detail.PagesCrawled,
		&detail.Score,
		&detail.ProviderUsed,
		&summaryBytes,
		&reportBytes,
		&detail.ErrorCode,
		&detail.ErrorMessage,
		&detail.RequestID,
		&detail.CreatedAt,
		&detail.UpdatedAt,
		&detail.CompletedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	if len(summaryBytes) > 0 {
		detail.SiteSummary = json.RawMessage(summaryBytes)
	}
	if len(reportBytes) > 0 {
		detail.Report = json.RawMessage(reportBytes)
	}

	const pagesQuery = `
		SELECT metrics_json
		FROM audit_pages
		WHERE audit_id = $1::uuid
		ORDER BY id ASC
	`
	rows, err := s.pool.Query(ctx, pagesQuery, auditID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var raw []byte
		if scanErr := rows.Scan(&raw); scanErr != nil {
			return nil, scanErr
		}
		detail.Pages = append(detail.Pages, json.RawMessage(raw))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return detail, nil
}

// ListAuditsByURL returns historical audit runs for normalizedURL with score deltas between consecutive completed runs.
func (s *PostgresStore) ListAuditsByURL(ctx context.Context, normalizedURL string, limit int) ([]AuditHistoryItem, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}

	const query = `
		SELECT
			a.id::text,
			a.url,
			a.normalized_url,
			a.max_pages,
			a.status,
			a.pages_crawled,
			a.score,
			COALESCE(ar.provider_used, ''),
			a.created_at,
			a.completed_at
		FROM audits a
		LEFT JOIN audit_reports ar ON ar.audit_id = a.id
		WHERE a.normalized_url = $1
		ORDER BY a.created_at DESC
		LIMIT $2
	`
	rows, err := s.pool.Query(ctx, query, normalizedURL, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]AuditHistoryItem, 0)
	for rows.Next() {
		var item AuditHistoryItem
		if scanErr := rows.Scan(
			&item.AuditID,
			&item.URL,
			&item.NormalizedURL,
			&item.MaxPages,
			&item.Status,
			&item.PagesCrawled,
			&item.Score,
			&item.ProviderUsed,
			&item.CreatedAt,
			&item.CompletedAt,
		); scanErr != nil {
			return nil, scanErr
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	ComputeScoreDeltas(items)
	return items, nil
}

// ComputeScoreDeltas populates PreviousScore and ScoreDelta for descending-sorted history items.
func ComputeScoreDeltas(items []AuditHistoryItem) {
	for i := range items {
		if items[i].Score == nil {
			continue
		}
		for j := i + 1; j < len(items); j++ {
			if items[j].Score != nil {
				prev := *items[j].Score
				delta := *items[i].Score - prev
				items[i].PreviousScore = &prev
				items[i].ScoreDelta = &delta
				break
			}
		}
	}
}
