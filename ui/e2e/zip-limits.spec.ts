import { execFileSync } from 'node:child_process'
import { expect, test, type Page } from '@playwright/test'
import { createProject, deleteProject, login, uploadFile } from './helpers'

const limitMessage = 'ZIP is limited to 10 GiB of uncompressed files'

async function expectZIPLimit(page: Page, control: string) {
  const navigation = page.waitForResponse(response =>
    response.request().isNavigationRequest() && response.url().includes('/api/v1/'))
  await page.locator(control).click()
  const response = await navigation
  expect(response.status()).toBe(422)
  expect(response.headers()['content-type']).toContain('text/html')
  await expect(page.getByRole('heading', { name: 'ZIP download unavailable' })).toBeVisible()
  await expect(page.getByText(limitMessage, { exact: true })).toBeVisible()
  const back = page.getByRole('link', { name: 'Go back' })
  await expect(back).toBeVisible()
  return back
}

test('ZIP download limits show a styled page for folder, selection and public links', async ({ page, browser }, testInfo) => {
  await login(page)
  const slug = await createProject(page, 'ZIP limit')
  try {
    const response = await page.request.post(`/api/v1/projects/${slug}/folders`, { data: { name: 'Bundle' } })
    expect(response.status()).toBe(201)
    const folderID = (await response.json()).data.id
    await page.goto(`/p/${slug}/folders/${folderID}`)
    await uploadFile(page, 'archive.bin', 'small fixture')

    // Only the metadata is needed to exercise the real 10 GiB ceiling.
    execFileSync('bun', ['--eval', `
      const db = new Bun.SQL(process.env.FILEMONK_TEST_DATABASE_URL ??
        'postgres://filemonk:devpassword@localhost:5432/filemonk?sslmode=disable')
      const [folderID] = process.argv.slice(1)
      const rows = await db.unsafe(
        "UPDATE files SET size_bytes = $1 WHERE folder_id = $2 AND name = $3 RETURNING id",
        [11 * 1024 ** 3, folderID, 'archive.bin'],
      )
      if (rows.length !== 1) throw new Error('Expected one ZIP limit fixture in the test database')
      await db.close()
    `, folderID], { timeout: 5_000 })

    const link = await page.request.post(`/api/v1/projects/${slug}/share-links`, {
      data: { resource_type: 'folder', resource_id: folderID },
    })
    expect(link.status()).toBe(201)
    const { token } = (await link.json()).data

    await page.goto(`/p/${slug}`)
    const back = await expectZIPLimit(page, '[data-cy="btn-folder-zip"]')
    await expect(back).toHaveAttribute('href', `/p/${slug}`)
    const desktop = page.viewportSize() ?? { width: 1280, height: 720 }
    for (const theme of ['light', 'dark']) {
      await page.evaluate(mode => localStorage.setItem('fm-theme', mode), theme)
      await page.reload()
      await expect(page.locator('html')).toHaveAttribute('data-theme', theme)
      await page.setViewportSize(desktop)
      await page.screenshot({ path: testInfo.outputPath(`zip-limit-${theme}-desktop.png`) })
      await page.setViewportSize({ width: 390, height: 844 })
      await page.screenshot({ path: testInfo.outputPath(`zip-limit-${theme}-mobile.png`) })
    }
    await page.setViewportSize(desktop)

    await back.click()
    await page.getByRole('checkbox', { name: 'Select Bundle' }).check()
    await expectZIPLimit(page, '[data-cy="btn-selection-zip"]')

    const anon = await browser.newContext()
    try {
      const publicPage = await anon.newPage()
      await publicPage.goto(`/s/${token}`)
      const publicBack = await expectZIPLimit(publicPage, '[data-cy="btn-download-zip"]')
      await expect(publicBack).toHaveAttribute('href', `/s/${token}`)
    } finally {
      await anon.close()
    }
  } finally {
    await deleteProject(page, slug)
  }
})
