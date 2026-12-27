import { test, expect } from '@playwright/test'
import { createProject, deleteProject, login } from './helpers'

test('issue, list and revoke a scoped service account token', async ({ page }) => {
  await login(page)
  const slug = await createProject(page, 'Release reports')
  const name = `${Date.now()}-`.padEnd(250, 'a')
  await page.goto('/admin/service-accounts')
  await page.locator('[data-cy="btn-new-service-account"]').click()
  await page.locator('[data-cy="sa-name"]').fill(name)
  await expect(page.locator('dialog[open] input[type=email]')).toHaveCount(0)
  await page.locator('[data-cy="btn-create-sa"]').click()
  const address = page.locator('[data-cy="sa-address"]')
  await expect(address).toBeVisible()
  const account = new URL(page.url()).pathname.split('/')[3]
  try {
    await page.locator('[data-cy="btn-issue-token"]').click()
    await expect(page.locator('[data-cy="token-access"]')).toHaveValue('read')
    await expect(page.locator('[data-cy="token-expiry"]')).toHaveValue('90')
    await expect(page.locator('[data-cy="token-admin"]')).toHaveCount(0)
    await expect(page.locator('[data-cy="token-all-projects"]')).not.toBeChecked()
    const project = page.locator('[data-cy="token-project"]')
    await expect(project).toHaveJSProperty('required', true)
    await page.locator('[data-cy="token-name"]').fill('Weekly report')
    await project.fill(slug)
    await page.locator('[data-cy="btn-create-token"]').click()
    // The text is always in the page. Wait until it shows, or the request may
    // see the membership below.
    await expect(page.locator('[data-cy="token-project-error"]')).toBeVisible()

    const membership = await page.request.post(`/api/v1/projects/${slug}/members`, {
      data: { email: await address.textContent(), role: 'viewer' },
    })
    expect(membership.status()).toBe(201)
    await page.locator('[data-cy="btn-create-token"]').click()
    const secret = page.locator('[data-cy="token-value"]')
    await expect(secret).toBeVisible()
    expect(await secret.inputValue()).toMatch(/^fm_pat_/)
    await page.locator('[data-cy="token-done"]').click()
    const row = page.locator('[data-cy="token-row"][data-name="Weekly report"]')
    await expect(row).toContainText('Active')
    await expect(row).toContainText(slug)
    await expect(row).toContainText('Read only')
    await expect(secret).toHaveValue('')
    await page.locator('[data-cy="sa-back"]').click()
    await page.locator(`[data-name="${name}"] [data-cy="sa-tokens"]`).click()
    await row.locator('[data-cy="btn-revoke"]').click()
    await expect(page.locator('[data-confirm-title]')).toContainText('Weekly report')
    await page.locator('dialog[open] [data-confirm-ok]').click()
    await expect(row).toContainText('Revoked')
    await expect(row.locator('[data-cy="btn-revoke"]')).toHaveCount(0)
  } finally {
    await page.request.delete(`/api/v1/service-accounts/${account}`)
    await deleteProject(page, slug)
  }
})
