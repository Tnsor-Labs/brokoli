import { defineConfig, devices } from '@playwright/test'

/*
 * Browser tests against a real server: the binary with the UI embedded, on
 * an empty database. Run `bash build-ui.sh` first, then `npm run test:e2e`.
 */
const port = Number(process.env.E2E_PORT) || 4174
const baseURL = `http://127.0.0.1:${port}`
const pluginIndex = `http://127.0.0.1:${port + 1}/index.json`

export const ADMIN = { username: 'ada', password: 'ValidPass123!' }
export const SIGNED_IN = 'e2e/.server/signed-in.json'

export default defineConfig({
  testDir: '.',
  testMatch: '*.e2e.ts',
  outputDir: '../test-results',
  // One server and one database: tests may run side by side, so each uses
  // names of its own.
  fullyParallel: true,
  forbidOnly: Boolean(process.env.CI),
  // No retries: a test that passes the second time is a test to fix.
  retries: 0,
  reporter: process.env.CI
    ? [['github'], ['html', { open: 'never', outputFolder: '../playwright-report' }]]
    : 'list',
  expect: { timeout: 15_000 },
  use: { ...devices['Desktop Chrome'], baseURL, trace: 'retain-on-failure' },
  projects: [
    { name: 'first run', testMatch: 'first-run.setup.ts' },
    { name: 'app', dependencies: ['first run'], use: { storageState: SIGNED_IN } },
  ],
  webServer: [
    { command: `node plugin-index.mjs ${port + 1}`, url: pluginIndex },
    {
      command: `bash server.sh ${port}`,
      url: `${baseURL}/api/auth/setup`,
      env: { BROKOLI_PLUGIN_INDEX: pluginIndex },
      timeout: 300_000,
      stdout: 'ignore',
    },
  ],
})
