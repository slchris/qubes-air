import { defineConfig, loadEnv } from 'vite'
import { svelte } from '@sveltejs/vite-plugin-svelte'
import { execFileSync } from 'node:child_process'
import { fileURLToPath } from 'node:url'
import fs from 'fs'
import path from 'path'

// https://vitejs.dev/config/
export default defineConfig(({ mode }) => {
  // Load env file based on mode
  const env = loadEnv(mode, process.cwd(), '')
  
  // Server configuration from environment (check process.env first for CLI overrides)
  const serverHost = process.env.VITE_DEV_HOST || env.VITE_DEV_HOST || '127.0.0.1'
  const serverPort = parseInt(process.env.VITE_DEV_PORT || env.VITE_DEV_PORT || '5173', 10)
  const apiTarget = process.env.VITE_API_TARGET || env.VITE_API_TARGET || 'http://127.0.0.1:8080'
  
  console.log(`[vite] API proxy target: ${apiTarget}`)
  
  // TLS configuration
  const tlsEnabled = env.VITE_TLS_ENABLED === 'true'
  const tlsCertFile = env.VITE_TLS_CERT || ''
  const tlsKeyFile = env.VITE_TLS_KEY || ''
  
  // Build HTTPS config if TLS is enabled. `undefined` (not `false`) is what
  // Vite's ServerOptions accepts for "serve plain HTTP".
  let httpsConfig: { key: Buffer; cert: Buffer } | undefined
  if (tlsEnabled && tlsCertFile && tlsKeyFile) {
    try {
      httpsConfig = {
        key: fs.readFileSync(path.resolve(tlsKeyFile)),
        cert: fs.readFileSync(path.resolve(tlsCertFile)),
      }
    } catch (e) {
      console.warn('Failed to load TLS certificates:', e)
    }
  }

  return {
    plugins: [
      svelte(),
      {
        name: 'bundle-size-budget',
        apply: 'build',
        closeBundle() {
          execFileSync(
            process.execPath,
            [fileURLToPath(new URL('./scripts/check-bundle-budget.mjs', import.meta.url))],
            { stdio: 'inherit' },
          )
        },
      },
    ],
    
    // 针对 Qubes OS 轻量化优化
    build: {
      // 减小 bundle 大小
      minify: 'esbuild',
      // 拆分代码
      rollupOptions: {
        output: {
          // Vite 8 builds with Rolldown, which only accepts manualChunks as a function.
          manualChunks(id) {
            if (id.includes('node_modules/svelte/')) {
              return 'vendor'
            }
          },
        },
      },
      // 目标现代浏览器
      target: 'esnext',
    },
    
    server: {
      host: serverHost,
      port: serverPort,
      https: httpsConfig,
      proxy: {
        '/api': {
          target: apiTarget,
          changeOrigin: true,
          secure: false, // Allow self-signed certs in dev
        },
        '/health': {
          target: apiTarget,
          changeOrigin: true,
          secure: false,
        },
      },
    },
    
    preview: {
      host: serverHost,
      port: serverPort + 1000, // Preview on different port
      https: httpsConfig,
    },
  }
})
