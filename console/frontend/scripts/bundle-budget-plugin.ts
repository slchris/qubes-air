import { execFileSync } from 'node:child_process'

export interface BundleBudgetPluginOptions {
  scriptPath?: string
  run?: () => void
}

export function createBundleBudgetPlugin(options: BundleBudgetPluginOptions = {}) {
  let checked = false
  const run =
    options.run ??
    (() => {
      if (!options.scriptPath) throw new Error('bundle budget script path is required')
      execFileSync(process.execPath, [options.scriptPath], { stdio: 'inherit' })
    })

  return {
    name: 'bundle-size-budget',
    apply: 'build' as const,
    writeBundle() {
      if (checked) return
      checked = true
      run()
    },
  }
}
