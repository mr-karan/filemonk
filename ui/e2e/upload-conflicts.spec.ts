import { test, expect } from '@playwright/test'
import { login, createProject, deleteProject, uploadFile } from './helpers'

test('skip preserves the original and keep-both shows the resulting filename', async ({ page }) => {
  await login(page)
  const slug = await createProject(page, 'Upload conflicts')
  try {
    await page.goto(`/p/${slug}`)
    await uploadFile(page, 'report.txt', 'original')
    await page.locator('[data-cy="upload-conflict-policy"]').selectOption('skip')
    const input = page.locator('input[x-ref="fileInput"]')
    await input.setInputFiles({ name: 'report.txt', mimeType: 'text/plain', buffer: Buffer.from('replacement') })
    await expect(page.locator('[data-cy="upload-item"]')).toHaveAttribute('data-state', 'skipped')
    await expect(page.locator('[data-cy="upload-item"]')).toContainText('Skipped')
    await page.locator('[data-cy="upload-conflict-policy"]').selectOption('keep_both')
    await input.setInputFiles({ name: 'report.txt', mimeType: 'text/plain', buffer: Buffer.from('replacement') })
    await expect(page.locator('[data-cy="upload-item"]').last()).toHaveAttribute('data-state', 'done')
    await expect(page.locator('[data-cy="upload-item"]').last()).toContainText('Uploaded as report (1).txt')
    await page.locator('[data-cy="upload-refresh"]').click()
    const original = page.locator('tr[data-name="report.txt"] [data-cy="file-link"]')
    const renamed = page.locator('tr[data-name="report (1).txt"] [data-cy="file-link"]')
    await expect(renamed).toBeVisible()
    const originalID = await original.getAttribute('data-id')
    const renamedID = await renamed.getAttribute('data-id')
    const first = await page.request.get(`/api/v1/projects/${slug}/files/${originalID}/download?preview=1`)
    const second = await page.request.get(`/api/v1/projects/${slug}/files/${renamedID}/download?preview=1`)
    expect(await first.text()).toBe('original')
    expect(await second.text()).toBe('replacement')
  } finally {
    await deleteProject(page, slug)
  }
})

test('a batch choice skips every conflicting file and retains each outcome', async ({ page }) => {
  await login(page)
  const slug = await createProject(page, 'Batch conflicts')
  try {
    await page.goto(`/p/${slug}`)
    await uploadFile(page, 'one.txt', 'one')
    await uploadFile(page, 'two.txt', 'two')
    await page.locator('[data-cy="upload-conflict-policy"]').selectOption('skip')
    await page.locator('input[x-ref="fileInput"]').setInputFiles([
      { name: 'one.txt', mimeType: 'text/plain', buffer: Buffer.from('new one') },
      { name: 'two.txt', mimeType: 'text/plain', buffer: Buffer.from('new two') },
    ])
    await expect(page.locator('[data-cy="upload-item"][data-state="skipped"]')).toHaveCount(2)
  } finally {
    await deleteProject(page, slug)
  }
})
