import { expect, test, type Page } from '@playwright/test'
import { ADMIN } from './playwright.config'

test.use({ storageState: { cookies: [], origins: [] } })

async function signIn(page: Page, password: string) {
  await page.getByLabel('Username').fill(ADMIN.username)
  await page.locator('[name=password]').fill(password)
  await page.getByRole('button', { name: 'Sign in', exact: true }).click()
}

test('a wrong password is refused, and the right one opens the page asked for', async ({
  page,
}) => {
  await page.goto('/#/connections')
  await expect(page.getByRole('heading', { name: 'Sign in to Brokoli' })).toBeVisible()

  await signIn(page, 'NotThePassword1')
  await expect(page.getByText('invalid credentials')).toBeVisible()

  await signIn(page, ADMIN.password)
  await expect(page).toHaveURL(/#\/connections$/)
  await expect(page.getByRole('heading', { name: 'Connections', level: 1 })).toBeVisible()
})

test('signing out closes the application', async ({ page }) => {
  await page.goto('/')
  await signIn(page, ADMIN.password)
  await page.getByRole('button', { name: 'Sign out' }).click()
  await expect(page.getByRole('heading', { name: 'Sign in to Brokoli' })).toBeVisible()

  await page.goto('/#/pipelines')
  await page.reload()
  await expect(page.getByRole('heading', { name: 'Sign in to Brokoli' })).toBeVisible()
})
