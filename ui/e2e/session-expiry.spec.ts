import { test, expect, type Page } from '@playwright/test'
import { createProject, deleteProject, login, uploadFile } from './helpers'

async function expireAccessCookie(page: Page) {
  if (process.env.FILEMONK_TEST_SHORT_SESSION) {
    await expect.poll(async () => {
      const cookies = await page.context().cookies()
      return cookies.some(cookie => cookie.name === 'fm_session')
    }, { timeout: 10_000 }).toBe(false)
  } else {
    await page.context().clearCookies({ name: 'fm_session' })
  }
  expect((await page.context().cookies()).some(cookie => cookie.name === 'fm_refresh')).toBe(true)
}

test('renews an expired access cookie during an account API write', async ({ page }) => {
  await login(page)
  await page.locator('[data-cy="nav-account"]').click()
  await expect(page.getByRole('heading', { name: 'Account', exact: true })).toBeVisible()
  await page.locator('[data-cy="account-tokens"]').click()
  await page.locator('[data-cy="btn-new-token"]').click()
  await expect(page.locator('[data-cy="token-access"]')).toHaveValue('read')
  const name = `expiry-check-${Date.now()}`
  await page.locator('[data-cy="token-name"]').fill(name)
  await expireAccessCookie(page)

  const renewed = page.waitForResponse(response => response.url().endsWith('/api/v1/auth/session') && response.status() === 204)
  await page.locator('[data-cy="btn-create-token"]').click()
  await expect(page.locator('[data-cy="token-value"]')).toBeVisible()
  await renewed
  await page.keyboard.press('Escape')
  const token = page.locator(`[data-cy="token-row"][data-name="${name}"]`)
  await expect(token).toContainText('Read only')
  await token.locator('[data-cy="btn-revoke"]').click()
  await page.locator('dialog[open] [data-confirm-ok]').click()
  await expect(token).toContainText('Revoked')
})

test('renews an expired access cookie between TUS upload chunks', async ({ page }) => {
  await login(page)
  const slug = await createProject(page, 'E2E TUS Session Renewal')
  await page.goto(`/p/${slug}`)
  let firstChunk = true

  await page.route(`**/api/v1/projects/${slug}/upload/**`, async route => {
    if (route.request().method() !== 'PATCH' || !firstChunk) {
      await route.continue()
      return
    }

    firstChunk = false
    const response = await route.fetch()
    expect(response.status()).toBe(204)
    await expireAccessCookie(page)
    await route.fulfill({ response })
  })

  const renewed = page.waitForResponse(response => response.url().endsWith('/api/v1/auth/session') && response.status() === 204)
  await uploadFile(page, 'expiry-upload.bin', Buffer.alloc(6 * 1024 * 1024, 97), 'application/octet-stream')
  await renewed
  expect(firstChunk).toBe(false)
  await deleteProject(page, slug)
})
