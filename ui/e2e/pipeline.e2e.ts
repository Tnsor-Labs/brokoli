import { readFile, writeFile } from 'node:fs/promises'
import { expect, test, type Page, type TestInfo } from '@playwright/test'

/** Imports a pipeline that keeps the orders over 100, and turns it on. Returns the file it writes. */
async function importPipeline(page: Page, info: TestInfo, name: string, source = 'orders.csv') {
  const output = info.outputPath('large.csv')
  await writeFile(info.outputPath('orders.csv'), 'id,amount\n1,10\n2,250\n3,900\n')
  const pipeline = {
    name,
    nodes: [
      {
        id: 'read',
        type: 'source_file',
        name: 'Read orders',
        config: { path: info.outputPath(source), format: 'csv' },
      },
      {
        id: 'keep',
        type: 'transform',
        name: 'Keep large orders',
        config: { rules: [{ type: 'filter_rows', condition: 'amount > 100' }] },
      },
      {
        id: 'save',
        type: 'sink_file',
        name: 'Save large orders',
        config: { path: output, format: 'csv' },
      },
    ],
    edges: [
      { from: 'read', to: 'keep' },
      { from: 'keep', to: 'save' },
    ],
  }

  await page.goto('/#/pipelines')
  const chooser = page.waitForEvent('filechooser')
  await page.getByRole('button', { name: 'Import', exact: true }).click()
  await (
    await chooser
  ).setFiles({
    name: 'pipeline.json',
    mimeType: 'application/json',
    buffer: Buffer.from(JSON.stringify(pipeline)),
  })
  await expect(page.getByRole('status').filter({ hasText: 'Pipeline imported' })).toBeVisible()

  await page.getByRole('switch', { name: `Enable ${name}` }).click()
  await expect(page.getByRole('switch', { name: `Pause ${name}` })).toBeChecked()
  return output
}

test('an imported pipeline runs, and shows its result and its lineage', async ({ page }, info) => {
  const output = await importPipeline(page, info, 'Large orders')

  await page.getByRole('link', { name: 'Large orders' }).click()
  await page.getByRole('button', { name: 'Run now' }).first().click()
  const run = page.getByRole('region', { name: /^Run / })
  await expect(run.getByText('3 succeeded')).toBeVisible()
  await expect(
    run.getByRole('list', { name: 'Execution timeline' }).getByRole('listitem'),
  ).toContainText([/Read orders.*3 rows/s, /Keep large orders.*2 rows/s, /Save large orders/])
  expect((await readFile(output, 'utf8')).trim().split('\n')).toHaveLength(3)

  await run.getByRole('tab', { name: 'Logs' }).click()
  await expect(run.getByRole('log')).toContainText('Node completed: 2 rows')

  await page.getByRole('link', { name: 'Lineage' }).click()
  const map = page.getByRole('application', { name: 'Lineage map' })
  await expect(map.getByText('Keep large orders', { exact: true }).first()).toBeVisible()
  await expect(map.getByText('large.csv').first()).toBeVisible()
})

test('a failed run says why, and asks for attention on the home page', async ({ page }, info) => {
  await importPipeline(page, info, 'Missing orders', 'nowhere.csv')

  await page.getByRole('link', { name: 'Missing orders' }).click()
  await page.getByRole('button', { name: 'Run now' }).first().click()
  await expect(page.getByRole('region', { name: /^Run / }).getByRole('alert')).toContainText(
    'Read orders (read) failed: load',
  )

  // Without a reload: Home follows the runs.
  await page.getByRole('link', { name: /^Home/ }).click()
  await expect(page.getByRole('main').getByRole('link', { name: 'Missing orders' })).toBeVisible()
})

test('a pipeline is built on the canvas, saved, and still there after a reload', async ({
  page,
}) => {
  await page.goto('/#/pipelines')
  await page.getByRole('button', { name: 'New pipeline' }).click()
  const dialog = page.getByRole('dialog', { name: 'Create a pipeline' })
  await dialog.getByLabel('Name').fill('Built by hand')
  await dialog.getByRole('button', { name: 'Create and open editor' }).click()

  const library = page.getByRole('complementary', { name: 'Node library' })
  await library.getByRole('button', { name: 'File Source' }).click()
  await library.getByRole('button', { name: 'Transform' }).click()
  const nodes = page.locator('.react-flow__node')
  await expect(nodes).toHaveCount(2)

  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(page.getByText('Saved just now')).toBeVisible()
  await page.reload()
  await expect(nodes).toHaveCount(2)
})
