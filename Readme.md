# SitePulse — Distributed Technical SEO Crawler & AI Audit Engine

An event-driven backend platform for crawling multi-page websites in headless Chromium, verifying technical SEO signals and broken links, persisting audit history in PostgreSQL, streaming live progress over **Server-Sent Events (SSE)**, and generating structured AI audit reports via **Google Gemini** and **OpenRouter** with deterministic rule-based fallback.

The React dashboard lives separately in [seo-audit-tool-web](https://github.com/paranietharan/seo-audit-tool-web).

---

## Architecture

```
Client / React UI
   │  POST /api/v1/audits          (202 Accepted + audit_id)
   │  GET  /api/v1/audits/:id/stream (SSE live progress events)
   │  GET  /api/v1/audits/:id        (full summary, pages, report)
   │  GET  /api/v1/audits?url=...    (historical runs + score_delta)
   ▼
┌──────────────────────────────────────────────────────────────────────┐
│ api-service (Go / Gin) — Edge & Job Orchestrator (:8080)             │
│ • Strict ALLOWED_ORIGINS CORS + Vary: Origin + body size limits      │
│ • Redis fixed-window per-IP rate limiting (+ optional X-API-Key)     │
│ • URL normalization, Redis NX idempotency dedup, X-Request-ID + slog │
└──────────────────┬─────────────────────────────────┬─────────────────┘
                   │                                 │
                   ▼                                 ▼
         ┌───────────────────┐             ┌───────────────────┐
         │    PostgreSQL     │             │       Redis       │
         │ audits,           │             │ Streams (queues)  │
         │ audit_pages,      │             │ Pub/Sub (SSE)     │
         │ audit_reports     │             │ Rate limit/Cache  │
         └─────────▲─────────┘             └──┬─────────────┬──┘
                   │                          │             │
                   │       stream:crawl_jobs  │             │ stream:report_jobs
                   │      ┌───────────────────┘             └───────────────────┐
                   │      ▼                                                     ▼
┌──────────────────┴──────────────────────┐   ┌─────────────────────────────────┴──────┐
│ audit-service (Go / Go-Rod Worker)      │   │ report-service (Python / FastAPI)      │
│ • SSRF-pinned egress proxy (half-close) │   │ • Token-budget compactor & sanitizer   │
│ • Bounded BFS crawler + robots/sitemap  │   │ • Native async Gemini + OpenRouter     │
│ • CDP timings (TTFB, FCP, load, bytes)  │   │ • Circuit breaker + heuristic fallback │
│ • Concurrent HEAD/GET broken-link check │   │ • Internal /healthz & /readyz (:8082)  │
│ • Internal /healthz & /readyz (:8081)   │   └────────────────────────────────────────┘
└─────────────────────────────────────────┘
```

---

## Services & Modules

1. **`api-service` (`Go 1.27 / Gin / pgx / go-redis`)**: Owns edge security (CORS allowlist, IP/`X-API-Key` rate limiting, body limits, `X-Request-ID`), URL normalization & SSRF pre-checks, Redis idempotency deduplication, PostgreSQL job queries, historical score-delta calculation, and long-lived SSE progress streaming (`WriteTimeout: 0`, 15s heartbeats).
2. **`audit-service` (`Go 1.27 / Go-Rod / GoQuery`)**: Consumes `stream:crawl_jobs` via a Redis Streams consumer group (`audit-workers`) with `XAutoClaim` stale-job recovery and DLQ routing (`stream:crawl_jobs:dlq`). Crawls up to `max_pages` per domain using bounded BFS concurrency, obeys `robots.txt`, inspects `sitemap.xml`, checks broken links concurrently, captures real CDP navigation timings (`TTFB`, `FCP`, `DOMContentLoaded`), and routes all Chromium and HTTP client traffic through an SSRF-hardened egress proxy.
3. **`report-service` (`Python 3.12 / FastAPI / asyncpg / redis`)**: Consumes `stream:report_jobs` (`report-workers` consumer group). Compacts and sanitizes multi-page crawl telemetry within strict prompt byte budgets, invokes ordered async LLM providers (`GeminiProvider` with `response_schema`, `OpenRouterProvider` via `httpx`) behind per-provider circuit breakers, and falls back deterministically to `build_fallback_report` on provider failure or missing credentials.

---

## Quick Start (Docker Compose)

### 1. Configure Environment
```bash
cp .env.example .env
```

Set either Gemini or OpenRouter credentials in `.env` (if omitted, `report-service` automatically falls back to deterministic rule-based scoring):
```env
GEMINI_API_KEY=your_gemini_key
GEMINI_MODEL=gemini-2.5-flash
# Optional secondary/primary fallback via OpenRouter
OPENROUTER_API_KEY=
OPENROUTER_MODEL=
```

### 2. Start Stack
```bash
docker compose up --build
```

- **API Orchestrator**: `http://localhost:8080`
- **Readiness Probes**:
  - `api-service`: `http://localhost:8080/readyz`
  - `audit-service`: `http://localhost:8081/readyz` (verifies PostgreSQL, Redis, and live Chromium CDP)
  - `report-service`: `http://localhost:8082/readyz` (verifies PostgreSQL and Redis)

---

## v1 API Reference

### 1. Submit Async Audit
`POST /api/v1/audits`

```json
{
  "url": "https://example.com",
  "max_pages": 10,
  "force_refresh": false
}
```

**Response (`202 Accepted`):**
```json
{
  "audit_id": "2c8d1f3a-5a6b-4e8d-9e77-0b1c2d3e4f5a",
  "status": "queued",
  "normalized_url": "https://example.com/",
  "max_pages": 10,
  "cached": false,
  "stream_url": "/api/v1/audits/2c8d1f3a-5a6b-4e8d-9e77-0b1c2d3e4f5a/stream"
}
```

### 2. Stream Live Crawl & Analysis Progress (SSE)
`GET /api/v1/audits/{id}/stream`

Emits `audit_status` events (`queued` → `robots_and_sitemap` → `crawling_pages` → `checking_links` → `aggregating` → `queued_for_report` → `generating_report` → `completed` / `failed`) plus 15-second `: ping` keepalives:
```text
event: audit_status
data: {"audit_id":"...","status":"crawling","stage":"crawling_pages","progress":42,"pages_crawled":4,"max_pages":10,"timestamp":"2026-12-13T12:00:00Z"}
```

### 3. Fetch Full Audit Result
`GET /api/v1/audits/{id}`

Returns job status, `site_summary` (`robots`, `sitemap`, `broken_links`, `duplicate_titles`, `duplicate_meta_descriptions`, `noindex_pages`, `missing_canonical_pages`, `redirect_chains`, `avg_load_ms`, `avg_ttfb_ms`), per-page metrics (`pages`), and the structured SEO `report`.

### 4. Historical Audits & Score Deltas
`GET /api/v1/audits?url=https://example.com&limit=20`

Returns chronological audit runs for the normalized URL including `previous_score` and `score_delta`.

---

## Architecture & Engineering Trade-offs

- **Async Orchestrator + Workers vs Synchronous HTTP Chain**: Crawling multi-page sites with headless Chromium plus LLM synthesis routinely takes 15–60s, causing cascading HTTP timeouts and connection-pool exhaustion in synchronous REST proxies. Splitting `api-service` (fast `202` dispatch + SSE) from Redis Streams workers decouples edge request concurrency from Chromium CPU/memory limits and enables crash recovery (`XAutoClaim`) and dead-letter queues.
- **Socket-Pinned SSRF Egress Proxy (`audit-service`)**: Checking DNS before launching Chromium is vulnerable to DNS rebinding and misses subresource fetches triggered by page JavaScript. Routing all Chromium traffic (`--proxy-server`) through a local Go proxy with a custom `DialContext` (`dialPublic`) validates the resolved `netip.Addr` at TCP connect time across redirects, images, and XHRs, while half-closing (`CloseWrite()`) `CONNECT` tunnels avoids dropping trailing server bytes.
- **URL Idempotency & Cache Deduplication**: Normalized URLs (lowercased scheme/host, stripped fragments and `utm_*` tracking parameters) map to a SHA-256 cache key claimed atomically with Redis `SET NX`. Concurrent clicks or duplicate submissions attach to the active `audit_id` instead of spawning redundant Chromium crawls unless `force_refresh: true` is requested.
- **Token-Budget Compaction & Circuit-Broken LLM Chain**: Dumping full raw link arrays (thousands of URLs) bloats LLM token spend and exposes prompts to scraped-text injection. Compacting crawl telemetry to capped summaries inside explicit `<UNTRUSTED_AUDIT_DATA>` delimiters and chaining `GeminiProvider` → `OpenRouterProvider` → deterministic heuristics keeps reports bounded, resilient, and free of leaked upstream secrets.

---

## Local Verification

```bash
# Go services
cd api-service && GOWORK=off go vet ./... && GOWORK=off go test -race ./...
cd audit-service && GOWORK=off go vet ./... && GOWORK=off go test -race ./...

# Python report worker
cd report-service
python3.12 -m venv .venv && source .venv/bin/activate
pip install -r requirements.txt pytest
python -m pytest -v
```
