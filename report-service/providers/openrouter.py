import os
import re
from typing import Optional

import httpx

from models import GeminiReport
from providers.base import LLMProvider


def _strip_json_fences(text: str) -> str:
    text = text.strip()
    match = re.search(r"```(?:json)?\s*([\s\S]*?)\s*```", text)
    if match:
        return match.group(1).strip()
    return text


class OpenRouterProvider(LLMProvider):
    """Async OpenRouter Chat Completions provider with explicit timeouts."""

    name = "openrouter"

    def __init__(
        self,
        api_key: Optional[str] = None,
        model: Optional[str] = None,
        base_url: Optional[str] = None,
        timeout: float = 25.0,
        http_client: Optional[httpx.AsyncClient] = None,
    ) -> None:
        self.api_key = (api_key if api_key is not None else os.getenv("OPENROUTER_API_KEY", "")).strip()
        self.model = (model if model is not None else os.getenv("OPENROUTER_MODEL", "")).strip()
        raw_base = base_url if base_url is not None else os.getenv("OPENROUTER_BASE_URL", "https://openrouter.ai/api/v1")
        self.base_url = raw_base.strip().rstrip("/")
        self.timeout = timeout
        self._owns_client = http_client is None
        self._client = http_client

    def is_configured(self) -> bool:
        return bool(self.api_key and self.model)

    def _get_client(self) -> httpx.AsyncClient:
        if self._client is None:
            self._client = httpx.AsyncClient(timeout=self.timeout)
        return self._client

    async def generate(self, system_prompt: str, user_prompt: str) -> GeminiReport:
        if not self.is_configured():
            raise RuntimeError("OpenRouter provider is not configured")

        client = self._get_client()
        resp = await client.post(
            f"{self.base_url}/chat/completions",
            headers={
                "Authorization": f"Bearer {self.api_key}",
                "Content-Type": "application/json",
            },
            json={
                "model": self.model,
                "temperature": 0.2,
                "response_format": {"type": "json_object"},
                "messages": [
                    {"role": "system", "content": system_prompt},
                    {"role": "user", "content": user_prompt},
                ],
            },
            timeout=self.timeout,
        )
        resp.raise_for_status()
        payload = resp.json()
        choices = payload.get("choices") or []
        if not choices:
            raise ValueError("OpenRouter returned no choices")

        message = choices[0].get("message") or {}
        content = _strip_json_fences(str(message.get("content") or ""))
        if not content:
            raise ValueError("OpenRouter returned empty message content")
        return GeminiReport.model_validate_json(content)

    async def aclose(self) -> None:
        if self._owns_client and self._client is not None:
            await self._client.aclose()
            self._client = None
