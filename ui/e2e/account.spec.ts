import { test, expect } from '@playwright/test'
import { login } from './helpers'

test('changes the password from Account and keeps the current browser signed in', async ({ page, browser, baseURL }) => {
  await login(page)
  const email = `account-${Date.now()}@example.com`
  const invited = await page.request.post('/api/v1/users', { data: { email, name: 'Account tester' } })
  expect(invited.status()).toBe(201)
  const { data } = await invited.json()
  const context = await browser.newContext({ baseURL })

  try {
    const currentPassword = 'initial-test-password'
    const redeemed = await context.request.post('/api/v1/auth/invite/redeem', {
      data: { token: data.invite_token, password: currentPassword },
    })
    expect(redeemed.status()).toBe(200)
    const account = await context.newPage()
    await account.goto('/account')
    await expect(account.locator('.page-subtitle')).toContainText(email)
    await account.locator('[data-cy="current-password"]').fill(currentPassword)
    await account.locator('[data-cy="new-password"]').fill('changed-test-password')
    await account.locator('[data-cy="confirm-password"]').fill('changed-test-password')
    const changed = account.waitForResponse(response => response.url().endsWith('/api/v1/users/me/password'))
    await account.locator('[data-cy="change-password"]').click()
    expect((await changed).status()).toBe(204)
    await expect(account.getByText('Password changed.', { exact: true })).toBeVisible()
    await expect(account).toHaveURL('/account')
    expect((await context.request.get('/api/v1/users/me')).status()).toBe(200)
  } finally {
    await context.close()
    await page.request.delete(`/api/v1/users/${data.user.id}`)
  }
})

test('Account saves optional email preferences when a relay is configured', async ({ page }) => {
  await login(page)
  const smtp = '/api/v1/admin/settings/smtp'
  const original = (await (await page.request.get(smtp)).json()).data
  const toggle = page.locator('[data-cy="email-notifications"]')
  await page.goto('/account')
  if (!original.configured) {
    await expect(toggle).toHaveCount(0)
    const response = await page.request.put(smtp, {
      data: { host: 'relay.example.com', port: 587, from_address: 'files@example.com', tls_mode: 'starttls' },
    })
    expect(response.status()).toBe(200)
  }
  const preference = '/api/v1/users/me/email-notifications'
  try {
    await page.reload()
    await expect(toggle).toBeChecked()
    const saved = page.waitForResponse(response => response.url().endsWith(preference))
    await toggle.uncheck()
    expect((await saved).status()).toBe(204)
    await page.reload()
    await expect(toggle).not.toBeChecked()
  } finally {
    await page.request.put(preference, { data: { enabled: true } })
    if (!original.configured) await page.request.delete(smtp)
  }
})
