import logging
import os
from typing import Any, Dict, List, Optional, Tuple

from compactor import build_prompt, compact_audit_payload
from fallback import build_fallback_report
from models import GeminiReport
from providers.base import CircuitBreaker, LLMProvider
from providers.gemini import GeminiProvider
from providers.openrouter import OpenRouterProvider

logger = logging.getLogger("report-service.providers")


class ReportGenerator:
    """Orchestrates ordered LLM providers with circuit breaking and deterministic fallback."""

    def __init__(
        self,
        providers: Optional[List[LLMProvider]] = None,
        failure_threshold: int = 3,
        recovery_timeout: float = 60.0,
    ) -> None:
        if providers is None:
            providers = self._build_default_providers()
        self.providers = providers
        self.breakers: Dict[str, CircuitBreaker] = {
            p.name: CircuitBreaker(failure_threshold=failure_threshold, recovery_timeout=recovery_timeout)
            for p in providers
        }

    @staticmethod
    def _build_default_providers() -> List[LLMProvider]:
        order_raw = os.getenv("LLM_PROVIDER_ORDER", "gemini,openrouter")
        order = [item.strip().lower() for item in order_raw.split(",") if item.strip()]
        timeout_sec = float(os.getenv("LLM_TIMEOUT_SECONDS", "25"))

        registry = {
            "gemini": lambda: GeminiProvider(timeout=timeout_sec),
            "openrouter": lambda: OpenRouterProvider(timeout=timeout_sec),
        }
        providers: List[LLMProvider] = []
        seen = set()
        for name in order:
            if name in registry and name not in seen:
                providers.append(registry[name]())
                seen.add(name)
        return providers

    async def generate_report(self, crawl_data: Dict[str, Any]) -> Tuple[GeminiReport, str]:
        """Generate an SEO report using configured providers, falling back deterministically."""
        compacted = compact_audit_payload(crawl_data)
        system_prompt, user_prompt = build_prompt(compacted)

        for provider in self.providers:
            if not provider.is_configured():
                continue
            breaker = self.breakers.setdefault(provider.name, CircuitBreaker())
            if not breaker.allow_request():
                logger.warning("Skipping provider %s because circuit breaker is open", provider.name)
                continue

            try:
                report = await provider.generate(system_prompt, user_prompt)
                breaker.record_success()
                return report, f"{provider.name}:{provider.model}"
            except Exception:
                breaker.record_failure()
                logger.warning("LLM provider %s failed; trying next fallback", provider.name, exc_info=True)

        return build_fallback_report(crawl_data), "fallback"

    async def aclose(self) -> None:
        for provider in self.providers:
            await provider.aclose()
