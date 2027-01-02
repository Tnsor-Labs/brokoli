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

  // One field over stored settings would replace the bucket and keys as well.
  await page.getByRole('button', { name: 'Edit e2e-bucket' }).click()
  await form.getByLabel('S3 endpoint').fill('https://objects.example.com')
  await expect(form.getByText('The stored settings are replaced as a whole')).toBeVisible()
  await expect(form.getByRole('button', { name: 'Save changes' })).toBeDisabled()
  await request.delete(url)
})
