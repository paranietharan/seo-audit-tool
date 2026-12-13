import logging
import os
from contextlib import asynccontextmanager
from typing import AsyncIterator

import asyncpg
import redis.asyncio as aioredis
from fastapi import FastAPI, status
from fastapi.responses import JSONResponse

from logging_config import configure_logging
from worker import ReportWorker

configure_logging(os.getenv("LOG_LEVEL", "INFO"))
logger = logging.getLogger("report-service")


@asynccontextmanager
async def lifespan(app: FastAPI) -> AsyncIterator[None]:
    enable_worker = os.getenv("ENABLE_WORKER", "true").lower() == "true"
    app.state.db_pool = None
    app.state.redis = None
    app.state.worker = None

    if enable_worker:
        database_url = os.getenv(
            "DATABASE_URL",
            "postgres://postgres:postgres@localhost:5432/seo_audit",
        )
        redis_url = os.getenv("REDIS_URL", "redis://localhost:6379/0")

        app.state.db_pool = await asyncpg.create_pool(dsn=database_url, min_size=1, max_size=5)
        app.state.redis = aioredis.from_url(redis_url, decode_responses=True)
        app.state.worker = ReportWorker(app.state.redis, app.state.db_pool)
        await app.state.worker.start()

    try:
        yield
    finally:
        if app.state.worker is not None:
            await app.state.worker.stop()
        if app.state.redis is not None:
            await app.state.redis.aclose()
        if app.state.db_pool is not None:
            await app.state.db_pool.close()


app = FastAPI(
    title="SEO Report Worker",
    description="Async Redis Streams worker generating SEO reports via Gemini, OpenRouter, and rule heuristics",
    version="2.0.0",
    lifespan=lifespan,
)


@app.get("/healthz")
async def healthz():
    return {"status": "ok", "service": "report-service"}


@app.get("/readyz")
async def readyz():
    db_pool = getattr(app.state, "db_pool", None)
    redis_client = getattr(app.state, "redis", None)
    if db_pool is None or redis_client is None:
        return JSONResponse(
            status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
            content={"status": "unavailable"},
        )

    try:
        async with db_pool.acquire() as conn:
            await conn.fetchval("SELECT 1")
    except Exception:
        logger.warning("Readiness check failed: postgres unreachable", exc_info=True)
        return JSONResponse(
            status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
            content={"status": "unavailable", "dependency": "postgres"},
        )

    try:
        await redis_client.ping()
    except Exception:
        logger.warning("Readiness check failed: redis unreachable", exc_info=True)
        return JSONResponse(
            status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
            content={"status": "unavailable", "dependency": "redis"},
        )

    return {"status": "ready", "service": "report-service"}
