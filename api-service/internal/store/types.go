package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

var ErrNotFound = errors.New("audit not found")

// AuditCreateParams holds the fields required to insert a newly queued audit job.
type AuditCreateParams struct {
	ID            string
	URL           string
	NormalizedURL string
	MaxPages      int
	RequestID     string
}

// AuditDetail represents the full status, crawl summary, pages, and SEO report for an audit.
type AuditDetail struct {
	ID            string            `json:"audit_id"`
	URL           string            `json:"url"`
	NormalizedURL string            `json:"normalized_url"`
	MaxPages      int               `json:"max_pages"`
	Status        string            `json:"status"`
	CurrentStage  string            `json:"current_stage"`
	PagesCrawled  int               `json:"pages_crawled"`
	Score         *int              `json:"score,omitempty"`
	ProviderUsed  string            `json:"provider_used,omitempty"`
	SiteSummary   json.RawMessage   `json:"site_summary,omitempty"`
	Pages         []json.RawMessage `json:"pages"`
	Report        json.RawMessage   `json:"report,omitempty"`
	ErrorCode     string            `json:"error_code,omitempty"`
	ErrorMessage  string            `json:"error_message,omitempty"`
	RequestID     string            `json:"request_id,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
	UpdatedAt     time.Time         `json:"updated_at"`
	CompletedAt   *time.Time        `json:"completed_at,omitempty"`
}

// AuditHistoryItem represents a historical audit run with score deltas across runs.
type AuditHistoryItem struct {
	AuditID       string     `json:"audit_id"`
	URL           string     `json:"url"`
	NormalizedURL string     `json:"normalized_url"`
	MaxPages      int        `json:"max_pages"`
	Status        string     `json:"status"`
	PagesCrawled  int        `json:"pages_crawled"`
	Score         *int       `json:"score,omitempty"`
	PreviousScore *int       `json:"previous_score,omitempty"`
	ScoreDelta    *int       `json:"score_delta,omitempty"`
	ProviderUsed  string     `json:"provider_used,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	CompletedAt   *time.Time `json:"completed_at,omitempty"`
}

// AuditRepository defines persistence operations needed by api-service.
type AuditRepository interface {
	CreateAudit(ctx context.Context, params AuditCreateParams) (*AuditDetail, error)
	GetAuditByID(ctx context.Context, auditID string) (*AuditDetail, error)
	ListAuditsByURL(ctx context.Context, normalizedURL string, limit int) ([]AuditHistoryItem, error)
	Ping(ctx context.Context) error
}
