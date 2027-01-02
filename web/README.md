# ELIDA dashboard

The dashboard uses Preact and Vite. Run the following commands in `web/`
with Bun and Node.js installed.

```sh
bun install --frozen-lockfile
bun run test
./node_modules/.bin/playwright install --only-shell chromium webkit
bun run test:layout
LAYOUT_BROWSER=webkit bun run test:layout
```

The first suite runs component and utility tests in Vitest. The layout
suite builds the production bundle in memory and opens it in headless
Chromium or WebKit. Playwright supplies local API responses and a fixed clock, so
these tests require no ELIDA server, API key, or live sessions. On Linux
runners that need Chromium system libraries, add `--with-deps` to the
browser installation command.

The layout checks cover desktop, tablet and phone sizes from 320 to 1440
CSS pixels, including touch input and rotation. They exercise all tabs,
check chart labels and open and dismiss session controls.

For local development use `bun run dev`. Run `make web-build` from the
repository root to refresh the files embedded in the Go binary, then
rebuild and restart ELIDA to serve them.
