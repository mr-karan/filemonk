import { test, expect } from '@playwright/test'
import { createProject, deleteProject, login } from './helpers'

test('watch a folder, see the bell, and stop on the account page', async ({ page }) => {
  await login(page)
  const slug = await createProject(page, 'Watched')
  const created = await page.request.post(`/api/v1/projects/${slug}/folders`, { data: { name: 'Reports' } })
  expect(created.ok(), await created.text()).toBeTruthy()

  const smtp = '/api/v1/admin/settings/smtp'
  const row = page.locator('tr[data-name="Reports"]')
  const menu = row.getByRole('button', { name: 'Actions for Reports' })
  try {
    // Nothing offers it without a mail relay.
    await page.request.delete(smtp)
    await page.goto(`/p/${slug}`)
    await menu.click()
    await expect(row.locator('[data-cy="btn-share"]')).toBeVisible()
    await expect(page.locator('[data-cy="btn-watch"]')).toHaveCount(0)

    const relay = await page.request.put(smtp, {
      data: { host: 'relay.example.com', port: 587, from_address: 'files@example.com', tls_mode: 'starttls' },
    })
    expect(relay.status()).toBe(200)
    await page.goto(`/p/${slug}`)
    await expect(row.locator('[data-cy="watching"]')).toHaveCount(0)
    await menu.click()
    await row.locator('[data-cy="btn-watch"]').click()
    const dialog = page.locator('[data-cy="watch-dialog"]')
    await expect(dialog.getByRole('heading')).toHaveText('Watch “Reports”')
    await dialog.locator('[data-cy="watch-subfolders"]').uncheck()
    await dialog.locator('[data-cy="btn-confirm-watch"]').click()
    await expect(row.locator('[data-cy="watching"]')).toHaveText('Watching')
    await expect(page.getByText('Watching “Reports”')).toBeVisible()

    // The open folder shows it too, and its own menu stops it.
    await row.locator('[data-cy="folder-link"]').click()
    await expect(page.locator('[data-cy="folder-watching"]')).toBeVisible()
    await page.locator('[data-cy="btn-project-menu"]').click()
    await expect(page.locator('#project-menu [data-cy="btn-stop-watching"]')).toBeVisible()

    await page.goto('/account')
    const watched = page.locator('[data-cy="watched-folder"][data-name="Reports"]')
    await expect(watched).toContainText('Watched · This folder only')
    await expect(watched.getByRole('link', { name: 'Reports' })).toHaveAttribute('href', new RegExp(`^/p/${slug}/folders/`))
    const note = page.locator('[data-cy="watch-emails-off"]')
    await expect(note).toBeHidden()
    await page.locator('[data-cy="email-notifications"]').uncheck()
    await expect(note).toBeVisible()
    await page.locator('[data-cy="email-notifications"]').check()
    await expect(note).toBeHidden()

    await watched.locator('[data-cy="btn-stop-watching"]').click()
    await expect(watched).toHaveCount(0)
    await page.goto(`/p/${slug}`)
    await expect(row).toBeVisible()
    await expect(row.locator('[data-cy="watching"]')).toHaveCount(0)
  } finally {
    await page.request.put('/api/v1/users/me/email-notifications', { data: { enabled: true } })
    await page.request.delete(smtp)
    await deleteProject(page, slug)
  }
})
