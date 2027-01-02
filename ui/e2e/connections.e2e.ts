import { expect, test } from '@playwright/test'

test('an S3 connection keeps its bucket and keys when its description changes', async ({
  page,
  request,
}) => {
  const url = '/api/connections/e2e-bucket'
  await request.delete(url)
  const made = await request.post('/api/connections', {
    data: {
      conn_id: 'e2e-bucket',
      type: 's3',
      // The test of this name fails without a request, and differently than a connection without a bucket.
      extra: JSON.stringify({
        bucket: 'NOT A BUCKET',
        region: 'eu-west-1',
        access_key: 'a',
        secret_key: 's',
      }),
    },
  })
  expect(made.ok()).toBe(true)
  const tested = async () => (await (await request.post(`${url}/test`)).json()).error as string
  const before = await tested()
  expect(before).toContain('invalid bucket name')

  await page.goto('/#/connections')
  await page.getByRole('button', { name: 'Edit e2e-bucket' }).click()
  const form = page.getByRole('dialog')
  await form.getByLabel('Description').fill('Where the exports go')
  await form.getByRole('button', { name: 'Save changes' }).click()
  await expect(form).toBeHidden()

  expect((await (await request.get(url)).json()).description).toBe('Where the exports go')
  expect(await tested()).toBe(before)

  // Entered again, they replace what was stored, and the form asks for all of them.
  await page.getByRole('button', { name: 'Edit e2e-bucket' }).click()
  await form.getByRole('button', { name: 'Enter them again' }).click()
  await form.getByRole('textbox', { name: 'Bucket' }).fill('e2e-bucket')
  await form.getByRole('button', { name: 'Save changes' }).click()
  await expect(form.getByText('Enter the region')).toBeVisible()
  await form.getByRole('button', { name: 'Keep the stored ones' }).click()
  // Nothing is left to save.
  await expect(form.getByRole('button', { name: 'Save changes' })).toBeDisabled()
  await page.keyboard.press('Escape')
  expect(await tested()).toBe(before)
  await request.delete(url)
})

test('a new connection is created and tested in one step, and says what is missing', async ({
  page,
  request,
}) => {
  await request.delete('/api/connections/e2e-new')
  await page.goto('/#/connections')
  await page.getByRole('button', { name: 'New connection' }).click()
  const form = page.getByRole('dialog')
  await form.getByRole('button', { name: /^SQLite/ }).click()
  await expect(form.getByText('Enter an ID')).toBeHidden()
  await form.getByRole('button', { name: 'Create and test' }).click()
  await expect(form.getByText('Enter an ID')).toBeVisible()
  await expect(form.getByLabel('Connection ID')).toBeFocused()

  await form.getByLabel('Connection ID').fill('e2e-new')
  await form.getByLabel('Database file').fill('/nowhere/at/all.db')
  await form.getByRole('button', { name: 'Create and test' }).click()
  await expect(form.getByText('Connection failed')).toBeVisible()
  await form.getByRole('button', { name: 'Done' }).click()
  await expect(page.getByRole('button', { name: 'Edit e2e-new' })).toBeVisible()
  await request.delete('/api/connections/e2e-new')
})
