from typing import Any, Dict, List
from models import GeminiReport, Issue


def _is_noindex(page: Dict[str, Any]) -> bool:
    robots_meta = str(page.get("robots_meta") or "").lower()
    x_robots = str(page.get("x_robots_tag") or "").lower()
    return "noindex" in robots_meta or "noindex" in x_robots


def build_fallback_report(crawl_data: Dict[str, Any]) -> GeminiReport:
    """Generate a deterministic rule-based SEO report when LLM providers are unavailable."""
    raw_pages = crawl_data.get("pages") if isinstance(crawl_data, dict) else None
    summary_dict = crawl_data.get("summary") if isinstance(crawl_data, dict) else None

    if isinstance(raw_pages, list) and raw_pages:
        primary_page = raw_pages[0] if isinstance(raw_pages[0], dict) else {}
        pages = [p for p in raw_pages if isinstance(p, dict)]
    else:
        primary_page = crawl_data if isinstance(crawl_data, dict) else {}
        pages = [primary_page] if primary_page else []

    summary_data = summary_dict if isinstance(summary_dict, dict) else {}
    target_url = (
        summary_data.get("seed_url")
        or primary_page.get("url")
        or "the website"
    )

    score = 100
    issues: List[Issue] = []
    quick_wins: List[str] = []
    strengths: List[str] = []

    status_code = int(primary_page.get("status_code") or 0)
    if status_code >= 500:
        score -= 30
        issues.append(Issue(
            severity="critical",
            category="Availability",
            description=f"Primary URL returned HTTP {status_code} server error.",
            recommendation="Resolve upstream server errors immediately so crawlers and users receive HTTP 200.",
        ))
        quick_wins.append("Fix the HTTP 5xx response on the landing page.")
    elif 400 <= status_code < 500:
        score -= 25
        issues.append(Issue(
            severity="critical",
            category="Availability",
            description=f"Primary URL returned HTTP {status_code} client error.",
            recommendation="Restore the page or configure a 301 redirect to a live canonical URL.",
        ))
        quick_wins.append(f"Resolve HTTP {status_code} status on the target URL.")
    elif 200 <= status_code < 300:
        strengths.append(f"Primary URL returned healthy HTTP {status_code} status.")

    # Indexing directives
    noindex_pages = summary_data.get("noindex_pages") or []
    if _is_noindex(primary_page):
        score -= 20
        issues.append(Issue(
            severity="critical",
            category="Indexing",
            description="Primary page includes a 'noindex' directive (meta robots or X-Robots-Tag).",
            recommendation="Remove 'noindex' if this page should appear in search engine results.",
        ))
        quick_wins.append("Remove the noindex directive from the primary page.")
    elif noindex_pages:
        score -= 10
        issues.append(Issue(
            severity="warning",
            category="Indexing",
            description=f"{len(noindex_pages)} crawled subpage(s) carry a 'noindex' directive.",
            recommendation="Verify that excluded subpages are intentionally non-indexable.",
        ))

    # Title tag
    title = str(primary_page.get("title") or "").strip()
    if not title:
        score -= 20
        issues.append(Issue(
            severity="critical",
            category="On-Page SEO",
            description="Page is missing a <title> tag.",
            recommendation="Add a descriptive <title> tag (50-60 characters) containing primary keywords.",
        ))
        quick_wins.append("Add a concise, keyword-rich <title> tag.")
    else:
        strengths.append(f"Title tag is present ({len(title)} characters).")

    # Meta description
    meta_desc = str(primary_page.get("meta_description") or "").strip()
    if not meta_desc:
        score -= 15
        issues.append(Issue(
            severity="warning",
            category="Meta Tags",
            description="Missing meta description tag.",
            recommendation="Add a compelling meta description (120-160 characters) summarizing page content.",
        ))
        quick_wins.append("Write a relevant meta description to improve snippet click-through rates.")
    else:
        strengths.append("Meta description is configured.")

    # Headings
    h1_count = int(primary_page.get("h1_count") or 0)
    if h1_count == 0:
        score -= 15
        issues.append(Issue(
            severity="critical",
            category="Headings Structure",
            description="No <h1> heading found on the primary page.",
            recommendation="Add exactly one main <h1> heading describing the primary topic.",
        ))
        quick_wins.append("Add a single, prominent <h1> heading to the page.")
    elif h1_count > 1:
        score -= 5
        issues.append(Issue(
            severity="warning",
            category="Headings Structure",
            description=f"Multiple <h1> headings found ({h1_count}).",
            recommendation="Use a single <h1> and subordinate <h2>/<h3> tags for hierarchy.",
        ))
    else:
        strengths.append("Single <h1> heading structure implemented.")

    # Mobile viewport
    if not str(primary_page.get("viewport_meta") or "").strip():
        score -= 10
        issues.append(Issue(
            severity="warning",
            category="Mobile Usability",
            description="Missing <meta name='viewport'> tag.",
            recommendation="Add <meta name='viewport' content='width=device-width, initial-scale=1'> for mobile indexing.",
        ))
        quick_wins.append("Add a responsive viewport meta tag.")
    else:
        strengths.append("Mobile viewport meta tag is configured.")

    # Thin content check (only penalize when primary page actually loaded 2xx or status wasn't 4xx/5xx)
    word_count = int(primary_page.get("word_count") or 0)
    if (status_code == 0 or 200 <= status_code < 400) and word_count < 150:
        score -= 8
        issues.append(Issue(
            severity="warning",
            category="Content",
            description=f"Thin body copy detected ({word_count} words on primary page).",
            recommendation="Expand main body content with helpful, crawlable copy (aim for 300+ words where appropriate).",
        ))

    # OpenGraph completeness
    if not str(primary_page.get("og_title") or "").strip() or not str(primary_page.get("og_description") or "").strip():
        score -= 5
        issues.append(Issue(
            severity="info",
            category="Social & OpenGraph",
            description="Incomplete OpenGraph metadata (og:title / og:description).",
            recommendation="Add og:title, og:description, and og:image tags for rich social link previews.",
        ))
    else:
        strengths.append("OpenGraph title and description metadata are configured.")

    # Images missing alt
    missing_alt_count = int(
        summary_data.get("total_missing_alt")
        if "total_missing_alt" in summary_data
        else len(primary_page.get("images_missing_alt") or [])
    )
    if missing_alt_count > 0:
        score -= min(15, missing_alt_count * 3)
        issues.append(Issue(
            severity="warning",
            category="Accessibility & Media",
            description=f"{missing_alt_count} image(s) missing alt attributes.",
            recommendation="Add descriptive alt text to content images and alt='' only to decorative images.",
        ))
        quick_wins.append(f"Add descriptive alt attributes to {missing_alt_count} image(s).")
    elif pages:
        strengths.append("All inspected images specify alt attributes.")

    # Structured data
    has_sd = any(bool(p.get("has_structured_data", False)) for p in pages)
    if not has_sd:
        score -= 10
        issues.append(Issue(
            severity="info",
            category="Structured Data",
            description="No JSON-LD schema structured data found.",
            recommendation="Add Schema.org JSON-LD markup (Organization, WebPage, Article, etc.) to enable rich results.",
        ))
    else:
        strengths.append("Schema.org JSON-LD structured data detected.")

    # Canonical
    canonical = str(primary_page.get("canonical_url") or "").strip()
    if not canonical:
        score -= 5
        issues.append(Issue(
            severity="info",
            category="Indexing",
            description="Canonical URL tag is missing on the primary page.",
            recommendation="Specify a <link rel='canonical'> tag to consolidate duplicate URLs.",
        ))
    else:
        strengths.append("Canonical link element is configured.")

    # Performance (Load & TTFB)
    load_ms = int(summary_data.get("avg_load_ms") or primary_page.get("page_load_ms") or 0)
    ttfb_ms = int(summary_data.get("avg_ttfb_ms") or primary_page.get("ttfb_ms") or 0)
    if load_ms > 3000:
        score -= 15
        issues.append(Issue(
            severity="warning",
            category="Performance",
            description=f"Slow page load timing detected ({load_ms} ms).",
            recommendation="Compress assets, defer render-blocking JS/CSS, and enable CDN caching.",
        ))
    elif load_ms > 0:
        strengths.append(f"Fast page load timing ({load_ms} ms).")

    if ttfb_ms > 800:
        score -= 5
        issues.append(Issue(
            severity="warning",
            category="Performance",
            description=f"High Time to First Byte ({ttfb_ms} ms).",
            recommendation="Optimize server response latency, database queries, or edge caching.",
        ))

    # Multi-page site signals
    if summary_data:
        broken_links = summary_data.get("broken_links") or []
        if broken_links:
            score -= min(20, len(broken_links) * 5)
            issues.append(Issue(
                severity="critical",
                category="Links",
                description=f"{len(broken_links)} broken link(s) detected across crawled pages.",
                recommendation="Fix or remove broken 4xx/5xx links to preserve crawl budget and user trust.",
            ))
            quick_wins.append(f"Repair or remove {len(broken_links)} broken link(s).")

        dup_titles = summary_data.get("duplicate_titles") or []
        if dup_titles:
            score -= min(10, len(dup_titles) * 5)
            issues.append(Issue(
                severity="warning",
                category="On-Page SEO",
                description=f"{len(dup_titles)} duplicate <title> group(s) found across crawled pages.",
                recommendation="Give every indexable page a unique, descriptive <title>.",
            ))

        dup_metas = summary_data.get("duplicate_meta_descriptions") or []
        if dup_metas:
            score -= min(5, len(dup_metas) * 3)
            issues.append(Issue(
                severity="info",
                category="Meta Tags",
                description=f"{len(dup_metas)} duplicate meta description group(s) found across crawled pages.",
                recommendation="Write distinct meta descriptions tailored to each page's intent.",
            ))

        robots_info = summary_data.get("robots")
        if isinstance(robots_info, dict) and not robots_info.get("found", False):
            score -= 5
            issues.append(Issue(
                severity="info",
                category="Crawlability",
                description="No /robots.txt file found at origin root.",
                recommendation="Publish a /robots.txt file with crawl directives and a Sitemap reference.",
            ))

        sitemap_info = summary_data.get("sitemap")
        if isinstance(sitemap_info, dict) and not sitemap_info.get("found", False):
            score -= 5
            issues.append(Issue(
                severity="info",
                category="Crawlability",
                description="No valid XML sitemap detected.",
                recommendation="Expose an XML sitemap at /sitemap.xml and link it from /robots.txt.",
            ))

    score = max(0, min(100, score))
    summary = (
        f"Rule-based SEO audit evaluated {target_url} across {max(1, len(pages))} page(s) "
        f"with an overall score of {score}/100."
    )

    return GeminiReport(
        score=score,
        summary=summary,
        issues=issues,
        quick_wins=quick_wins,
        strengths=strengths,
    )
