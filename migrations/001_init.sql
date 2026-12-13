-- 001_init.sql: Persistent schema for async SEO audit jobs, crawled pages, and AI reports.

CREATE TABLE IF NOT EXISTS audits (
    id                UUID PRIMARY KEY,
    url               TEXT NOT NULL,
    normalized_url    TEXT NOT NULL,
    max_pages         INTEGER NOT NULL DEFAULT 10,
    status            TEXT NOT NULL DEFAULT 'queued',
    current_stage     TEXT NOT NULL DEFAULT 'queued',
    pages_crawled     INTEGER NOT NULL DEFAULT 0,
    score             INTEGER NULL,
    site_summary_json JSONB NULL,
    error_code        TEXT NULL,
    error_message     TEXT NULL,
    request_id        TEXT NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at      TIMESTAMPTZ NULL
);

CREATE TABLE IF NOT EXISTS audit_pages (
    id           BIGSERIAL PRIMARY KEY,
    audit_id     UUID NOT NULL REFERENCES audits(id) ON DELETE CASCADE,
    url          TEXT NOT NULL,
    final_url    TEXT NOT NULL,
    status_code  INTEGER NOT NULL DEFAULT 0,
    load_ms      INTEGER NOT NULL DEFAULT 0,
    ttfb_ms      INTEGER NOT NULL DEFAULT 0,
    metrics_json JSONB NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS audit_reports (
    audit_id          UUID PRIMARY KEY REFERENCES audits(id) ON DELETE CASCADE,
    provider_used     TEXT NOT NULL,
    score             INTEGER NOT NULL,
    report_json       JSONB NOT NULL,
    site_summary_json JSONB NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_audits_normalized_url_created_at
    ON audits (normalized_url, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_audit_pages_audit_id
    ON audit_pages (audit_id);
