import { responseErrorMessage } from './responseError.js'
import React, { useState, useEffect, useRef } from 'react'
import UrlForm from './components/UrlForm'
import ScoreGauge from './components/ScoreGauge'
import IssuesTable from './components/IssuesTable'
import ReportCards from './components/ReportCards'
import AuditAccordion from './components/AuditAccordion'

const API_BASE_URL = (import.meta.env.VITE_API_URL || '/api').replace(/\/+$/, '')
const STORAGE_KEY = 'seo_audit_history'
const POLL_INTERVAL_MS = 2000
const POLL_TIMEOUT_MS = 180000

function normalizeAuditDetail(detail) {
  const primaryPage = Array.isArray(detail?.pages) && detail.pages.length > 0 ? detail.pages[0] : null
  const summary = detail?.site_summary || {}
  const audit = {
    ...(summary && typeof summary === 'object' ? summary : {}),
    ...(primaryPage && typeof primaryPage === 'object' ? primaryPage : {}),
    url: detail?.normalized_url || detail?.url || primaryPage?.url || '',
  }

  return {
    detail,
    audit,
    report: detail?.report || null,
  }
}

export default function App() {
  const [loading, setLoading] = useState(false)
  const [progress, setProgress] = useState(null)
  const [error, setError] = useState(null)
  const [data, setData] = useState(null)
  const [history, setHistory] = useState([])

  const eventSourceRef = useRef(null)
  const pollTimerRef = useRef(null)
  const activeAuditIdRef = useRef(null)

  const cleanupTracking = () => {
    activeAuditIdRef.current = null
    if (eventSourceRef.current) {
      eventSourceRef.current.close()
      eventSourceRef.current = null
    }
    if (pollTimerRef.current) {
      clearTimeout(pollTimerRef.current)
      pollTimerRef.current = null
    }
  }

  useEffect(() => {
    try {
      const saved = localStorage.getItem(STORAGE_KEY)
      if (saved) {
        setHistory(JSON.parse(saved))
      }
    } catch (e) {
      console.error('Failed to load history from localStorage', e)
    }
    return () => cleanupTracking()
  }, [])

  const saveToHistory = (auditResult) => {
    try {
      const item = {
        url: auditResult.audit?.url,
        score: auditResult.report?.score,
        date: new Date().toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }),
        data: auditResult,
      }
      setHistory((prev) => {
        const updated = [item, ...prev.filter((h) => h.url !== item.url)].slice(0, 5)
        try {
          localStorage.setItem(STORAGE_KEY, JSON.stringify(updated))
        } catch (err) {
          console.error('Failed to save to localStorage', err)
        }
        return updated
      })
    } catch (e) {
      console.error('Failed to save to localStorage', e)
    }
  }

  const fetchAuditDetail = async (auditId) => {
    const response = await fetch(`${API_BASE_URL}/v1/audits/${encodeURIComponent(auditId)}`)
    if (!response.ok) {
      throw new Error(await responseErrorMessage(response))
    }
    return response.json()
  }

  const finalizeCompletedAudit = async (auditId) => {
    try {
      const detail = await fetchAuditDetail(auditId)
      if (activeAuditIdRef.current !== auditId) return
      const normalized = normalizeAuditDetail(detail)
      if (!normalized.report) {
        throw new Error(detail?.error_message || 'Audit completed without a generated report')
      }
      setData(normalized)
      saveToHistory(normalized)
    } catch (err) {
      if (activeAuditIdRef.current === auditId) {
        setError(err.message || 'Failed to load completed audit report')
      }
    } finally {
      if (activeAuditIdRef.current === auditId) {
        cleanupTracking()
        setLoading(false)
      }
    }
  }

  const startPollingFallback = (auditId, startedAt = Date.now()) => {
    if (activeAuditIdRef.current !== auditId) return

    const poll = async () => {
      if (activeAuditIdRef.current !== auditId) return

      if (Date.now() - startedAt > POLL_TIMEOUT_MS) {
        cleanupTracking()
        setError('Timed out waiting for audit completion')
        setLoading(false)
        return
      }

      try {
        const detail = await fetchAuditDetail(auditId)
        if (activeAuditIdRef.current !== auditId) return

        setProgress({
          status: detail.status,
          stage: detail.current_stage || detail.status,
          progress: detail.status === 'completed' || detail.status === 'failed' ? 100 : detail.status === 'analyzing' ? 92 : detail.status === 'crawling' ? 40 : 10,
          pages_crawled: detail.pages_crawled ?? 0,
          max_pages: detail.max_pages ?? 0,
        })

        if (detail.status === 'completed') {
          await finalizeCompletedAudit(auditId)
          return
        }
        if (detail.status === 'failed') {
          cleanupTracking()
          setError(detail.error_message || 'Audit failed')
          setLoading(false)
          return
        }
      } catch (err) {
        if (activeAuditIdRef.current !== auditId) return
        cleanupTracking()
        setError(err.message || 'Failed while polling audit status')
        setLoading(false)
        return
      }

      pollTimerRef.current = setTimeout(poll, POLL_INTERVAL_MS)
    }

    pollTimerRef.current = setTimeout(poll, POLL_INTERVAL_MS)
  }

  const startStreamTracking = (auditId) => {
    const streamUrl = `${API_BASE_URL}/v1/audits/${encodeURIComponent(auditId)}/stream`
    const es = new EventSource(streamUrl)
    eventSourceRef.current = es
    const startedAt = Date.now()
    let settled = false

    const handleStatusEvent = (event) => {
      if (activeAuditIdRef.current !== auditId) return
      try {
        const ev = JSON.parse(event.data)
        setProgress({
          status: ev.status,
          stage: ev.stage || ev.status,
          progress: typeof ev.progress === 'number' ? ev.progress : 0,
          pages_crawled: ev.pages_crawled ?? 0,
          max_pages: ev.max_pages ?? 0,
        })

        if (ev.status === 'completed') {
          settled = true
          es.close()
          if (eventSourceRef.current === es) eventSourceRef.current = null
          finalizeCompletedAudit(auditId)
        } else if (ev.status === 'failed') {
          settled = true
          cleanupTracking()
          setError(ev.error_message || 'Audit failed')
          setLoading(false)
        }
      } catch (err) {
        console.error('Failed to parse SSE audit_status event', err)
      }
    }

    es.addEventListener('audit_status', handleStatusEvent)
    es.onerror = () => {
      if (settled || activeAuditIdRef.current !== auditId) return
      es.close()
      if (eventSourceRef.current === es) eventSourceRef.current = null
      startPollingFallback(auditId, startedAt)
    }
  }

  const handleAuditSubmit = async (url) => {
    cleanupTracking()
    setLoading(true)
    setError(null)
    setData(null)
    setProgress({ status: 'queued', stage: 'queued', progress: 5, pages_crawled: 0, max_pages: 0 })

    try {
      const response = await fetch(`${API_BASE_URL}/v1/audits`, {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
        },
        body: JSON.stringify({ url }),
      })

      if (!response.ok) {
        throw new Error(await responseErrorMessage(response))
      }

      const createRes = await response.json()
      const auditId = createRes.audit_id
      if (!auditId) {
        throw new Error('Server did not return an audit_id')
      }

      activeAuditIdRef.current = auditId
      setProgress({
        status: createRes.status || 'queued',
        stage: createRes.status || 'queued',
        progress: createRes.status === 'completed' ? 100 : 5,
        pages_crawled: 0,
        max_pages: createRes.max_pages ?? 0,
      })

      if (createRes.status === 'completed') {
        await finalizeCompletedAudit(auditId)
        return
      }

      if (createRes.status === 'failed') {
        const detail = await fetchAuditDetail(auditId)
        cleanupTracking()
        setError(detail?.error_message || 'Audit failed')
        setLoading(false)
        return
      }

      startStreamTracking(auditId)
    } catch (err) {
      cleanupTracking()
      setError(err.message || 'Failed to connect to the audit service')
      setLoading(false)
    }
  }

  const handleExportJSON = () => {
    if (!data) return
    const payload = data.detail || data
    const blob = new Blob([JSON.stringify(payload, null, 2)], { type: 'application/json' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    const hostname = data.audit?.url ? new URL(data.audit.url).hostname : 'seo-audit'
    a.href = url
    a.download = `${hostname}-seo-report.json`
    a.click()
    URL.revokeObjectURL(url)
  }

  return (
    <div className="max-w-6xl mx-auto px-4 py-12">
      {/* Header */}
      <header className="text-center mb-10">
        <div className="inline-flex items-center gap-2 px-3 py-1 bg-emerald-500/10 border border-emerald-500/20 rounded-full text-xs font-semibold text-emerald-400 mb-4">
          <span className="w-2 h-2 rounded-full bg-emerald-400 animate-pulse"></span>
          AI-Powered Technical SEO Engine
        </div>
        <h1 className="text-4xl sm:text-5xl font-extrabold tracking-tight bg-gradient-to-r from-emerald-400 to-sky-400 bg-clip-text text-transparent mb-3">
          SEO Auditor & Analyzer
        </h1>
        <p className="text-slate-400 max-w-xl mx-auto text-sm sm:text-base">
          Submit any website URL to perform a full technical DOM audit, extract core web signals, and generate AI-driven action plans.
        </p>
      </header>

      <main className="space-y-10">
        <UrlForm onSubmit={handleAuditSubmit} loading={loading} />

        {/* Recent History Quick Bar */}
        {history.length > 0 && !loading && (
          <div className="flex items-center gap-2 flex-wrap justify-center text-xs text-slate-400">
            <span className="font-semibold text-slate-500">Recent:</span>
            {history.map((h, idx) => (
              <button
                key={idx}
                onClick={() => setData(h.data)}
                className="px-2.5 py-1 bg-slate-800 hover:bg-slate-700 border border-slate-700 rounded-md text-slate-300 transition-colors flex items-center gap-1.5"
              >
                <span className="truncate max-w-[140px]">{h.url}</span>
                <span className={`font-bold ${h.score >= 70 ? 'text-emerald-400' : h.score >= 50 ? 'text-amber-400' : 'text-rose-400'}`}>
                  {h.score}
                </span>
              </button>
            ))}
          </div>
        )}

        {/* Loading Spinner + Live SSE Progress */}
        {loading && (
          <div className="flex flex-col items-center justify-center py-16 px-6 space-y-4 bg-slate-800/30 rounded-2xl border border-slate-800">
            <svg className="animate-spin h-10 w-10 text-emerald-400" fill="none" viewBox="0 0 24 24">
              <circle className="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" strokeWidth="4" />
              <path className="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4zm2 5.291A7.962 7.962 0 014 12H0c0 3.042 1.135 5.824 3 7.938l3-2.647z" />
            </svg>
            <div className="text-center space-y-1">
              <p className="text-slate-200 font-semibold text-sm">
                {progress?.stage
                  ? `Running audit (${progress.stage})...`
                  : 'Scraping DOM & Generating AI SEO Report...'}
              </p>
              <p className="text-slate-500 text-xs">
                {progress?.max_pages > 0
                  ? `Crawled ${progress.pages_crawled} / ${progress.max_pages} pages — ${progress.progress}% complete`
                  : 'Rendering page in headless Chromium and analyzing SEO signals'}
              </p>
            </div>
            {progress && (
              <div className="w-full max-w-md bg-slate-800 rounded-full h-2 overflow-hidden border border-slate-700/60">
                <div
                  className="bg-emerald-400 h-full transition-all duration-300"
                  style={{ width: `${Math.min(100, Math.max(5, progress.progress || 0))}%` }}
                />
              </div>
            )}
          </div>
        )}

        {/* Error Alert */}
        {error && (
          <div className="w-full max-w-3xl mx-auto bg-rose-500/10 border border-rose-500/30 p-5 rounded-xl flex items-start gap-3 shadow-lg">
            <svg className="w-6 h-6 text-rose-400 shrink-0 mt-0.5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
              <path strokeLinecap="round" strokeLinejoin="round" strokeWidth="2" d="M12 9v2m0 4h.01m-6.938 4h13.856c1.54 0 2.502-1.667 1.732-3L13.732 4c-.77-1.333-2.694-1.333-3.464 0L3.34 16c-.77 1.333.192 3 1.732 3z" />
            </svg>
            <div className="space-y-1">
              <h4 className="font-bold text-rose-400 text-sm">Audit Request Failed</h4>
              <p className="text-xs text-rose-300 break-words leading-relaxed">{error}</p>
            </div>
          </div>
        )}

        {/* Report Results */}
        {data && data.report && (
          <div className="space-y-8 animate-fadeIn">
            {/* Header / Actions Bar */}
            <div className="flex flex-col sm:flex-row sm:items-center justify-between gap-4 bg-slate-800/80 border border-slate-700/60 p-4 rounded-xl">
              <div>
                <span className="text-xs text-slate-400 block font-medium">Audited Target:</span>
                <a
                  href={data.audit?.url}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="text-sm font-bold text-emerald-400 hover:underline break-all"
                >
                  {data.audit?.url}
                </a>
              </div>
              <button
                onClick={handleExportJSON}
                className="px-4 py-2 bg-slate-700 hover:bg-slate-600 text-slate-200 text-xs font-semibold rounded-lg transition-colors flex items-center justify-center gap-1.5 self-start sm:self-auto"
              >
                <svg className="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                  <path strokeLinecap="round" strokeLinejoin="round" strokeWidth="2" d="M4 16v1a3 3 0 003 3h10a3 3 0 003-3v-1m-4-4l-4 4m0 0l-4-4m4 4V4" />
                </svg>
                Export JSON Report
              </button>
            </div>

            {/* Score & Summary */}
            <div className="grid grid-cols-1 md:grid-cols-3 gap-6 items-stretch">
              <ScoreGauge score={data.report.score} />

              <div className="md:col-span-2 bg-slate-800 border border-slate-700 rounded-xl p-6 shadow-lg flex flex-col justify-center">
                <h3 className="text-base font-bold text-slate-100 mb-2 flex items-center gap-2">
                  <svg className="w-5 h-5 text-sky-400" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                    <path strokeLinecap="round" strokeLinejoin="round" strokeWidth="2" d="M9 12h6m-6 4h6m2 5H7a2 2 0 01-2-2V5a2 2 0 012-2h5.586a1 1 0 01.707.293l5.414 5.414a1 1 0 01.293.707V19a2 2 0 01-2 2z" />
                  </svg>
                  Executive SEO Summary
                </h3>
                <p className="text-sm leading-relaxed text-slate-300">
                  {data.report.summary}
                </p>
              </div>
            </div>

            {/* Quick Wins & Strengths */}
            <ReportCards
              quickWins={data.report.quick_wins}
              strengths={data.report.strengths}
            />

            {/* Detailed Issues Table */}
            <IssuesTable issues={data.report.issues} />

            {/* Raw Technical Accordion */}
            <AuditAccordion audit={data.audit} />
          </div>
        )}
      </main>

      <footer className="mt-20 pt-8 border-t border-slate-800 text-center text-xs text-slate-500">
        &copy; {new Date().getFullYear()} SEO Audit Tool &bull; Powered by Google Gemini & Go-Rod Headless Engine
      </footer>
    </div>
  )
}
