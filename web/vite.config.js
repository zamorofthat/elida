import { defineConfig } from 'vite'
import prefresh from '@prefresh/vite'

// The dashboard only needs JSX and fast refresh. The full Preact preset
// also installs a prerenderer and its HTML parser even when disabled.
export default defineConfig(({ command, mode }) => ({
  plugins: [prefresh()],
  oxc: {
    jsx: { runtime: 'automatic', importSource: 'preact' },
    jsxInject: command === 'serve' && mode !== 'test' ? "import 'preact/debug'" : undefined,
  },
  build: {
    outDir: '../internal/dashboard/static',
    emptyOutDir: true
  },
  test: {
    environment: 'jsdom',
  },
}))
