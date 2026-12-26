import { execFileSync } from 'node:child_process'
import { randomBytes } from 'node:crypto'
import { mkdtempSync, mkdirSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { describe, expect, it, vi } from 'vitest'

import { evaluateBudget, measureDist } from './check-bundle-budget.mjs'
import { createBundleBudgetPlugin } from './bundle-budget-plugin'

const script = join(process.cwd(), 'scripts', 'check-bundle-budget.mjs')

function fixture(jsBytes: string | Buffer): string {
  const root = mkdtempSync(join(tmpdir(), 'qubes-air-bundle-'))
  mkdirSync(join(root, 'assets'))
  writeFileSync(
    join(root, 'index.html'),
    '<script type="module" src="/assets/index.js"></script><link rel="stylesheet" href="/assets/index.css">',
  )
  writeFileSync(join(root, 'assets/index.js'), jsBytes)
  writeFileSync(join(root, 'assets/index.css'), 'body{}')
  return root
}

describe('bundle-size budget', () => {
  it('measures a passing build and reports it within budget', () => {
    const root = fixture('console.log("ok")')
    try {
      const metrics = measureDist(root)
      expect(metrics.assets).toHaveLength(2)
      expect(metrics.initialJsGzip).toBeGreaterThan(0)
      expect(evaluateBudget(metrics)).toEqual([])
    } finally {
      rmSync(root, { recursive: true, force: true })
    }
  })

  it('fails the build command on a deliberate regression', () => {
    const root = fixture(randomBytes(200 * 1024))
    try {
      const metrics = measureDist(root)
      expect(evaluateBudget(metrics).some((failure: string) => failure.startsWith('initialJsGzip'))).toBe(true)
      let result: { status?: number; stderr?: Buffer | string } = {}
      try {
        execFileSync(process.execPath, [script, '--dist', root], { stdio: 'pipe' })
      } catch (error) {
        result = error as { status?: number; stderr?: Buffer | string }
      }
      expect(result.status).toBe(1)
      expect(String(result.stderr)).toContain('bundle-budget: FAIL')
    } finally {
      rmSync(root, { recursive: true, force: true })
    }
  })

  it('fails clearly when index.html is missing', () => {
    const root = mkdtempSync(join(tmpdir(), 'qubes-air-bundle-empty-'))
    try {
      expect(() => measureDist(root)).toThrow(/missing .*index\.html/)
    } finally {
      rmSync(root, { recursive: true, force: true })
    }
  })

  it('runs the budget check only after output has been written', () => {
    const failedRun = vi.fn()
    const failed = createBundleBudgetPlugin({ run: failedRun })
    if ('buildEnd' in failed && typeof failed.buildEnd === 'function') {
      failed.buildEnd(new Error('transform failed'))
    }
    if ('renderError' in failed && typeof failed.renderError === 'function') {
      failed.renderError()
    }
    if ('closeBundle' in failed && typeof failed.closeBundle === 'function') {
      failed.closeBundle()
    }
    expect(failedRun).not.toHaveBeenCalled()

    const passedRun = vi.fn()
    const passed = createBundleBudgetPlugin({ run: passedRun })
    passed.writeBundle()
    passed.writeBundle()
    expect(passedRun).toHaveBeenCalledTimes(1)
  })
})
