import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import {
  DEFAULT_SAMPLE_RATE,
  clsSummary,
  createSink,
  initWebVitals,
  inpSummary,
  lcpSummary,
  parseSampleRate,
  ratingFor,
  routeForLocation,
  rumEndpointAllowed,
  shouldSample,
} from './rum'

const ENTRY_TYPES = ['largest-contentful-paint', 'layout-shift', 'event', 'first-input']

class FakePerformanceObserver {
  static supportedEntryTypes = [...ENTRY_TYPES]
  static instances: FakePerformanceObserver[] = []

  static forType(type: string): FakePerformanceObserver | undefined {
    return FakePerformanceObserver.instances.find((observer) =>
      observer.observed.some((options) => (options as { type?: string }).type === type),
    )
  }

  observed: Array<Record<string, unknown>> = []
  private readonly callback: (list: { getEntries: () => Array<Record<string, any>> }) => void

  constructor(callback: (list: { getEntries: () => Array<Record<string, any>> }) => void) {
    this.callback = callback
    FakePerformanceObserver.instances.push(this)
  }

  observe(options: Record<string, unknown>): void {
    this.observed.push(options)
  }

  disconnect(): void {}

  emit(entries: Array<Record<string, any>>): void {
    this.callback({ getEntries: () => entries })
  }
}

function fakeWindow(
  hash = '#dashboard',
  timing: {
    now?: () => number
    visibilityStates?: Array<{ name: string; startTime: number }>
  } = {},
) {
  const target = new EventTarget()
  const document = { visibilityState: 'visible' }
  const performance = {
    now: timing.now ?? (() => 0),
    getEntriesByType: (type: string) =>
      type === 'visibility-state' ? (timing.visibilityStates ?? []) : [],
  }
  Object.assign(target, { location: { hash }, document, performance })
  return { target: target as unknown as Window, document, performance }
}

function collectMetrics(target: Window): Array<Record<string, any>> {
  const metrics: Array<Record<string, any>> = []
  target.addEventListener('qubes:web-vital', (event) => {
    metrics.push((event as CustomEvent).detail)
  })
  return metrics
}

describe('rum route labels', () => {
  it('maps only the four main routes and ignores everything else', () => {
    expect(routeForLocation('')).toBe('/')
    expect(routeForLocation('#dashboard')).toBe('/')
    expect(routeForLocation('#/qubes')).toBe('/qubes')
    expect(routeForLocation('#monitoring')).toBe('/monitoring')
    expect(routeForLocation('#jobs')).toBe('/jobs')
    expect(routeForLocation('#settings')).toBeNull()
    expect(routeForLocation('#/qubes/secret?token=1')).toBeNull()
  })

  it('ignores hashes that name Object.prototype properties', () => {
    for (const hash of ['#constructor', '#toString', '#__proto__']) {
      expect(routeForLocation(hash)).toBeNull()
    }
  })
})

describe('rum sampling and ratings', () => {
  it('defaults to a bounded sample and fails closed on invalid values', () => {
    expect(parseSampleRate(undefined)).toBe(DEFAULT_SAMPLE_RATE)
    expect(parseSampleRate('')).toBe(DEFAULT_SAMPLE_RATE)
    expect(parseSampleRate('0.25')).toBe(0.25)
    expect(parseSampleRate('0')).toBe(0)
    expect(parseSampleRate('1')).toBe(1)
    expect(parseSampleRate('-0.1')).toBe(0)
    expect(parseSampleRate('1.5')).toBe(0)
    expect(parseSampleRate('nope')).toBe(0)
  })

  it('decides sampling deterministically from the injected random value', () => {
    expect(shouldSample(() => 0.05, 0.1)).toBe(true)
    expect(shouldSample(() => 0.2, 0.1)).toBe(false)
    expect(shouldSample(() => 0.99, 1)).toBe(true)
    expect(shouldSample(() => 0, 0)).toBe(false)
  })

  it('classifies each metric at its published thresholds', () => {
    expect(ratingFor('LCP', 2500)).toBe('good')
    expect(ratingFor('LCP', 4000)).toBe('needs-improvement')
    expect(ratingFor('LCP', 4001)).toBe('poor')
    expect(ratingFor('INP', 200)).toBe('good')
    expect(ratingFor('INP', 500)).toBe('needs-improvement')
    expect(ratingFor('INP', 501)).toBe('poor')
    expect(ratingFor('CLS', 0.1)).toBe('good')
    expect(ratingFor('CLS', 0.25)).toBe('needs-improvement')
    expect(ratingFor('CLS', 0.26)).toBe('poor')
  })
})

describe('rum metric summaries', () => {
  it('uses the last LCP entry and records only the element tag and id', () => {
    const summary = lcpSummary([
      { startTime: 1200, element: { tagName: 'P', id: 'headline', textContent: 'secret' } },
      { startTime: 1800, renderTime: 1850, loadTime: 0, element: { tagName: 'H1', id: 'title' } },
    ])
    expect(summary).toEqual({
      value: 1800,
      attribution: { element: 'h1#title', renderTime: 1850, loadTime: 0 },
    })
  })

  it('rejects unsafe element ids and empty LCP input', () => {
    expect(lcpSummary([])).toBeNull()
    const summary = lcpSummary([{ startTime: 10, element: { tagName: 'IMG', id: 'a b<script>' } }])
    expect(summary?.attribution.element).toBe('img')
  })

  it('sums layout shifts without recent input and attributes the largest', () => {
    const summary = clsSummary([
      { value: 0.05, hadRecentInput: false, sources: [{ node: { tagName: 'MAIN', id: 'content' } }] },
      { value: 0.30, hadRecentInput: true, sources: [{ node: { tagName: 'DIV' } }] },
      { value: 0.02, hadRecentInput: false, sources: [{ node: { tagName: 'FOOTER' } }] },
    ])
    expect(summary).toEqual({
      value: 0.07,
      attribution: { shifts: 2, element: 'main#content', largestShift: 0.05 },
    })
    expect(clsSummary([])).toEqual({ value: 0, attribution: { shifts: 0, element: 'none' } })
  })

  it('reports the largest session window when layout shifts are separated', () => {
    const summary = clsSummary([
      { startTime: 0, value: 0.04, hadRecentInput: false, sources: [{ node: { tagName: 'DIV', id: 'first' } }] },
      { startTime: 200, value: 0.03, hadRecentInput: false, sources: [{ node: { tagName: 'DIV', id: 'second' } }] },
      { startTime: 2500, value: 0.2, hadRecentInput: false, sources: [{ node: { tagName: 'MAIN', id: 'content' } }] },
      { startTime: 2700, value: 0.01, hadRecentInput: false, sources: [{ node: { tagName: 'FOOTER' } }] },
    ])
    expect(summary).toEqual({
      value: 0.21,
      attribution: { shifts: 2, element: 'main#content', largestShift: 0.2 },
    })
  })

  it('keeps the worst duration per interaction and reports its phases', () => {
    const summary = inpSummary([
      { interactionId: 7, duration: 120, startTime: 10, processingStart: 30, processingEnd: 90, name: 'click', target: { tagName: 'BUTTON', id: 'save' } },
      { interactionId: 7, duration: 80, startTime: 20, processingStart: 25, processingEnd: 60, name: 'click', target: { tagName: 'BUTTON' } },
      { interactionId: 8, duration: 60, startTime: 0, processingStart: 10, processingEnd: 40, name: 'keydown', target: { tagName: 'INPUT', id: 'search' } },
      { interactionId: 0, duration: 999, name: 'pointermove', target: { tagName: 'BODY' } },
    ])
    expect(summary).toEqual({
      value: 120,
      attribution: { event: 'click', element: 'button#save', inputDelay: 20, processingTime: 60, presentationDelay: 40 },
    })
    expect(inpSummary([])).toBeNull()
  })

  it('attributes a mouse click to the click entry rather than the earlier pointer event', () => {
    const button = { tagName: 'BUTTON', id: 'zz' }
    const summary = inpSummary([
      { entryType: 'event', name: 'pointerup', interactionId: 6804, startTime: 994, duration: 600, processingStart: 994, processingEnd: 994, target: null },
      { entryType: 'event', name: 'click', interactionId: 6804, startTime: 994, duration: 600, processingStart: 994, processingEnd: 1595, target: button },
    ])
    expect(summary?.value).toBe(600)
    expect(summary?.attribution).toMatchObject({
      event: 'click',
      element: 'button#zz',
      processingTime: 601,
      presentationDelay: 0,
    })
  })

  it('attributes a keyboard interaction to the handler phase, not presentation', () => {
    const button = { tagName: 'BUTTON', id: 'zz' }
    const summary = inpSummary([
      { entryType: 'event', name: 'keydown', interactionId: 6805, startTime: 994, duration: 600, processingStart: 994, processingEnd: 994, target: button },
      { entryType: 'event', name: 'keypress', interactionId: 6805, startTime: 994, duration: 600, processingStart: 994, processingEnd: 1595, target: button },
      { entryType: 'event', name: 'click', interactionId: 6805, startTime: 994, duration: 600, processingStart: 994, processingEnd: 1595, target: button },
    ])
    expect(summary?.value).toBe(600)
    expect(Number(summary?.attribution.processingTime)).toBeGreaterThanOrEqual(500)
    expect(Number(summary?.attribution.presentationDelay)).toBeLessThan(100)
  })

  it('attributes a slow first handler in an interaction to processing time', () => {
    const button = { tagName: 'BUTTON', id: 'zz' }
    const e = (name: string, startTime: number, processingStart: number, processingEnd: number) => ({
      entryType: 'event',
      name,
      interactionId: 4971,
      startTime,
      duration: 600,
      processingStart,
      processingEnd,
      target: button,
    })
    for (const [name, entries] of [
      [
        'keydown',
        [
          e('keydown', 535.8, 536, 1136.2),
          e('keypress', 535.8, 1136.3, 1136.5),
          e('click', 535.8, 1136.3, 1136.5),
        ],
      ],
      [
        'pointerup',
        [
          e('pointerdown', 554, 554.6, 554.8),
          e('pointerup', 554.1, 554.9, 1155.1),
          e('click', 554.1, 1155.1, 1155.2),
        ],
      ],
    ] as Array<[string, Array<Record<string, any>>]>) {
      const summary = inpSummary(entries)
      expect(summary?.value, name).toBe(600)
      expect(Number(summary?.attribution.processingTime), name).toBeGreaterThanOrEqual(500)
      expect(Number(summary?.attribution.inputDelay), name).toBeLessThan(100)
    }
  })

  it('ignores interactionId 0 hover events and still accepts first-input', () => {
    for (const name of ['pointerenter', 'mouseenter', 'pointerout', 'mouseout']) {
      const hover = { entryType: 'event', interactionId: 0, duration: 320, startTime: 1, name }
      expect(inpSummary([hover]), name).toBeNull()
    }
    expect(
      inpSummary([
        { entryType: 'first-input', interactionId: 0, duration: 16, startTime: 9, name: 'pointerdown' },
      ])?.value,
    ).toBe(16)
  })
})

describe('rum sink boundaries', () => {
  it('accepts only relative same-origin endpoint paths', () => {
    expect(rumEndpointAllowed('/api/v1/rum')).toBe('/api/v1/rum')
    expect(rumEndpointAllowed(' /api/v1/rum ')).toBe('/api/v1/rum')
    expect(rumEndpointAllowed('https://evil.example/rum')).toBeNull()
    expect(rumEndpointAllowed('//evil.example/rum')).toBeNull()
    expect(rumEndpointAllowed('/\\evil.example/rum')).toBeNull()
    expect(rumEndpointAllowed('/\tevil.example/rum')).toBeNull()
    expect(rumEndpointAllowed('/\t/evil.example/rum')).toBeNull()
    expect(rumEndpointAllowed('javascript:alert(1)')).toBeNull()
    expect(rumEndpointAllowed(undefined)).toBeNull()
  })

  it('dispatches locally and never beacons to an absolute endpoint', () => {
    const dispatch = vi.fn()
    const beacon = vi.fn()
    vi.stubGlobal('navigator', { sendBeacon: beacon })
    const metric = {
      name: 'LCP' as const,
      value: 1000,
      rating: 'good' as const,
      route: '/' as const,
      pageLoadId: 'test',
      attribution: { element: 'h1' },
    }
    createSink({ endpoint: 'https://evil.example/rum', dispatch })(metric)
    expect(dispatch).toHaveBeenCalledWith(metric)
    expect(beacon).not.toHaveBeenCalled()
    createSink({ endpoint: '/api/v1/rum', dispatch })(metric)
    expect(beacon).toHaveBeenCalledTimes(1)
    vi.unstubAllGlobals()
  })
})

describe('rum collection lifecycle', () => {
  beforeEach(() => {
    FakePerformanceObserver.supportedEntryTypes = [...ENTRY_TYPES]
    FakePerformanceObserver.instances = []
    vi.stubGlobal('PerformanceObserver', FakePerformanceObserver)
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('emits the latest eligible metrics on every transition to hidden', () => {
    let now = 500
    const { target, document } = fakeWindow('#dashboard', { now: () => now })
    const metrics = collectMetrics(target)
    initWebVitals({ VITE_RUM_SAMPLE_RATE: '1' }, target)
    const lcp = FakePerformanceObserver.forType('largest-contentful-paint')
    expect(lcp).toBeDefined()

    lcp!.emit([{ startTime: 300, element: { tagName: 'P' } }])
    document.visibilityState = 'hidden'
    target.dispatchEvent(new Event('visibilitychange'))
    lcp!.emit([{ startTime: 900, element: { tagName: 'P' } }])
    now = 800
    target.dispatchEvent(new Event('visibilitychange'))

    expect(metrics.filter((metric) => metric.name === 'LCP').map((metric) => metric.value)).toEqual([300, 300])
  })

  it('drops LCP entries painted at or after the first hidden time from visibility-state', () => {
    const { target } = fakeWindow('#dashboard', {
      visibilityStates: [
        { name: 'visible', startTime: 0 },
        { name: 'hidden', startTime: 500 },
      ],
    })
    const metrics = collectMetrics(target)
    initWebVitals({ VITE_RUM_SAMPLE_RATE: '1' }, target)
    const lcp = FakePerformanceObserver.forType('largest-contentful-paint')!
    lcp.emit([
      { startTime: 300, element: { tagName: 'P' } },
      { startTime: 500, element: { tagName: 'P' } },
      { startTime: 700, element: { tagName: 'P' } },
    ])
    target.dispatchEvent(new Event('pagehide'))

    expect(metrics.filter((metric) => metric.name === 'LCP').map((metric) => metric.value)).toEqual([300])
  })

  it('reports no LCP when every entry was painted after the page first hid', () => {
    const { target } = fakeWindow('#dashboard', {
      visibilityStates: [{ name: 'hidden', startTime: 500 }],
    })
    const metrics = collectMetrics(target)
    initWebVitals({ VITE_RUM_SAMPLE_RATE: '1' }, target)
    FakePerformanceObserver.forType('largest-contentful-paint')!.emit([
      { startTime: 500, element: { tagName: 'P' } },
      { startTime: 900, element: { tagName: 'P' } },
    ])
    target.dispatchEvent(new Event('pagehide'))

    expect(metrics.filter((metric) => metric.name === 'LCP')).toEqual([])
  })

  it('treats a page opened in the background as hidden at time zero', () => {
    const { target, document } = fakeWindow()
    document.visibilityState = 'hidden'
    const metrics = collectMetrics(target)
    initWebVitals({ VITE_RUM_SAMPLE_RATE: '1' }, target)
    FakePerformanceObserver.forType('largest-contentful-paint')!.emit([
      { startTime: 0, element: { tagName: 'P' } },
      { startTime: 100, element: { tagName: 'P' } },
    ])
    target.dispatchEvent(new Event('pagehide'))

    expect(metrics.filter((metric) => metric.name === 'LCP')).toEqual([])
  })

  it('names a button that removes itself during its click handler', () => {
    const metrics = collectMetrics(window)
    initWebVitals({ VITE_RUM_SAMPLE_RATE: '1' }, window)
    const button = document.createElement('button')
    button.id = 'save'
    document.body.appendChild(button)
    let clickStamp = 0
    button.addEventListener('click', (event) => {
      clickStamp = event.timeStamp
      button.remove()
    })
    button.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }))
    expect(button.isConnected).toBe(false)

    FakePerformanceObserver.forType('event')!.emit([
      {
        entryType: 'event',
        name: 'click',
        interactionId: 42,
        startTime: clickStamp,
        duration: 120,
        processingStart: clickStamp + 1,
        processingEnd: clickStamp + 80,
        target: null,
      },
    ])
    window.dispatchEvent(new Event('pagehide'))

    expect(metrics).toEqual(
      expect.arrayContaining([
        expect.objectContaining({
          name: 'INP',
          attribution: expect.objectContaining({ event: 'click', element: 'button#save' }),
        }),
      ]),
    )
  })

  it('names a button when the click lands on a child that removes the button', () => {
    const metrics = collectMetrics(window)
    initWebVitals({ VITE_RUM_SAMPLE_RATE: '1' }, window)
    document.body.innerHTML = '<button id="save"><span class="icon">+</span></button>'
    const button = document.getElementById('save')!
    const icon = button.querySelector('span')!
    let clickStamp = 0
    button.addEventListener('click', (event) => {
      clickStamp = event.timeStamp
      button.remove()
    })
    icon.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }))
    expect(button.isConnected).toBe(false)

    FakePerformanceObserver.forType('event')!.emit([
      {
        entryType: 'event',
        name: 'click',
        interactionId: 43,
        startTime: clickStamp,
        duration: 120,
        processingStart: clickStamp + 1,
        processingEnd: clickStamp + 80,
        target: null,
      },
    ])
    window.dispatchEvent(new Event('pagehide'))

    expect(metrics).toEqual(
      expect.arrayContaining([
        expect.objectContaining({
          name: 'INP',
          attribution: expect.objectContaining({ event: 'click', element: 'button#save' }),
        }),
      ]),
    )
  })

  it('does not emit CLS when layout-shift is unsupported', () => {
    FakePerformanceObserver.supportedEntryTypes = ['largest-contentful-paint', 'event', 'first-input']
    const { target } = fakeWindow()
    const metrics = collectMetrics(target)
    initWebVitals({ VITE_RUM_SAMPLE_RATE: '1' }, target)
    FakePerformanceObserver.forType('largest-contentful-paint')!.emit([
      { startTime: 800, element: { tagName: 'H1' } },
    ])
    target.dispatchEvent(new Event('pagehide'))

    expect(metrics.map((metric) => metric.name)).toEqual(['LCP'])
  })

  it('keeps element labels captured before elements leave the page', () => {
    const { target } = fakeWindow()
    const metrics = collectMetrics(target)
    initWebVitals({ VITE_RUM_SAMPLE_RATE: '1' }, target)
    document.body.innerHTML = '<p id="hero"></p><button id="save"></button>'
    const hero = document.getElementById('hero')!
    const save = document.getElementById('save')!
    const live = (node: Element) => (node.isConnected ? node : null)
    FakePerformanceObserver.forType('largest-contentful-paint')!.emit([
      {
        startTime: 300,
        get element() {
          return live(hero)
        },
      },
    ])
    FakePerformanceObserver.forType('event')!.emit([
      {
        entryType: 'event',
        name: 'click',
        interactionId: 7,
        startTime: 900,
        duration: 600,
        processingStart: 901,
        processingEnd: 1500,
        get target() {
          return live(save)
        },
      },
    ])
    hero.remove()
    save.remove()
    target.dispatchEvent(new Event('pagehide'))
    document.body.innerHTML = ''

    expect(metrics).toEqual(
      expect.arrayContaining([
        expect.objectContaining({ name: 'LCP', attribution: expect.objectContaining({ element: 'p#hero' }) }),
        expect.objectContaining({ name: 'INP', attribution: expect.objectContaining({ element: 'button#save' }) }),
      ]),
    )
  })

  it('falls back to first-input when no event entry crosses the duration threshold', () => {
    const { target } = fakeWindow()
    const metrics = collectMetrics(target)
    initWebVitals({ VITE_RUM_SAMPLE_RATE: '1' }, target)
    const firstInput = FakePerformanceObserver.forType('first-input')
    expect(firstInput).toBeDefined()
    firstInput!.emit([
      {
        entryType: 'first-input',
        duration: 24,
        startTime: 5,
        processingStart: 12,
        processingEnd: 20,
        name: 'click',
        target: { tagName: 'BUTTON', id: 'save' },
      },
    ])
    target.dispatchEvent(new Event('pagehide'))

    expect(metrics.find((metric) => metric.name === 'INP')).toMatchObject({
      value: 24,
      attribution: { event: 'click', element: 'button#save' },
    })
    expect(inpSummary([{ entryType: 'first-input', duration: 24, name: 'click' }])?.value).toBe(24)
  })
})
