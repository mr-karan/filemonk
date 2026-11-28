import { test, expect } from '@playwright/test'
import { login, createProject, deleteProject, uploadFile } from './helpers'

test('upload, download and restore versions retain the logical file', async ({ page }) => {
  await login(page)
  const slug = await createProject(page, 'File versions')
  try {
    await page.goto(`/p/${slug}`)
    await uploadFile(page, 'report.txt', 'original bytes')
    const row = page.locator('tr[data-name="report.txt"]')
    const fileID = await row.getAttribute('data-file-id')
    await page.getByRole('button', { name: 'Actions for report.txt' }).click()
    await row.locator('[data-cy="btn-versions"]').click()
    await expect(page.locator('[data-cy="version-row"]')).toHaveCount(1)
    const originalID = await page.locator('[data-cy="version-row"]').getAttribute('data-revision-id')
    await page.locator('[data-cy="version-upload"]').setInputFiles({ name: 'different-name.txt', mimeType: 'text/plain', buffer: Buffer.from('replacement bytes') })
    await expect(page.locator('[data-cy="version-row"]')).toHaveCount(2)
    const original = page.locator(`[data-revision-id="${originalID}"]`)
    const url = await original.locator('[data-cy="version-download"]').getAttribute('href')
    expect(url).toBeTruthy()
    const download = await page.request.get(url || '')
    expect(await download.text()).toBe('original bytes')
    await original.locator('[data-cy="version-restore"]').click()
    await page.getByRole('dialog').getByRole('button', { name: 'Confirm', exact: true }).click()
    await expect(page.locator('[data-cy="version-row"]')).toHaveCount(3)
    const current = await page.request.get(`/api/v1/projects/${slug}/files/${fileID}/download?preview=1`)
    expect(await current.text()).toBe('original bytes')
    await page.getByRole('link', { name: 'Back to files' }).click()
    await expect(page.locator('tr[data-name="report.txt"]')).toHaveAttribute('data-file-id', fileID || '')
    const before = await page.locator('tr[data-name="report.txt"]').getAttribute('data-revision-id')
    await page.locator('[data-cy="upload-conflict-policy"]').selectOption('replace')
    await page.locator('[data-cy="upload-input"]').setInputFiles({ name: 'report.txt', mimeType: 'text/plain', buffer: Buffer.from('batch replacement') })
    await expect(page.locator('tr[data-name="report.txt"]')).not.toHaveAttribute('data-revision-id', before || '')
    await expect(page.locator('tr[data-name="report.txt"]')).toHaveAttribute('data-file-id', fileID || '')
    await page.goto(`/p/${slug}/files/${fileID}/versions`)
    await expect(page.locator('[data-cy="version-row"]')).toHaveCount(4)
  } finally { await deleteProject(page, slug) }
})

for (const filename of ['report.txt', '__proto__']) {
  test(`replace targets the current folder when search hides ${filename}`, async ({ page }) => {
    await login(page)
    const slug = await createProject(page, 'Replace while searching')
    try {
      await page.goto(`/p/${slug}`)
      await uploadFile(page, filename, 'original bytes')
      const fileID = await page.locator(`tr[data-name="${filename}"]`).getAttribute('data-file-id')

      await page.goto(`/p/${slug}?q=unmatched`)
      await expect(page.locator(`tr[data-name="${filename}"]`)).toHaveCount(0)
      const files = await page.evaluateHandle((name) => {
        const transfer = new DataTransfer()
        transfer.items.add(new File(['replacement bytes'], name, { type: 'text/plain' }))
        return transfer
      }, filename)
      await page.locator('main').dispatchEvent('drop', { dataTransfer: files })

      await expect.poll(async () => {
        const response = await page.request.get(`/api/v1/projects/${slug}/files/${fileID}/download?preview=1`)
        return response.text()
      }).toBe('replacement bytes')
    } finally {
      await deleteProject(page, slug)
    }
  })
}
