import { test, expect } from '@playwright/test'
import { login, createProject, deleteProject, uploadFile } from './helpers'

test('skip preserves the original and keep-both shows the resulting filename', async ({ page }) => {
  await login(page)
  const slug = await createProject(page, 'Upload conflicts')
  try {
    await page.goto(`/p/${slug}`)
    await uploadFile(page, 'report.txt', 'original')
    await page.locator('[data-cy="upload-conflict-policy"]').selectOption('skip')
    const input = page.locator('[data-cy="upload-input"]')
    await input.setInputFiles({ name: 'report.txt', mimeType: 'text/plain', buffer: Buffer.from('replacement') })
    await expect(page.locator('[data-cy="upload-item"]').getByRole('status')).toContainText('Skipped')
    await page.locator('[data-cy="upload-conflict-policy"]').selectOption('keep_both')
    await input.setInputFiles({ name: 'report.txt', mimeType: 'text/plain', buffer: Buffer.from('replacement') })
    await expect(page.locator('[data-cy="upload-item"]').last().getByRole('status')).toHaveText('Uploaded as report (1).txt')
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
    await page.locator('[data-cy="upload-input"]').setInputFiles([
      { name: 'one.txt', mimeType: 'text/plain', buffer: Buffer.from('new one') },
      { name: 'two.txt', mimeType: 'text/plain', buffer: Buffer.from('new two') },
    ])
    for (const [name, original] of [['one.txt', 'one'], ['two.txt', 'two']]) {
      const item = page.locator(`[data-cy="upload-item"][data-name="${name}"]`)
      await expect(item.getByRole('status')).toContainText('Skipped')
      const link = page.getByRole('link', { name, exact: true })
      const href = await link.getAttribute('href')
      expect(await (await page.request.get(href || '')).text()).toBe(original)
    }
  } finally {
    await deleteProject(page, slug)
  }
})
