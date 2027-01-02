import { readFile, utimes, writeFile } from 'node:fs/promises'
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
  await importJSON(page, pipeline)
  return output
}

/** Imports a pipeline document, and turns the pipeline on. */
async function importJSON(page: Page, pipeline: { name: string }) {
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
  // The message of an earlier import may still be there.
  await expect(
    page.getByRole('status').filter({ hasText: 'Pipeline imported' }).last(),
  ).toBeVisible()

  await page.getByRole('switch', { name: `Enable ${pipeline.name}` }).click()
  await expect(page.getByRole('switch', { name: `Pause ${pipeline.name}` })).toBeChecked()
}

test('an imported pipeline runs, and shows its result and its lineage', async ({ page }, info) => {
  const output = await importPipeline(page, info, 'Large orders')

  await page.getByRole('link', { name: 'Large orders' }).click()
  await page.getByRole('button', { name: 'Run now' }).first().click()
  const run = page.getByRole('region', { name: /^Run / })
  await expect(run.locator('header').first().getByText('Succeeded', { exact: true })).toBeVisible()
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
  const run = page.getByRole('region', { name: /^Run / })
  await expect(run.getByRole('alert')).toContainText(
    /Read orders failed.*nowhere\.csv.*no such file/s,
  )
  // It opens on the step that failed.
  await expect(run.getByRole('region', { name: 'Step Read orders' })).toBeVisible()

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

  const library = page.getByRole('complementary', { name: 'Step library' })
  await library.getByRole('button', { name: 'File Source' }).click()
  await library.getByRole('button', { name: 'Transform' }).click()
  const nodes = page.locator('.react-flow__node')
  await expect(nodes).toHaveCount(2)

  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(page.getByText('Saved just now')).toBeVisible()
  await page.reload()
  await expect(nodes).toHaveCount(2)
})

test('a file source reads the newest match and moves it aside', async ({ page }, info) => {
  const now = Date.now() / 1000
  for (const [name, minutesAgo] of [
    ['orders_1.csv', 60],
    ['orders_2.csv', 5],
    ['orders_3.csv', 30],
  ] as const) {
    await writeFile(info.outputPath(name), `file\n${name}\n`)
    await utimes(info.outputPath(name), now, now - minutesAgo * 60)
  }
  const output = info.outputPath('out.csv')
  await importJSON(page, {
    name: 'Newest orders',
    nodes: [
      {
        id: 'read',
        type: 'source_file',
        name: 'Read orders',
        config: { path: info.outputPath('orders_*.csv') },
      },
      {
        id: 'save',
        type: 'sink_file',
        name: 'Save orders',
        config: { path: output, format: 'csv' },
      },
    ],
    edges: [{ from: 'read', to: 'save' }],
  } as { name: string })

  await page.getByRole('link', { name: 'Newest orders' }).click()
  await page.getByRole('button', { name: 'Open editor' }).click()
  await page.locator('.react-flow__node').filter({ hasText: 'Read orders' }).click()
  await page.getByLabel('Which file').selectOption('The newest that matches')
  await expect(page.getByText('The file name in the path is a pattern')).toBeVisible()
  await page.getByLabel('Move to after the run').fill(info.outputPath('done'))
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(page.getByText('Saved just now')).toBeVisible()

  await page.getByRole('link', { name: 'Pipelines', exact: true }).first().click()
  await page.getByRole('link', { name: 'Newest orders' }).click()
  await page.getByRole('button', { name: 'Run now' }).first().click()
  await expect(
    page
      .getByRole('region', { name: /^Run / })
      .locator('header')
      .first()
      .getByText('Succeeded', { exact: true }),
  ).toBeVisible()
  expect(await readFile(output, 'utf8')).toBe('file\norders_2.csv\n')
  expect(await readFile(info.outputPath('done/orders_2.csv'), 'utf8')).toBe('file\norders_2.csv\n')
  await expect(readFile(info.outputPath('orders_2.csv'))).rejects.toThrow()
})

test('a revoked webhook token stops working', async ({ page, request }) => {
  const pipeline = {
    name: 'Called by a webhook',
    webhook_token: 'whk_a-token-that-gets-out',
    nodes: [{ id: 'read', type: 'source_file', name: 'Read', config: { path: 'in.csv' } }],
    edges: [],
  }
  await importJSON(page, pipeline)
  await page.getByRole('link', { name: pipeline.name }).click()
  await page.getByRole('button', { name: 'Open editor' }).click()
  const id = /pipelines\/([^/]+)/.exec(page.url())![1]
  const call = async () =>
    (
      await request.post(`/api/pipelines/${id}/webhook`, {
        headers: { 'X-Webhook-Token': pipeline.webhook_token },
      })
    ).status()
  expect(await call()).toBe(202)

  await page.getByRole('button', { name: 'More actions' }).click()
  await page.getByRole('menuitem', { name: 'Pipeline settings' }).click()
  await page.getByRole('button', { name: 'Revoke' }).click()
  await page.keyboard.press('Escape')
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(page.getByText('Saved just now')).toBeVisible()
  expect(await call()).toBe(404)
})

test('a paused pipeline starts after another only if its dependency says so', async ({
  page,
  request,
}, info) => {
  await writeFile(info.outputPath('in.csv'), 'id\n1\n')
  const read = { id: 'read', type: 'source_file', name: 'Read' }
  const pipeline = (name: string) => ({
    name,
    nodes: [{ ...read, config: { path: info.outputPath('in.csv') } }],
    edges: [],
  })
  await importJSON(page, pipeline('Goes first'))
  await importJSON(page, pipeline('Follows'))
  await page.getByRole('switch', { name: 'Pause Follows' }).click()
  await expect(page.getByRole('switch', { name: 'Enable Follows' })).not.toBeChecked()

  await page.getByRole('link', { name: 'Follows' }).click()
  await page.getByRole('button', { name: 'Open editor' }).click()
  const id = /pipelines\/([^/]+)/.exec(page.url())![1]
  const openSettings = async () => {
    await page.getByRole('button', { name: 'More actions' }).click()
    await page.getByRole('menuitem', { name: 'Pipeline settings' }).click()
  }
  const save = async () => {
    await page.keyboard.press('Escape')
    await page.getByRole('button', { name: 'Save', exact: true }).click()
    await expect(page.getByText('Saved just now')).toBeVisible()
  }
  const rules = async () =>
    (await (await request.get(`/api/pipelines/${id}`)).json()).dependency_rules

  await openSettings()
  await page.getByRole('button', { name: 'Add dependency' }).click()
  await page.getByLabel('Upstream pipeline').selectOption('Goes first')
  await page.getByLabel('Mode').selectOption('trigger')
  await page.getByRole('button', { name: 'Add dependency' }).click()
  const whenPaused = page.getByRole('checkbox', { name: /Also when this pipeline is paused/ })
  await expect(whenPaused).not.toBeChecked()
  await whenPaused.check()
  await save()
  expect(await rules()).toMatchObject([{ mode: 'trigger', when_paused: true }])

  // A gate starts nothing, so it does not keep the setting.
  await openSettings()
  await page.getByLabel('Mode').selectOption('gate')
  await expect(whenPaused).toBeHidden()
  await page.getByLabel('Mode').selectOption('trigger')
  await expect(whenPaused).not.toBeChecked()
  await whenPaused.check()
  await save()

  await page.getByRole('link', { name: 'Pipelines', exact: true }).first().click()
  await page.getByRole('link', { name: 'Goes first' }).click()
  await page.getByRole('button', { name: 'Run now' }).first().click()
  await expect
    .poll(async () => {
      const body = await (await request.get(`/api/pipelines/${id}/runs`)).json()
      return (Array.isArray(body) ? body : body.runs).map((r: { status: string }) => r.status)
    })
    .toEqual(['success'])
})
