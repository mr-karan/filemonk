import { test, expect } from '@playwright/test'
import { login, createProject, deleteProject } from './helpers'

test.describe('Server error feedback', () => {
  let slug: string

  test.beforeEach(async ({ page }) => {
    await login(page)
    slug = await createProject(page, 'E2E Errors')
    await page.goto(`/p/${slug}`)
  })

  test.afterEach(async ({ page }) => {
    await deleteProject(page, slug)
  })

  test('a 500 during upload shows the server reason as a toast', async ({ page }) => {
    await page.route(`**/api/v1/projects/${slug}/upload/`, (route) => route.fulfill({
      status: 500,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'error', message: 'failed to upload chunk', error_type: 'server_error' }),
    }))

    await page.setInputFiles('input[type="file"]', {
      name: 'doomed.txt', mimeType: 'text/plain', buffer: Buffer.from('x'),
    })

    // The toast is an <output> element, which is a live region — a screen
    // reader announces it without focus moving.
    const toast = page.locator('.toast-container output')
    await expect(toast).toContainText('Server error')
    await expect(toast).toContainText('failed to upload chunk')

    const status = page.locator('[data-cy="upload-item"][data-name="doomed.txt"]').getByRole('status')
    await expect(status).toHaveText('failed to upload chunk')
  })

  test('an edge HTML rejection becomes a compact upload message', async ({ page }) => {
    await page.route(`**/api/v1/projects/${slug}/upload/**`, (route) => {
      if (route.request().method() !== 'PATCH') return route.continue()
      return route.fulfill({
        status: 403,
        contentType: 'text/html',
        body: `<!doctype html><html><body>Request blocked. Ray ID: ${'x'.repeat(1000)}</body></html>`,
      })
    })

    await page.setViewportSize({ width: 390, height: 844 })
    await page.setInputFiles('input[type="file"]', {
      name: 'blocked.sh', mimeType: 'application/x-sh', buffer: Buffer.from('#!/bin/sh'),
    })

    const message = 'This file was blocked by the upload security policy. Its type or contents may not be allowed.'
    const toast = page.locator('.toast-container output')
    const item = page.locator('[data-cy="upload-item"][data-name="blocked.sh"]')
    const status = item.getByRole('status')

    await expect(toast).toContainText('Not allowed')
    await expect(toast).toContainText(message)
    await expect(status).toHaveText(message)
    await expect(item).not.toContainText('Ray ID')
    await expect.poll(() => status.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(1)

    await expect.poll(() => item.evaluate((row) => row.scrollWidth - row.clientWidth))
      .toBeLessThanOrEqual(1)
  })

  test('a quota failure reads as storage, not as a generic error', async ({ page }) => {
    await page.route(`**/api/v1/projects/${slug}/upload/`, (route) => route.fulfill({
      status: 507,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'error', message: 'project storage quota exceeded', error_type: 'project_quota_exceeded' }),
    }))

    await page.setInputFiles('input[type="file"]', {
      name: 'big.bin', mimeType: 'application/octet-stream', buffer: Buffer.from('y'),
    })

    const toast = page.locator('.toast-container output')
    await expect(toast).toContainText('Storage full')
    await expect(toast).toContainText('project storage quota exceeded')
  })

  test('a conflict shows its own reason', async ({ page }) => {
    await page.route('**/api/v1/projects/*/folders', (route) => route.fulfill({
      status: 409,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'error', message: 'the destination folder no longer exists', error_type: 'folder_gone' }),
    }))

    await page.click('[data-cy="btn-new-folder"]')
    await page.fill('[data-cy="folder-name"]', 'Reports')
    await page.click('[data-cy="btn-create-folder"]')

    const toast = page.locator('.toast-container output')
    await expect(toast).toContainText('Request refused')
    await expect(toast).toContainText('the destination folder no longer exists')
  })

  test('a 403 on folder creation names the permission problem', async ({ page }) => {
    await page.route('**/api/v1/projects/*/folders', (route) => route.fulfill({
      status: 403,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'error', message: 'you do not have permission to create folders here', error_type: 'forbidden' }),
    }))

    await page.click('[data-cy="btn-new-folder"]')
    await page.fill('[data-cy="folder-name"]', 'Reports')
    await page.click('[data-cy="btn-create-folder"]')

    const toast = page.locator('.toast-container output')
    await expect(toast).toContainText('Not allowed')
    await expect(toast).toContainText('you do not have permission to create folders here')

    const name = page.getByRole('dialog').locator('[data-cy="folder-name"]')
    await expect(name).toBeVisible()
    await expect(name).toHaveValue('Reports')
  })
})
