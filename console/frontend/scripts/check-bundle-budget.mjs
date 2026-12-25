#!/usr/bin/env node

// Fails the production build when the initial route bundle exceeds its budget.
// The four main routes are hash views of one SPA entry, so every route loads
// the same initial JS; the budget bounds that shared transfer.

import { existsSync, readFileSync, statSync } from 'node:fs'
import { join, resolve } from 'node:path'
import { pathToFileURL } from 'node:url'
import { gzipSync } from 'node:zlib'

export const DEFAULT_BUDGETS = {
  initialJsGzip: 64 * 1024,
  initialJsRaw: 180 * 1024,
  cssGzip: 16 * 1024,
  totalGzip: 96 * 1024,
}

export function measureDist(distDir) {
  const indexPath = join(distDir, 'index.html')
  if (!existsSync(indexPath)) throw new Error(`missing ${indexPath}`)
  const html = readFileSync(indexPath, 'utf8')
  const refs = [...html.matchAll(/(?:src|href)="\/(assets\/[^"]+\.(?:js|css))"/g)].map((m) => m[1])
  if (refs.length === 0) throw new Error('index.html references no built JS/CSS assets')

  const assets = [...new Set(refs)].map((rel) => {
    const file = join(distDir, rel)
    if (!existsSync(file)) throw new Error(`index.html references missing asset ${rel}`)
    const raw = statSync(file).size
    const gzip = gzipSync(readFileSync(file), { level: 9 }).length
    return { rel, kind: rel.endsWith('.js') ? 'js' : 'css', raw, gzip }
  })
  const js = assets.filter((asset) => asset.kind === 'js')
  const css = assets.filter((asset) => asset.kind === 'css')
  const sum = (list, field) => list.reduce((total, asset) => total + asset[field], 0)

  return {
    assets,
    initialJsRaw: sum(js, 'raw'),
    initialJsGzip: sum(js, 'gzip'),
    cssGzip: sum(css, 'gzip'),
    totalGzip: sum(assets, 'gzip'),
  }
}

export function evaluateBudget(metrics, budgets = DEFAULT_BUDGETS) {
  const checks = [
    ['initialJsGzip', budgets.initialJsGzip],
    ['initialJsRaw', budgets.initialJsRaw],
    ['cssGzip', budgets.cssGzip],
    ['totalGzip', budgets.totalGzip],
  ]
  return checks.flatMap(([field, limit]) =>
    metrics[field] > limit ? [`${field} ${metrics[field]} bytes exceeds budget ${limit} bytes`] : [],
  )
}

export function formatReport(metrics, budgets = DEFAULT_BUDGETS) {
  const lines = [
    'bundle-size budget (bytes)',
    `  initial JS raw:  ${metrics.initialJsRaw} / ${budgets.initialJsRaw}`,
    `  initial JS gzip: ${metrics.initialJsGzip} / ${budgets.initialJsGzip}`,
    `  CSS gzip:        ${metrics.cssGzip} / ${budgets.cssGzip}`,
    `  total gzip:      ${metrics.totalGzip} / ${budgets.totalGzip}`,
    'initial assets:',
    ...metrics.assets.map((asset) => `  ${asset.rel} raw=${asset.raw} gzip=${asset.gzip}`),
  ]
  return lines.join('\n')
}

function main(argv) {
  let distDir = 'dist'
  for (let i = 0; i < argv.length; i += 1) {
    if (argv[i] === '--dist' && argv[i + 1]) {
      distDir = argv[i + 1]
      i += 1
    }
  }
  let metrics
  try {
    metrics = measureDist(resolve(distDir))
  } catch (error) {
    console.error(`bundle-budget: ${error instanceof Error ? error.message : String(error)}`)
    return 1
  }
  console.log(formatReport(metrics))
  const failures = evaluateBudget(metrics)
  if (failures.length > 0) {
    for (const failure of failures) console.error(`bundle-budget: FAIL ${failure}`)
    return 1
  }
  console.log('bundle-budget: OK')
  return 0
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  process.exitCode = main(process.argv.slice(2))
}
