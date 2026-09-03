import { test, expect } from '@playwright/test'
import { createProject, deleteProject, login } from './helpers'

async function setUploadPolicy(page, allowedExtensions: string[], allowExtensionlessFiles = false) {
  const response = await page.request.put('/api/v1/admin/settings', {
    data: {
      allowed_file_extensions: allowedExtensions,
      allow_extensionless_files: allowExtensionlessFiles,
    },
  })
  expect(response.ok(), await response.text()).toBeTruthy()
  return response.json()
}

test.describe('Upload extension policy', () => {
  test.afterEach(async ({ page }) => {
    await setUploadPolicy(page, [])
  })

  test('the Files form saves the server-normalized extension list', async ({ page }) => {
    await login(page)
    await setUploadPolicy(page, [])
    await page.goto('/admin/settings/files')

    await page.locator('[data-cy="restrict-file-types"]').check()
    await page.locator('[data-cy="allowed-file-extensions"]').fill(' PDF,\n.tar.gz, jpg, .PDF ')
    await page.locator('[data-cy="allow-extensionless-files"]').check()

    await Promise.all([
      page.waitForResponse((response) => response.url().includes('/api/v1/admin/settings')
        && response.request().method() === 'PUT' && response.ok()),
      page.locator('[data-cy="btn-save-settings"]').click(),
    ])

    await expect(page.locator('[data-cy="allowed-file-extensions"]')).toHaveValue('.jpg, .pdf, .tar.gz')
    await expect(page.locator('[data-cy="allow-extensionless-files"]')).toBeChecked()
  })

  test('picker and drop preflight reject locally without sending uploads', async ({ page }) => {
    await login(page)
    await setUploadPolicy(page, ['.pdf'])
    const slug = await createProject(page, 'E2E Upload Policy')
    let uploadRequests = 0

    await page.route(`**/api/v1/projects/${slug}/upload`, async (route) => {
      uploadRequests += 1
      await route.abort()
    })
    await page.goto(`/p/${slug}`)
    await expect(page.locator('input[type="file"]')).toHaveAttribute('accept', '.pdf')

    await page.setInputFiles('input[type="file"]', {
      name: 'script.sh', mimeType: 'text/plain', buffer: Buffer.from('echo nope'),
    })
    await expect(page.locator('.upload-item[data-state="error"]')).toContainText('Not uploaded')
    await expect(page.locator('.upload-item[data-state="error"]')).toContainText('Allowed file types: PDF')

    await page.evaluate(() => {
      const transfer = new DataTransfer()
      transfer.items.add(new File(['nope'], 'also.exe', { type: 'application/octet-stream' }))
      document.body.dispatchEvent(new DragEvent('drop', { bubbles: true, dataTransfer: transfer }))
    })
    await expect(page.locator('.upload-item[data-state="error"]')).toHaveCount(2)
    expect(uploadRequests).toBe(0)

    await deleteProject(page, slug)
  })

  test('a structured 415 overrides the local policy and keeps the list compact', async ({ page }) => {
    await login(page)
    await setUploadPolicy(page, ['.pdf'])
    const slug = await createProject(page, 'E2E Upload Policy Error')
    const extensions = ['.a', '.b', '.c', '.d', '.e', '.f', '.g', '.h', '.i', '.j']

    await page.route(`**/api/v1/projects/${slug}/upload`, async (route) => {
      await route.fulfill({
        status: 415,
        contentType: 'application/json',
        body: JSON.stringify({
          error: 'This file type is not allowed.',
          code: 'file_type_not_allowed',
          filename: 'report.pdf',
          allowed_extensions: extensions,
          allow_extensionless_files: false,
        }),
      })
    })
    await page.goto(`/p/${slug}`)
    await page.setInputFiles('input[type="file"]', {
      name: 'report.pdf', mimeType: 'application/pdf', buffer: Buffer.from('pdf'),
    })

    const error = page.locator('.upload-item[data-state="error"]')
    await expect(error).toContainText('Not uploaded')
    await expect(error).toContainText('Allowed file types: A, B, C, D, E, F, G, H and 2 more')
    await expect(error).not.toContainText('filename')

    await deleteProject(page, slug)
  })
})
