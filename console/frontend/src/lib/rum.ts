// Privacy-preserving Web Vitals collection for the four main routes.
//
// Only the canonical route label and coarse attribution (element tag/id and
// event name, never text, URL, query, cookie or token) are recorded. Sampling
// is decided once per document load before observers start; the default sink
// keeps metrics in-page unless a relative same-origin endpoint is configured.

export type VitalName = 'LCP' | 'INP' | 'CLS'
export type VitalRating = 'good' | 'needs-improvement' | 'poor'
export type MainRoute = '/' | '/qubes' | '/monitoring' | '/jobs'

export interface VitalMetric {
  name: VitalName
  value: number
  rating: VitalRating
  route: MainRoute
  pageLoadId: string
  attribution: Record<string, string | number>
}

export type VitalSink = (metric: VitalMetric) => void

export interface VitalSummary {
  value: number
  attribution: Record<string, string | number>
}

export interface RumEnvironment {
  VITE_RUM_SAMPLE_RATE?: string
  VITE_RUM_ENDPOINT?: string
}

export const DEFAULT_SAMPLE_RATE = 0.1

const ROUTES: Record<string, MainRoute> = {
  '': '/',
  dashboard: '/',
  qubes: '/qubes',
  monitoring: '/monitoring',
  jobs: '/jobs',
}

const THRESHOLDS: Record<VitalName, [number, number]> = {
  LCP: [2500, 4000],
  INP: [200, 500],
  CLS: [0.1, 0.25],
}

export function routeForLocation(location: string): MainRoute | null {
  const key = location.replace(/^#/, '').replace(/^\/+/, '')
  return Object.hasOwn(ROUTES, key) ? ROUTES[key] : null
}

export function ratingFor(name: VitalName, value: number): VitalRating {
  const [good, poor] = THRESHOLDS[name]
  if (value <= good) return 'good'
  if (value <= poor) return 'needs-improvement'
  return 'poor'
}

export function parseSampleRate(raw: string | undefined): number {
  if (raw === undefined || raw.trim() === '') return DEFAULT_SAMPLE_RATE
  const value = Number(raw)
  if (!Number.isFinite(value) || value < 0 || value > 1) return 0
  return value
}

export function shouldSample(random: () => number, rate: number): boolean {
  if (!(rate > 0)) return false
  if (rate >= 1) return true
  return random() < rate
}

export function rumEndpointAllowed(endpoint: string | undefined): string | null {
  if (!endpoint) return null
  const value = endpoint.trim()
  if (!value.startsWith('/')) return null
  if (/[\u0000-\u001f\u007f\\]/.test(value)) return null
  const base =
    typeof location !== 'undefined' && location.origin && location.origin !== 'null'
      ? location.origin
      : 'http://localhost'
  let parsed: URL
  let baseOrigin: string
  try {
    parsed = new URL(value, base)
    baseOrigin = new URL(base).origin
  } catch {
    return null
  }
  if (parsed.origin !== baseOrigin) return null
  if (parsed.username || parsed.password) return null
  return value
}

function elementLabel(node: unknown): string {
  if (!node || typeof node !== 'object') return 'unknown'
  const el = node as { tagName?: unknown; id?: unknown }
  const tag = typeof el.tagName === 'string' ? el.tagName.toLowerCase() : ''
  const safeTag = /^[a-z0-9-]{1,32}$/.test(tag) ? tag : 'unknown'
  const id = typeof el.id === 'string' && /^[A-Za-z0-9_-]{1,64}$/.test(el.id) ? `#${el.id}` : ''
  return `${safeTag}${id}`
}

function eventName(name: unknown): string {
  return typeof name === 'string' && /^[a-z0-9_-]{1,32}$/i.test(name) ? name : 'other'
}

const INTERACTIVE_TAGS = new Set(['button', 'a', 'input', 'select', 'textarea', 'summary', 'label'])

function inputElementLabel(node: unknown): string {
  let current = node as { tagName?: unknown; parentElement?: unknown } | null | undefined
  for (let depth = 0; depth < 8 && current && typeof current === 'object'; depth += 1) {
    const tag = typeof current.tagName === 'string' ? current.tagName.toLowerCase() : ''
    if (INTERACTIVE_TAGS.has(tag)) return elementLabel(current)
    current = current.parentElement as typeof current
  }
  return elementLabel(node)
}

const capturedLabels = new WeakMap<object, string>()

const INPUT_EVENT_TYPES = ['pointerdown', 'pointerup', 'click', 'keydown', 'keyup'] as const
const MAX_RECENT_INPUTS = 50
const INPUT_MATCH_TOLERANCE_MS = 2

function captureLabel(entry: Record<string, any>): boolean {
  if (!entry || typeof entry !== 'object') return false
  if (entry.element) {
    capturedLabels.set(entry, elementLabel(entry.element))
    return true
  }
  if (entry.target) {
    capturedLabels.set(entry, elementLabel(entry.target))
    return true
  }
  if (Array.isArray(entry.sources) && entry.sources[0]?.node) {
    capturedLabels.set(entry, elementLabel(entry.sources[0].node))
    return true
  }
  return false
}

function entryLabel(entry: Record<string, any>, node: unknown): string {
  return capturedLabels.get(entry) ?? elementLabel(node)
}

function visibilityEntries(perf: Performance | undefined): Array<Record<string, any>> {
  if (!perf || typeof perf.getEntriesByType !== 'function') return []
  try {
    const entries = perf.getEntriesByType('visibility-state')
    return Array.isArray(entries) ? (entries as unknown as Array<Record<string, any>>) : []
  } catch {
    return []
  }
}

function earliestHiddenTime(perf: Performance | undefined): number | null {
  let earliest: number | null = null
  for (const entry of visibilityEntries(perf)) {
    if (entry.name !== 'hidden' || typeof entry.startTime !== 'number') continue
    if (!Number.isFinite(entry.startTime)) continue
    if (earliest === null || entry.startTime < earliest) earliest = entry.startTime
  }
  return earliest
}

function targetPerformance(target: Window): Performance | undefined {
  const candidate = (target as { performance?: Performance }).performance
  if (candidate && typeof candidate.getEntriesByType === 'function') return candidate
  return typeof performance !== 'undefined' ? performance : candidate
}

function nowMs(perf: Performance | undefined): number {
  if (!perf || typeof perf.now !== 'function') return 0
  const value = perf.now()
  return typeof value === 'number' && Number.isFinite(value) ? value : 0
}

export function lcpSummary(
  entries: Array<Record<string, any>>,
  firstHiddenTime = Number.POSITIVE_INFINITY,
): VitalSummary | null {
  const eligible = entries.filter(
    (entry) =>
      entry &&
      typeof entry.startTime === 'number' &&
      entry.startTime < firstHiddenTime,
  )
  const entry = eligible.at(-1)
  if (!entry) return null
  return {
    value: entry.startTime,
    attribution: {
      element: entryLabel(entry, entry.element),
      renderTime: typeof entry.renderTime === 'number' ? entry.renderTime : 0,
      loadTime: typeof entry.loadTime === 'number' ? entry.loadTime : 0,
    },
  }
}

export function clsSummary(entries: Array<Record<string, any>>): VitalSummary | null {
  let window: { value: number; shifts: number; largest: Record<string, any>; first: number; last: number } | null = null
  let best: { value: number; shifts: number; largest: Record<string, any> } | null = null
  const commitWindow = (): void => {
    if (window && (!best || window.value > best.value)) {
      best = { value: window.value, shifts: window.shifts, largest: window.largest }
    }
  }
  for (const entry of entries) {
    if (entry.hadRecentInput) continue
    const amount = typeof entry.value === 'number' ? entry.value : 0
    const start = typeof entry.startTime === 'number' ? entry.startTime : 0
    if (window && start - window.last < 1000 && start - window.first < 5000) {
      window.value += amount
      window.shifts += 1
      if (amount > (window.largest.value ?? 0)) window.largest = entry
      window.last = start
    } else {
      commitWindow()
      window = { value: amount, shifts: 1, largest: entry, first: start, last: start }
    }
  }
  commitWindow()
  if (!best) return { value: 0, attribution: { shifts: 0, element: 'none' } }
  const source = Array.isArray(best.largest.sources) ? best.largest.sources[0] : undefined
  return {
    value: Math.round(best.value * 10000) / 10000,
    attribution: {
      shifts: best.shifts,
      element: entryLabel(best.largest, source?.node),
      largestShift: Math.round((best.largest.value ?? 0) * 10000) / 10000,
    },
  }
}

function isFirstInputCandidate(entry: Record<string, any>): boolean {
  if (typeof entry.duration !== 'number') return false
  if (typeof entry.interactionId === 'number' && entry.interactionId > 0) return false
  return entry.entryType === 'first-input'
}

function entryProcessingTime(entry: Record<string, any>): number {
  const start = typeof entry.processingStart === 'number' ? entry.processingStart : 0
  const end = typeof entry.processingEnd === 'number' ? entry.processingEnd : start
  return end - start
}

function betterInpEntry(candidate: Record<string, any>, current: Record<string, any>): boolean {
  const candidateDuration = typeof candidate.duration === 'number' ? candidate.duration : 0
  const currentDuration = typeof current.duration === 'number' ? current.duration : 0
  if (candidateDuration !== currentDuration) return candidateDuration > currentDuration
  const candidateProcessing = entryProcessingTime(candidate)
  const currentProcessing = entryProcessingTime(current)
  if (candidateProcessing !== currentProcessing) return candidateProcessing > currentProcessing
  const hasTarget = candidate.target && typeof candidate.target === 'object'
  const currentHasTarget = current.target && typeof current.target === 'object'
  return Boolean(hasTarget) && !currentHasTarget
}

export function inpSummary(entries: Array<Record<string, any>>): VitalSummary | null {
  const worstByInteraction = new Map<number, Record<string, any>>()
  for (const entry of entries) {
    const id = entry.interactionId
    if (typeof id !== 'number' || id <= 0) continue
    const current = worstByInteraction.get(id)
    if (!current || betterInpEntry(entry, current)) worstByInteraction.set(id, entry)
  }
  let worst: Record<string, any> | null = null
  for (const entry of worstByInteraction.values()) {
    if (!worst || betterInpEntry(entry, worst)) worst = entry
  }
  if (!worst) worst = entries.find(isFirstInputCandidate) ?? null
  if (!worst) return null
  const start = typeof worst.startTime === 'number' ? worst.startTime : 0
  const processingStart = typeof worst.processingStart === 'number' ? worst.processingStart : start
  const processingEnd = typeof worst.processingEnd === 'number' ? worst.processingEnd : processingStart
  const duration = typeof worst.duration === 'number' ? worst.duration : 0
  return {
    value: duration,
    attribution: {
      event: eventName(worst.name),
      element: entryLabel(worst, worst.target),
      inputDelay: Math.max(0, Math.round(processingStart - start)),
      processingTime: Math.max(0, Math.round(processingEnd - processingStart)),
      presentationDelay: Math.max(0, Math.round(start + duration - processingEnd)),
    },
  }
}

export function createSink(options: { endpoint?: string; dispatch?: VitalSink } = {}): VitalSink {
  const endpoint = rumEndpointAllowed(options.endpoint)
  return (metric) => {
    try {
      options.dispatch?.(metric)
    } catch {
      // A reporting hook must never break the console.
    }
    if (!endpoint || typeof navigator === 'undefined') return
    try {
      const body = JSON.stringify(metric)
      if (typeof navigator.sendBeacon === 'function') {
        navigator.sendBeacon(endpoint, new Blob([body], { type: 'application/json' }))
      } else if (typeof fetch === 'function') {
        void fetch(endpoint, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body,
          keepalive: true,
        }).catch(() => {})
      }
    } catch {
      // RUM is best-effort and must stay off the render path.
    }
  }
}

export function initWebVitals(
  env: RumEnvironment = {},
  target: Window = window,
): void {
  if (typeof PerformanceObserver === 'undefined') return
  const route = routeForLocation(target.location.hash)
  if (!route) return
  if (!shouldSample(Math.random, parseSampleRate(env.VITE_RUM_SAMPLE_RATE))) return

  const pageLoadId =
    typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function'
      ? crypto.randomUUID()
      : `${Date.now()}-${Math.random().toString(36).slice(2)}`
  const dispatch: VitalSink = (metric) => {
    target.dispatchEvent(new CustomEvent('qubes:web-vital', { detail: metric }))
  }
  const send = createSink({ endpoint: env.VITE_RUM_ENDPOINT, dispatch })
  const emit = (name: VitalName, summary: VitalSummary | null): void => {
    if (!summary) return
    send({
      name,
      value: summary.value,
      rating: ratingFor(name, summary.value),
      route,
      pageLoadId,
      attribution: summary.attribution,
    })
  }

  const perf = targetPerformance(target)
  let firstHiddenAt =
    target.document?.visibilityState === 'hidden' ? 0 : earliestHiddenTime(perf)
  const hiddenCutoff = (): number =>
    Math.min(firstHiddenAt ?? Number.POSITIVE_INFINITY, earliestHiddenTime(perf) ?? Number.POSITIVE_INFINITY)

  const recentInputs: Array<{ timeStamp: number; label: string }> = []
  const recordInput = (event: Event): void => {
    const timeStamp = typeof event.timeStamp === 'number' ? event.timeStamp : Number.NaN
    if (!Number.isFinite(timeStamp)) return
    recentInputs.push({ timeStamp, label: inputElementLabel(event.target) })
    if (recentInputs.length > MAX_RECENT_INPUTS) {
      recentInputs.splice(0, recentInputs.length - MAX_RECENT_INPUTS)
    }
  }
  for (const type of INPUT_EVENT_TYPES) {
    target.addEventListener(type, recordInput, true)
  }
  const recordedLabelFor = (startTime: unknown): string | null => {
    if (typeof startTime !== 'number' || !Number.isFinite(startTime)) return null
    let best: { diff: number; label: string; index: number } | null = null
    for (let i = 0; i < recentInputs.length; i += 1) {
      const diff = Math.abs(recentInputs[i].timeStamp - startTime)
      if (diff > INPUT_MATCH_TOLERANCE_MS) continue
      if (!best || diff < best.diff || (diff === best.diff && i > best.index)) {
        best = { diff, label: recentInputs[i].label, index: i }
      }
    }
    return best?.label ?? null
  }

  const lcp: Array<Record<string, any>> = []
  const cls: Array<Record<string, any>> = []
  const inp: Array<Record<string, any>> = []
  const firstInput: Array<Record<string, any>> = []
  const observe = (
    type: string,
    buffer: Array<Record<string, any>>,
    options: Record<string, unknown> = {},
  ): boolean => {
    const supported =
      typeof PerformanceObserver.supportedEntryTypes === 'undefined' ||
      PerformanceObserver.supportedEntryTypes.includes(type)
    if (!supported) return false
    try {
      const observer = new PerformanceObserver((list) => {
        const entries = list.getEntries()
        for (const entry of entries) {
          if (!captureLabel(entry)) {
            const recorded = recordedLabelFor(entry.startTime)
            if (recorded) capturedLabels.set(entry, recorded)
          }
        }
        buffer.push(...entries)
      })
      observer.observe({ type, buffered: true, ...options } as PerformanceObserverInit)
      return true
    } catch {
      // Unsupported entry types are ignored; other metrics still run.
      return false
    }
  }
  observe('largest-contentful-paint', lcp)
  const clsSupported = observe('layout-shift', cls)
  observe('event', inp, { durationThreshold: 40 })
  observe('first-input', firstInput)

  const flush = (): void => {
    emit('LCP', lcpSummary(lcp, hiddenCutoff()))
    if (clsSupported) emit('CLS', clsSummary(cls))
    emit('INP', inpSummary([...inp, ...firstInput]))
  }
  target.addEventListener('pagehide', flush, { once: true })
  target.addEventListener('visibilitychange', () => {
    if (target.document.visibilityState === 'hidden') {
      if (firstHiddenAt === null) firstHiddenAt = nowMs(perf)
      flush()
    }
  })
}
