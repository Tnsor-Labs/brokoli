import { expect, test } from '@playwright/test'
import { ADMIN, SIGNED_IN } from './playwright.config'

// A test of its own, and what signs every other test in.
test('the first administrator is created on a fresh install', async ({ page }) => {
  await page.goto('/')
  await expect(
    page.getByRole('heading', { name: 'Create the administrator account' }),
  ).toBeVisible()

  const create = page.getByRole('button', { name: 'Create account and continue' })
  await page.getByLabel('Username').fill(ADMIN.username)
  await page.locator('[name=password]').fill('short')
  await page.locator('[name=confirm]').fill('short')
  await create.click()
  await expect(page.getByText('The password does not meet the requirements below.')).toBeVisible()

  await page.locator('[name=password]').fill(ADMIN.password)
  await page.locator('[name=confirm]').fill(ADMIN.password)
  await create.click()
  await expect(page.getByRole('heading', { name: 'What needs you' })).toBeVisible()
  await page.context().storageState({ path: SIGNED_IN })
})
