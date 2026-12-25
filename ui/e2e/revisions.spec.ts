import { test, expect } from '@playwright/test'
import { answerConflict, login, createProject, deleteProject, uploadFile } from './helpers'

test('upload, download and restore versions retain the logical file', async ({ page }) => {
  await login(page)
  const slug = await createProject(page, 'File versions')
  try {
    await page.goto(`/p/${slug}`)
    await uploadFile(page, 'report.txt', 'original bytes')
    const row = page.locator('tr[data-name="report.txt"]')
    const href = await row.getByRole('link', { name: 'report.txt' }).getAttribute('href')
    if (!href) throw new Error('Uploaded file has no download link')
    await page.getByRole('button', { name: 'Actions for report.txt' }).click()
    await row.locator('[data-cy="btn-versions"]').click()
    const versions = page.locator('[data-cy="version-row"]')
    await expect(versions).toHaveCount(1)
    await expect(page).toHaveTitle(/Version history \| report\.txt/)
    const history = page.url()
    const url = await versions.getByRole('link', { name: 'Download' }).getAttribute('href')
    if (!url) throw new Error('Original version has no download link')
    let resumeUpload = () => {}
    const pause = new Promise<void>(resolve => { resumeUpload = resolve })
    await page.route('**/api/v1/projects/*/upload/**', async route => {
      if (route.request().method() === 'PATCH') await pause
      await route.continue()
    })
    try {
      await page.locator('[data-cy="version-upload"]').setInputFiles({ name: 'different-name.txt', mimeType: 'text/plain', buffer: Buffer.from('replacement bytes') })
      await expect(page.locator('[data-cy="version-progress"]')).toBeVisible()
    } finally {
      resumeUpload()
    }
    await expect(versions).toHaveCount(2)
    expect(await (await page.request.get(href)).text()).toBe('replacement bytes')
    const original = versions.filter({ has: page.locator(`a[href="${url}"]`) })
    expect(await (await page.request.get(url)).text()).toBe('original bytes')
    await original.locator('[data-cy="version-restore"]').click()
    await page.getByRole('dialog').getByRole('button', { name: 'Restore', exact: true }).click()
    await expect(versions).toHaveCount(3)
    expect(await (await page.request.get(href)).text()).toBe('original bytes')
    await page.getByRole('link', { name: 'Back to files' }).click()
    const report = row.getByRole('link', { name: 'report.txt' })
    await expect(report).toHaveAttribute('href', href)
    // A file chosen before the page's script runs is ignored.
    await page.waitForLoadState()
    await page.locator('[data-cy="upload-input"]').setInputFiles({ name: 'report.txt', mimeType: 'text/plain', buffer: Buffer.from('batch replacement') })
    await answerConflict(page, 'replace')
    await expect(page.getByText('Uploaded 1 file', { exact: true })).toBeVisible()
    expect(await (await page.request.get(href)).text()).toBe('batch replacement')
    await page.getByRole('button', { name: 'Actions for report.txt' }).click()
    await row.locator('[data-cy="btn-versions"]').click()
    await expect(page).toHaveURL(history)
    await expect(versions).toHaveCount(4)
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
      await answerConflict(page, 'replace')

      await expect.poll(async () => {
        const response = await page.request.get(`/api/v1/projects/${slug}/files/${fileID}/download?preview=1`)
        return response.text()
      }).toBe('replacement bytes')
    } finally {
      await deleteProject(page, slug)
    }
  })
}
