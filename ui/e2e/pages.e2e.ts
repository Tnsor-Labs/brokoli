import { expect, test } from '@playwright/test'

// Every page the menu and search lead to, with its heading.
const PAGES: Record<string, string> = {
  home: 'What needs you',
  pipelines: 'Pipelines',
  agents: 'Agents',
  dashboard: 'Dashboard',
  calendar: 'Calendar',
  lineage: 'Data lineage',
  dependencies: 'Pipeline dependencies',
  connections: 'Connections',
  variables: 'Variables',
  'secret-stores': 'Secret stores',
  plugins: 'Plugins',
  drivers: 'Drivers',
  settings: 'Settings',
  api: 'Settings',
}

for (const [path, heading] of Object.entries(PAGES)) {
  test(`/${path} opens without an error`, async ({ page }) => {
    const problems: string[] = []
    const report = (url: string, problem: string) => {
      // How the page learns that this server has no workspaces.
      if (!url.endsWith('/api/workspaces')) problems.push(`${problem} ${url}`)
    }
    page.on('pageerror', (e) => problems.push(e.message))
    page.on('console', (m) => m.type() === 'error' && report(m.location().url, m.text()))
    page.on('response', (r) => r.status() >= 400 && report(r.url(), String(r.status())))

    await page.goto(`/#/${path}`)
    await expect(page.getByRole('main').getByRole('heading', { level: 1 })).toHaveText(heading)
    await page.waitForLoadState('networkidle')
    expect(problems).toEqual([])
  })
}

test('the plugin catalog lists what can be installed', async ({ page }) => {
  await page.goto('/#/plugins')
  await expect(page.getByText('example-hello', { exact: true })).toBeVisible()
})
