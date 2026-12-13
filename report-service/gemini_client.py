from typing import Any, Dict

from fallback import build_fallback_report
from models import GeminiReport
from providers.chain import ReportGenerator


def _fallback_rule_based_report(audit_data: Dict[str, Any]) -> GeminiReport:
    """Backward-compatible wrapper around deterministic fallback scoring."""
    return build_fallback_report(audit_data)


async def generate_report_async(audit_data: Dict[str, Any]) -> GeminiReport:
    """Generate an SEO report via configured async LLM providers with rule-based fallback."""
    generator = ReportGenerator()
    try:
        report, _ = await generator.generate_report(audit_data)
        return report
    finally:
        await generator.aclose()
