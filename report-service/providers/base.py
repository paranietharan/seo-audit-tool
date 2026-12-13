import time
from abc import ABC, abstractmethod
from models import GeminiReport


class CircuitBreaker:
    """Simple async-safe failure counter opening for recovery_timeout seconds after repeated errors."""

    def __init__(self, failure_threshold: int = 3, recovery_timeout: float = 60.0) -> None:
        self.failure_threshold = failure_threshold
        self.recovery_timeout = recovery_timeout
        self._failures = 0
        self._opened_at: float | None = None

    def allow_request(self) -> bool:
        if self._opened_at is None:
            return True
        if (time.monotonic() - self._opened_at) >= self.recovery_timeout:
            return True
        return False

    def record_success(self) -> None:
        self._failures = 0
        self._opened_at = None

    def record_failure(self) -> None:
        self._failures += 1
        if self._failures >= self.failure_threshold:
            self._opened_at = time.monotonic()

    @property
    def is_open(self) -> bool:
        return not self.allow_request()


class LLMProvider(ABC):
    """Abstract async LLM provider generating validated SEO audit reports."""

    name: str
    model: str

    @abstractmethod
    def is_configured(self) -> bool:
        """Return True if credentials and model configuration are available."""

    @abstractmethod
    async def generate(self, system_prompt: str, user_prompt: str) -> GeminiReport:
        """Generate and validate a GeminiReport or raise an exception on failure."""

    async def aclose(self) -> None:
        """Clean up underlying network clients on worker shutdown."""
        return None
