# SEO Audit Tool

An asynchronous, multi-service backend for crawling web pages in headless Chromium, inspecting technical SEO signals and broken links, storing audit history in PostgreSQL, streaming live job progress via Server-Sent Events (SSE), and generating structured SEO reports using Google Gemini, OpenRouter, and a deterministic fallback scorer.

---

## Running with Make

First copy the sample environment file and set any required values:

```bash
cp .env.example .env
```

### Database Only (PostgreSQL & Redis)

```bash
make db-up      # Start PostgreSQL and Redis containers
make db-down    # Stop and remove PostgreSQL and Redis containers
```

### Database + All Services

```bash
make build      # Build (or rebuild) all service Docker images
make up         # Start PostgreSQL, Redis, audit-service, report-service, api-service, and web (http://localhost:3000)
make down       # Stop and remove all containers
```

### Web Frontend

The React + Vite frontend lives in [`web/`](web/) and is served via Nginx on `http://localhost:3000` (configurable via `WEB_PORT`) when running Docker Compose, proxying `/api/*` requests and SSE streams to `api-service`.

### Database + Services + Migrations

```bash
make up-migrate    # Start DB/Redis, apply migrations/*.sql, and start all services
make down-migrate  # Stop all containers and remove volumes
make migrate       # Apply migrations/*.sql to a running PostgreSQL container
```

---

## Configuration

Configure these variables in `.env` (see [.env.example](.env.example)):

| Variable | Default | Description |
| --- | --- | --- |
| `POSTGRES_USER` | `postgres` | PostgreSQL username |
| `POSTGRES_PASSWORD` | `postgres` | PostgreSQL password |
| `POSTGRES_DB` | `seo_audit` | PostgreSQL database name |
| `DATABASE_URL` | `postgres://postgres:postgres@postgres:5432/seo_audit?sslmode=disable` | PostgreSQL connection URI |
| `REDIS_URL` | `redis://redis:6379/0` | Redis connection URI |
| `ALLOWED_ORIGINS` | `http://localhost:3000,http://127.0.0.1:3000` | Comma-separated CORS origin allowlist |
| `RATE_LIMIT_RPM` | `20` | Anonymous per-IP requests per minute |
| `API_KEY_RATE_LIMIT_RPM` | `120` | Authenticated `X-API-Key` requests per minute |
| `API_KEYS` | *(empty)* | Optional comma-separated API keys for higher limits |
| `MAX_BODY_BYTES` | `65536` | Maximum HTTP request body size in bytes |
| `DEFAULT_MAX_PAGES` | `10` | Default `max_pages` crawl budget when omitted |
| `MAX_PAGES_LIMIT` | `25` | Upper cap enforced on `max_pages` per audit |
| `DEBUG` | `false` | Enables Gin debug mode in `api-service` when `true` |
| `WORKER_CONCURRENCY` | `2` | Concurrent crawl workers in `audit-service` |
| `CRAWL_TIMEOUT_SECONDS` | `120` | Per-audit crawl timeout in seconds |
| `REPORT_WORKER_CONCURRENCY` | `2` | Concurrent report workers in `report-service` |
| `AUDIT_CACHE_TTL_SECONDS` | `900` | Completed audit cache TTL in seconds |
| `LOG_LEVEL` | `INFO` | Logging verbosity for `report-service` |
| `LLM_PROVIDER_ORDER` | `gemini,openrouter` | Ordered LLM providers before deterministic fallback |
| `LLM_TIMEOUT_SECONDS` | `25` | Per-provider LLM request timeout in seconds |
| `GEMINI_API_KEY` | *(empty)* | Google Gemini API key |
| `GEMINI_MODEL` | *(empty)* | Gemini model name (e.g. `gemini-2.5-flash`) |
| `OPENROUTER_API_KEY` | *(empty)* | OpenRouter API key |
| `OPENROUTER_MODEL` | *(empty)* | OpenRouter model identifier |
| `OPENROUTER_BASE_URL` | `https://openrouter.ai/api/v1` | OpenRouter API base URL |

When running services standalone outside Docker Compose, you can also override `PORT`, `CHROMIUM_PATH`, `CONSUMER_NAME`, and `ENABLE_WORKER`.
