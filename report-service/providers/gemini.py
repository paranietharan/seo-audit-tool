import asyncio
import os
from typing import Optional

from google import genai
from google.genai import types

from models import GeminiReport
from providers.base import LLMProvider


class GeminiProvider(LLMProvider):
    """Native async Google Gemini provider using structured response_schema output."""

    name = "gemini"

    def __init__(
        self,
        api_key: Optional[str] = None,
        model: Optional[str] = None,
        timeout: float = 25.0,
    ) -> None:
        self.api_key = (api_key if api_key is not None else os.getenv("GEMINI_API_KEY", "")).strip()
        self.model = (model if model is not None else os.getenv("GEMINI_MODEL", "")).strip()
        self.timeout = timeout
        self._client: Optional[genai.Client] = None

    def is_configured(self) -> bool:
        return bool(self.api_key and self.model)

    def _get_client(self) -> genai.Client:
        if self._client is None:
            self._client = genai.Client(api_key=self.api_key)
        return self._client

    async def generate(self, system_prompt: str, user_prompt: str) -> GeminiReport:
        if not self.is_configured():
            raise RuntimeError("Gemini provider is not configured")

        client = self._get_client()
        coro = client.aio.models.generate_content(
            model=self.model,
            contents=user_prompt,
            config=types.GenerateContentConfig(
                system_instruction=system_prompt,
                response_mime_type="application/json",
                response_schema=GeminiReport,
                temperature=0.2,
            ),
        )
        response = await asyncio.wait_for(coro, timeout=self.timeout)
        raw_text = (getattr(response, "text", None) or "").strip()
        if not raw_text:
            raise ValueError("Gemini returned an empty response")
        return GeminiReport.model_validate_json(raw_text)

    async def aclose(self) -> None:
        if self._client is not None:
            close_fn = getattr(self._client, "close", None)
            if callable(close_fn):
                close_fn()
            self._client = None
