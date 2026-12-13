import asyncio
import json
import os
from unittest.mock import AsyncMock, MagicMock, patch

from fastapi.testclient import TestClient

from main import app
from models import GeminiReport
from worker import ReportWorker, STREAM_REPORT_JOBS, STREAM_REPORT_JOBS_DLQ, cache_key_for_audit


class _FakeTx:
    async def __aenter__(self):
        return self

    async def __aexit__(self, exc_type, exc, tb):
        return False


class _FakeAcquire:
    def __init__(self, conn):
        self.conn = conn

    async def __aenter__(self):
        return self.conn

    async def __aexit__(self, exc_type, exc, tb):
        return False


def test_worker_processes_report_job_end_to_end():
    conn = MagicMock()
    conn.transaction.return_value = _FakeTx()
    conn.fetchrow = AsyncMock(
        return_value={
            "id": "11111111-1111-1111-1111-111111111111",
            "normalized_url": "https://example.com/",
            "max_pages": 5,
            "pages_crawled": 1,
            "site_summary_json": json.dumps({"seed_url": "https://example.com/", "pages_crawled": 1}),
        }
    )
    conn.fetch = AsyncMock(
        return_value=[
            {"metrics_json": json.dumps({"url": "https://example.com/", "status_code": 200, "title": "Example"})}
        ]
    )
    conn.execute = AsyncMock()

    db_pool = MagicMock()
    db_pool.acquire.return_value = _FakeAcquire(conn)

    redis_client = MagicMock()
    redis_client.publish = AsyncMock()
    redis_client.set = AsyncMock()
    redis_client.xack = AsyncMock()
    redis_client.xadd = AsyncMock()

    generator = MagicMock()
    generator.generate_report = AsyncMock(
        return_value=(GeminiReport(score=92, summary="Great site"), "gemini:gemini-2.5-flash")
    )

    worker = ReportWorker(redis_client, db_pool, generator=generator, cache_ttl_seconds=600)
    asyncio.run(worker.process_message("10-0", {"audit_id": "11111111-1111-1111-1111-111111111111", "request_id": "req-1"}))

    expected_key = cache_key_for_audit("https://example.com/", 5)
    redis_client.set.assert_awaited_once_with(expected_key, "11111111-1111-1111-1111-111111111111", ex=600)
    redis_client.xack.assert_awaited_once_with(STREAM_REPORT_JOBS, "report-workers", "10-0")

    published_payloads = [json.loads(call.args[1]) for call in redis_client.publish.await_args_list]
    assert published_payloads[-1]["status"] == "completed"
    assert published_payloads[-1]["score"] == 92


def test_worker_sanitizes_failures_and_sends_dlq():
    conn = MagicMock()
    conn.fetchrow = AsyncMock(
        return_value={
            "id": "22222222-2222-2222-2222-222222222222",
            "normalized_url": "https://example.com/",
            "max_pages": 10,
            "pages_crawled": 1,
            "site_summary_json": "{}",
        }
    )
    conn.fetch = AsyncMock(return_value=[])
    conn.execute = AsyncMock()

    db_pool = MagicMock()
    db_pool.acquire.return_value = _FakeAcquire(conn)

    redis_client = MagicMock()
    redis_client.publish = AsyncMock()
    redis_client.eval = AsyncMock()
    redis_client.xack = AsyncMock()
    redis_client.xadd = AsyncMock()

    generator = MagicMock()
    generator.generate_report = AsyncMock(side_effect=RuntimeError("secret-db-password-leak"))

    worker = ReportWorker(redis_client, db_pool, generator=generator)
    asyncio.run(worker.process_message("20-0", {"audit_id": "22222222-2222-2222-2222-222222222222", "request_id": "req-2"}))

    # Error message sent to SSE and DB must not expose raw internal exception
    last_event = json.loads(redis_client.publish.await_args_list[-1].args[1])
    assert last_event["status"] == "failed"
    assert last_event["error_code"] == "report_failed"
    assert "secret-db-password-leak" not in last_event["error_message"]

    redis_client.eval.assert_awaited_once()
    assert redis_client.xadd.await_args.args[0] == STREAM_REPORT_JOBS_DLQ
    redis_client.xack.assert_awaited_once_with(STREAM_REPORT_JOBS, "report-workers", "20-0")


def test_healthz_and_readyz_endpoints():
    with patch.dict(os.environ, {"ENABLE_WORKER": "false"}):
        with TestClient(app) as client:
            assert client.get("/healthz").status_code == 200
            # Without DB/Redis wired, /readyz returns 503 safely
            assert client.get("/readyz").status_code == 503

            conn = MagicMock()
            conn.fetchval = AsyncMock(return_value=1)
            db_pool = MagicMock()
            db_pool.acquire.return_value = _FakeAcquire(conn)
            db_pool.close = AsyncMock()
            redis_client = MagicMock()
            redis_client.ping = AsyncMock(return_value=True)
            redis_client.aclose = AsyncMock()

            app.state.db_pool = db_pool
            app.state.redis = redis_client
            ready = client.get("/readyz")
            assert ready.status_code == 200
            assert ready.json()["status"] == "ready"
