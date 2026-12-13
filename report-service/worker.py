import asyncio
import hashlib
import json
import logging
import os
import socket
from datetime import datetime, timezone
from typing import Any, Dict, List, Optional

from providers.chain import ReportGenerator

logger = logging.getLogger("report-service.worker")

STREAM_REPORT_JOBS = "stream:report_jobs"
STREAM_REPORT_JOBS_DLQ = "stream:report_jobs:dlq"
CONSUMER_GROUP_REPORT = "report-workers"

_DELETE_IF_MATCHES_LUA = """
if redis.call("GET", KEYS[1]) == ARGV[1] then
    return redis.call("DEL", KEYS[1])
end
return 0
"""


def cache_key_for_audit(normalized_url: str, max_pages: int) -> str:
    digest = hashlib.sha256(f"{normalized_url}|{max_pages}".encode("utf-8")).hexdigest()
    return f"cache:audit:{digest}"


def _utc_now_iso() -> str:
    return datetime.now(timezone.utc).isoformat()


def _decode_json(value: Any) -> Any:
    if isinstance(value, str):
        return json.loads(value)
    return value


class ReportWorker:
    """Async Redis Streams worker generating SEO reports and updating Postgres + SSE subscribers."""

    def __init__(
        self,
        redis_client: Any,
        db_pool: Any,
        generator: Optional[ReportGenerator] = None,
        consumer_name: Optional[str] = None,
        cache_ttl_seconds: Optional[int] = None,
        concurrency: Optional[int] = None,
    ) -> None:
        self.redis = redis_client
        self.db = db_pool
        self.generator = generator or ReportGenerator()
        self.consumer_name = consumer_name or os.getenv("CONSUMER_NAME") or socket.gethostname()
        self.cache_ttl_seconds = (
            cache_ttl_seconds
            if cache_ttl_seconds is not None
            else int(os.getenv("AUDIT_CACHE_TTL_SECONDS", "900"))
        )
        self.concurrency = (
            concurrency
            if concurrency is not None
            else max(1, int(os.getenv("REPORT_WORKER_CONCURRENCY", "2")))
        )
        self._stop_event = asyncio.Event()
        self._tasks: List[asyncio.Task] = []

    async def ensure_consumer_group(self) -> None:
        try:
            await self.redis.xgroup_create(
                STREAM_REPORT_JOBS,
                CONSUMER_GROUP_REPORT,
                id="0",
                mkstream=True,
            )
        except Exception as exc:
            if "BUSYGROUP" not in str(exc):
                raise

    async def start(self) -> None:
        await self.ensure_consumer_group()
        self._stop_event.clear()
        for idx in range(self.concurrency):
            consumer = f"{self.consumer_name}-{idx + 1}"
            self._tasks.append(asyncio.create_task(self._consume_loop(consumer)))
        self._tasks.append(asyncio.create_task(self._reclaim_stale_loop()))
        logger.info("Report worker started with concurrency=%d", self.concurrency)

    async def stop(self) -> None:
        self._stop_event.set()
        for task in self._tasks:
            task.cancel()
        if self._tasks:
            await asyncio.gather(*self._tasks, return_exceptions=True)
        self._tasks.clear()
        await self.generator.aclose()

    async def _consume_loop(self, consumer: str) -> None:
        while not self._stop_event.is_set():
            try:
                resp = await self.redis.xreadgroup(
                    groupname=CONSUMER_GROUP_REPORT,
                    consumername=consumer,
                    streams={STREAM_REPORT_JOBS: ">"},
                    count=1,
                    block=2000,
                )
                if not resp:
                    continue
                for _, messages in resp:
                    for msg_id, fields in messages:
                        await self.process_message(str(msg_id), fields)
            except asyncio.CancelledError:
                break
            except Exception:
                logger.exception("Error polling report_jobs stream")
                await asyncio.sleep(1.0)

    async def _reclaim_stale_loop(self) -> None:
        while not self._stop_event.is_set():
            try:
                await asyncio.sleep(30.0)
                if self._stop_event.is_set():
                    break
                claimed = await self.redis.xautoclaim(
                    STREAM_REPORT_JOBS,
                    CONSUMER_GROUP_REPORT,
                    f"{self.consumer_name}-reclaim",
                    min_idle_time=180000,
                    start_id="0-0",
                    count=5,
                )
                # redis-py returns (next_start_id, messages, [deleted_ids])
                messages = claimed[1] if len(claimed) > 1 else []
                for msg_id, fields in messages:
                    await self.process_message(str(msg_id), fields)
            except asyncio.CancelledError:
                break
            except Exception:
                logger.warning("Failed to reclaim stale report jobs", exc_info=True)

    async def process_message(self, msg_id: str, fields: Dict[str, Any]) -> None:
        audit_id = str(fields.get("audit_id") or "").strip()
        request_id = str(fields.get("request_id") or "").strip()

        if not audit_id:
            await self._send_dlq(msg_id, fields, "malformed_message")
            await self.redis.xack(STREAM_REPORT_JOBS, CONSUMER_GROUP_REPORT, msg_id)
            return

        normalized_url = ""
        max_pages = 10

        try:
            async with self.db.acquire() as conn:
                audit_row = await conn.fetchrow(
                    """
                    SELECT id::text AS id, normalized_url, max_pages, pages_crawled, site_summary_json
                    FROM audits
                    WHERE id = $1::uuid
                    """,
                    audit_id,
                )
                if audit_row is None:
                    await self._send_dlq(msg_id, fields, "audit_not_found")
                    await self.redis.xack(STREAM_REPORT_JOBS, CONSUMER_GROUP_REPORT, msg_id)
                    return

                normalized_url = str(audit_row["normalized_url"])
                max_pages = int(audit_row["max_pages"] or 10)
                pages_crawled = int(audit_row["pages_crawled"] or 0)
                summary_dict = _decode_json(audit_row["site_summary_json"]) or {}

                page_rows = await conn.fetch(
                    """
                    SELECT metrics_json
                    FROM audit_pages
                    WHERE audit_id = $1::uuid
                    ORDER BY id ASC
                    """,
                    audit_id,
                )
                pages_list = [_decode_json(r["metrics_json"]) for r in page_rows]

                await conn.execute(
                    """
                    UPDATE audits
                    SET status = 'analyzing', current_stage = 'generating_report', updated_at = NOW()
                    WHERE id = $1::uuid
                    """,
                    audit_id,
                )

            await self._publish_event(
                audit_id,
                {
                    "audit_id": audit_id,
                    "status": "analyzing",
                    "stage": "generating_report",
                    "progress": 95,
                    "pages_crawled": pages_crawled,
                    "max_pages": max_pages,
                    "message": "Synthesizing AI SEO report",
                    "timestamp": _utc_now_iso(),
                },
            )

            crawl_data = {"summary": summary_dict, "pages": pages_list}
            report, provider_used = await self.generator.generate_report(crawl_data)

            report_json = report.model_dump_json()
            summary_json = json.dumps(summary_dict)

            async with self.db.acquire() as conn:
                async with conn.transaction():
                    await conn.execute(
                        """
                        INSERT INTO audit_reports (audit_id, provider_used, score, report_json, site_summary_json)
                        VALUES ($1::uuid, $2, $3, $4::jsonb, $5::jsonb)
                        ON CONFLICT (audit_id) DO UPDATE SET
                            provider_used = EXCLUDED.provider_used,
                            score = EXCLUDED.score,
                            report_json = EXCLUDED.report_json,
                            site_summary_json = EXCLUDED.site_summary_json
                        """,
                        audit_id,
                        provider_used,
                        report.score,
                        report_json,
                        summary_json,
                    )
                    await conn.execute(
                        """
                        UPDATE audits
                        SET status = 'completed',
                            current_stage = 'completed',
                            score = $2,
                            updated_at = NOW(),
                            completed_at = NOW()
                        WHERE id = $1::uuid
                        """,
                        audit_id,
                        report.score,
                    )

            if normalized_url:
                await self.redis.set(
                    cache_key_for_audit(normalized_url, max_pages),
                    audit_id,
                    ex=self.cache_ttl_seconds,
                )

            await self._publish_event(
                audit_id,
                {
                    "audit_id": audit_id,
                    "status": "completed",
                    "stage": "completed",
                    "progress": 100,
                    "pages_crawled": pages_crawled,
                    "max_pages": max_pages,
                    "message": "SEO audit completed",
                    "score": report.score,
                    "timestamp": _utc_now_iso(),
                },
            )
            await self.redis.xack(STREAM_REPORT_JOBS, CONSUMER_GROUP_REPORT, msg_id)
            logger.info(
                "Completed report job",
                extra={"audit_id": audit_id, "request_id": request_id, "provider": provider_used},
            )
        except Exception:
            logger.exception(
                "Report worker failed processing audit job",
                extra={"audit_id": audit_id, "request_id": request_id},
            )
            await self._handle_failure(msg_id, fields, audit_id, normalized_url, max_pages)

    async def _handle_failure(
        self,
        msg_id: str,
        fields: Dict[str, Any],
        audit_id: str,
        normalized_url: str,
        max_pages: int,
    ) -> None:
        safe_message = "Failed to generate SEO report"
        try:
            async with self.db.acquire() as conn:
                await conn.execute(
                    """
                    UPDATE audits
                    SET status = 'failed',
                        current_stage = 'failed',
                        error_code = 'report_failed',
                        error_message = $2,
                        updated_at = NOW(),
                        completed_at = NOW()
                    WHERE id = $1::uuid
                    """,
                    audit_id,
                    safe_message,
                )
        except Exception:
            logger.exception("Failed marking audit failed in DB", extra={"audit_id": audit_id})

        if normalized_url:
            try:
                await self.redis.eval(
                    _DELETE_IF_MATCHES_LUA,
                    1,
                    cache_key_for_audit(normalized_url, max_pages),
                    audit_id,
                )
            except Exception:
                logger.warning("Failed clearing cache on failure", extra={"audit_id": audit_id}, exc_info=True)

        await self._publish_event(
            audit_id,
            {
                "audit_id": audit_id,
                "status": "failed",
                "stage": "failed",
                "progress": 100,
                "pages_crawled": 0,
                "max_pages": max_pages,
                "error_code": "report_failed",
                "error_message": safe_message,
                "message": safe_message,
                "timestamp": _utc_now_iso(),
            },
        )
        await self._send_dlq(msg_id, fields, "report_failed")
        await self.redis.xack(STREAM_REPORT_JOBS, CONSUMER_GROUP_REPORT, msg_id)

    async def _publish_event(self, audit_id: str, payload: Dict[str, Any]) -> None:
        try:
            await self.redis.publish(f"pubsub:audit_events:{audit_id}", json.dumps(payload))
        except Exception:
            logger.warning("Failed publishing audit event", extra={"audit_id": audit_id}, exc_info=True)

    async def _send_dlq(self, msg_id: str, fields: Dict[str, Any], reason: str) -> None:
        try:
            await self.redis.xadd(
                STREAM_REPORT_JOBS_DLQ,
                {
                    "original_id": msg_id,
                    "audit_id": str(fields.get("audit_id") or ""),
                    "request_id": str(fields.get("request_id") or ""),
                    "reason": reason,
                    "failed_at": _utc_now_iso(),
                },
                maxlen=5000,
                approximate=True,
            )
        except Exception:
            logger.warning("Failed pushing message to report DLQ", exc_info=True)
