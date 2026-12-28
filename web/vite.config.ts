import { svelte, vitePreprocess } from '@sveltejs/vite-plugin-svelte'
import { readFile as readFileCallback } from 'node:fs'
import { readFile } from 'node:fs/promises'
import { fileURLToPath } from 'node:url'
import { defineConfig } from 'vite'
import type { Plugin } from 'vite'

const developmentBackend = process.env.KATA_WEB_DEV_BACKEND
const developmentPort = Number.parseInt(process.env.KATA_WEB_DEV_PORT ?? '5173', 10)

const icons = {
  'icon.svg': ['../docs/website/favicon.svg', 'image/svg+xml'],
  'favicon.ico': ['../assets/icons/favicon.ico', 'image/x-icon'],
  'apple-touch-icon.png': ['../assets/icons/apple-touch-icon.png', 'image/png'],
} as const

function sharedIcons(): Plugin {
  return {
    name: 'kata-shared-icons',
    configureServer(server) {
      server.middlewares.use((request, response, next) => {
        const name = request.url?.split('?')[0]?.replace(/^\//, '') as keyof typeof icons
        if (!Object.hasOwn(icons, name) || (request.method !== 'GET' && request.method !== 'HEAD'))
          return next()
        const icon = icons[name]
        readFileCallback(fileURLToPath(new URL(icon[0], import.meta.url)), (error, data) => {
          if (error) return next(error)
          response.setHeader('Content-Type', icon[1])
          response.setHeader('Content-Length', data.length)
          response.end(request.method === 'HEAD' ? undefined : data)
        })
      })
    },
    async generateBundle() {
      for (const [fileName, [source]] of Object.entries(icons)) {
        this.emitFile({
          type: 'asset',
          fileName,
          source: await readFile(fileURLToPath(new URL(source, import.meta.url))),
        })
      }
    },
  }
}

export default defineConfig({
  base: './',
  plugins: [sharedIcons(), svelte({ preprocess: vitePreprocess({ script: true }) })],
  build: {
    manifest: true,
  },
  optimizeDeps: {
    exclude: ['@kenn-io/kit-ui', '@xyflow/svelte'],
  },
  server: {
    host: '127.0.0.1',
    port: developmentPort,
    strictPort: true,
    ...(developmentBackend
      ? {
          proxy: {
            '/api': {
              target: developmentBackend,
              changeOrigin: false,
            },
          },
        }
      : {}),
  },
})
