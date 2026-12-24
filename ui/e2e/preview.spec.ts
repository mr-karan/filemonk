import { test, expect } from '@playwright/test'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { login, createProject, deleteProject, uploadFile } from './helpers'

const fixtures = path.join(path.dirname(fileURLToPath(import.meta.url)), 'fixtures')

// Clicking a file must open a preview over the listing, never navigate the
// tab to a storage URL; downloading must save bytes while the page stays put.
test.describe('File preview and download', () => {
  let slug: string

  test.beforeEach(async ({ page }) => {
    await login(page)
    slug = await createProject(page, 'E2E Preview')
    await page.goto(`/p/${slug}`)
  })

  test.afterEach(async ({ page }) => {
    await deleteProject(page, slug)
  })

  test('previewing a text file shows its contents without leaving the folder', async ({ page }) => {
    const content = `first line of the preview\nsecond line with ünïcode\n${'filler '.repeat(50)}`
    await uploadFile(page, 'notes.txt', content)

    await page.locator('tr[data-name="notes.txt"] a[data-cy="file-link"]').click()

    const dialog = page.locator('dialog[data-cy="preview-dialog"]')
    await expect(dialog).toBeVisible()
    await expect(dialog.locator('[data-cy="preview-name"]')).toHaveText('notes.txt')
    await expect(dialog.locator('[data-cy="preview-text"]')).toContainText('second line with ünïcode')

    // The whole point: the tab is still on the folder, not on a storage URL.
    expect(page.url()).toContain(`/p/${slug}`)

    // Escape dismisses it.
    await page.keyboard.press('Escape')
    await expect(dialog).not.toBeVisible()
  })

  test('Markdown renders formatting without executing uploaded HTML or fetching images', async ({ page }) => {
    const requests: string[] = []
    page.on('request', request => requests.push(request.url()))
    const payload = '# heading\n<img src=x onerror="document.title=\'xss\'">\n\n<div x-init="document.title=\'xss\'">raw</div>\n\n![tracker](https://example.com/preview-tracker)\n\n[bad](javascript:alert%281%29)\n\n[relative](/logout)\n\n[web](https://example.com)'
    await uploadFile(page, 'evil.md', payload)

    await page.locator('tr[data-name="evil.md"] a[data-cy="file-link"]').click()

    const document = page.locator('[data-cy="preview-document"]')
    await expect(document.locator('h1')).toHaveText('heading')
    await expect(document).toContainText('<img src=x onerror=')
    await expect(document.locator('a')).toHaveCount(1)
    await expect(document.locator('a')).toHaveAttribute('rel', 'noopener noreferrer')
    await expect(page.locator('dialog[data-cy="preview-dialog"] .preview-body img')).toHaveCount(0)
    expect(await page.title()).not.toBe('xss')
    expect(requests.some(url => url.includes('preview-tracker'))).toBe(false)
    await page.locator('[data-cy="preview-source-toggle"]').click()
    await expect(page.locator('[data-cy="preview-text"]')).toHaveText(payload)
    await page.locator('[data-cy="preview-source-toggle"]').click()
    await expect(document.locator('h1')).toHaveText('heading')
  })

  test('CSV previews preserve cells, sort the sample, and support headerless files', async ({ page }) => {
    const payload = 'Name,Name,Count\r\n"line one\nline two","<img src=x onerror=alert(1)>",10\r\nother,plain,2'
    await uploadFile(page, 'table.csv', payload, 'text/csv')
    await page.locator('tr[data-name="table.csv"] [data-cy="file-link"]').click()
    const table = page.locator('[data-cy="preview-table"]')
    await expect(table.locator('tbody tr')).toHaveCount(2)
    await expect(table.locator('tbody tr').first().locator('td').first()).toHaveText('line one\nline two')
    await expect(table.locator('img')).toHaveCount(0)
    await table.locator('[data-cy="preview-sort"]').nth(2).click()
    await expect(table.locator('tbody tr').first()).toContainText('other')
    await table.locator('[data-cy="preview-sort"]').nth(2).click()
    await expect(table.locator('tbody tr').first()).toContainText('line one')
    await page.locator('[data-cy="preview-header-toggle"]').uncheck()
    await expect(table.locator('tbody tr')).toHaveCount(3)
    await page.locator('[data-cy="preview-source-toggle"]').click()
    await expect(page.locator('[data-cy="preview-text"]')).toContainText('Name,Name,Count')
  })

  test('JSON previews retain large integers and allow nested objects to collapse', async ({ page }) => {
    await uploadFile(page, 'data.json', '{"id":9007199254740993,"nested":{"text":"<script>alert(1)</script>"}}', 'application/json')
    await page.locator('tr[data-name="data.json"] [data-cy="file-link"]').click()
    const document = page.locator('[data-cy="preview-document"]')
    await expect(document).toContainText('9007199254740993')
    await expect(document.locator('script')).toHaveCount(0)
    const nested = document.locator('details details')
    await expect(nested).toHaveAttribute('open', '')
    await nested.locator('summary').click()
    await expect(nested).not.toHaveAttribute('open', '')
  })

  test('invalid JSON falls back to source with a parse error', async ({ page }) => {
    await uploadFile(page, 'broken.json', '{"key":}', 'application/json')
    await page.locator('tr[data-name="broken.json"] [data-cy="file-link"]').click()
    await expect(page.locator('[data-cy="preview-notice"]')).toContainText('Invalid JSON')
    await expect(page.locator('[data-cy="preview-text"]')).toHaveText('{"key":}')
    await expect(page.locator('[data-cy="preview-source-toggle"]')).toBeDisabled()
  })

  test('public text preview requests stay on the authorized server endpoint', async ({ page }) => {
    await uploadFile(page, 'public.txt', 'Same-origin preview bytes')
    const id = await page.locator('tr[data-name="public.txt"] [data-cy="file-link"]').getAttribute('data-id')
    if (!id) throw new Error('Uploaded file has no identity')
    const response = await page.request.post(`/api/v1/projects/${slug}/share-links`, {
      data: { resource_type: 'file', resource_id: id },
    })
    expect(response.status()).toBe(201)
    const result = await response.json()
    if (typeof result.data?.token !== 'string') throw new Error('Share creation returned no token')
    const preview = await page.request.get(`/api/v1/s/${result.data.token}/download?preview=1`, { maxRedirects: 0 })
    expect(preview.status()).toBe(200)
    expect(await preview.text()).toBe('Same-origin preview bytes')
  })

  test('previewing an image shows the image', async ({ page }) => {
    const jpeg = fs.readFileSync(path.join(fixtures, 'wallpaper-1.jpg'))
    await uploadFile(page, 'photo.jpg', jpeg, 'image/jpeg')

    await page.locator('tr[data-name="photo.jpg"] a[data-cy="file-link"]').click()

    const img = page.locator('dialog[data-cy="preview-dialog"] .preview-body img')
    await expect(img).toBeVisible()
    // Visible is not decoded; naturalWidth proves real pixels arrived.
    await expect.poll(() => img.evaluate((el: HTMLImageElement) => el.naturalWidth)).toBeGreaterThan(0)
  })

  test('an image preview renews an expired access cookie', async ({ page, context }) => {
    const jpeg = fs.readFileSync(path.join(fixtures, 'wallpaper-1.jpg'))
    await uploadFile(page, 'expired-session.jpg', jpeg, 'image/jpeg')

    const cookies = await context.cookies()
    const access = cookies.find(cookie => cookie.name === 'fm_session')
    const refresh = cookies.find(cookie => cookie.name === 'fm_refresh')
    if (!access || !refresh) throw new Error('Login did not set both session cookies')
    const now = Math.floor(Date.now() / 1000)
    if (access.expires > now + 5) {
      await context.addCookies([{ ...access, expires: now + 2 }])
    }
    await expect.poll(async () => (await context.cookies()).some(cookie => cookie.name === 'fm_session')).toBe(false)

    const response = page.waitForResponse(res => res.request().resourceType() === 'image' && new URL(res.url()).pathname.endsWith('/download'))
    await page.locator('tr[data-name="expired-session.jpg"] [data-cy="file-link"]').click()
    expect([200, 307]).toContain((await response).status())
    const img = page.locator('dialog[data-cy="preview-dialog"] .preview-body img')
    await expect.poll(() => img.evaluate((el: HTMLImageElement) => el.naturalWidth)).toBeGreaterThan(0)
    const renewed = await context.cookies()
    expect(renewed.some(cookie => cookie.name === 'fm_session')).toBe(true)
    const newRefresh = renewed.find(cookie => cookie.name === 'fm_refresh')
    expect(newRefresh).toBeDefined()
    expect(newRefresh?.value).not.toBe(refresh.value)
  })

  test('a PDF opens inline in the same-origin preview frame', async ({ page }) => {
    await uploadFile(page, 'report.pdf', samplePDF(), 'application/pdf')
    const responsePromise = page.waitForResponse(response => response.url().includes('/download') && response.request().isNavigationRequest())
    await page.locator('tr[data-name="report.pdf"] [data-cy="file-link"]').click()
    const response = await responsePromise
    expect(new URL(response.url()).origin).toBe(new URL(page.url()).origin)
    expect(response.status()).toBe(200)
    expect(response.headers()['content-disposition']).toMatch(/^inline/)
    expect(response.headers()['x-frame-options']).toBe('SAMEORIGIN')
    expect(response.headers()['content-security-policy']).toContain("frame-ancestors 'self'")
    const previewHeaders = (await page.request.get(response.url(), { maxRedirects: 0 })).headers()
    expect(previewHeaders['content-security-policy'].split(';').map(directive => directive.trim())).toContain('sandbox')
    await expect(page.locator('iframe.preview-frame')).toBeVisible()
    await expect.poll(async () => {
      const frame = page.frames().find(frame => frame.url() === response.url())
      return frame?.evaluate(() => document.contentType)
    }).toBe('application/pdf')

    if (process.env.FILEMONK_STORAGE__DEFAULT_BACKEND === 's3') {
      const direct = new URL(response.url())
      direct.searchParams.delete('preview')
      expect((await page.request.get(direct.toString(), { maxRedirects: 0 })).status()).toBe(307)
    }

    await page.keyboard.press('Escape')
    await uploadFile(page, 'fake.pdf', '<script>document.title = "unsafe"</script>', 'text/html')
    const url = await page.locator('tr[data-name="fake.pdf"] [data-cy="file-link"]').getAttribute('href')
    const nonPDF = await page.request.get(`${url}?preview=1`)
    expect(nonPDF.headers()['content-disposition']).toMatch(/^attachment/)
    expect(nonPDF.headers()['x-frame-options']).toBe('DENY')
  })

  test('an SVG is never rendered, only offered for download', async ({ page }) => {
    const svg = '<svg xmlns="http://www.w3.org/2000/svg"><script>document.title="svg-xss"</script></svg>'
    await uploadFile(page, 'logo.svg', svg, 'image/svg+xml')

    await page.locator('tr[data-name="logo.svg"] a[data-cy="file-link"]').click()

    const dialog = page.locator('dialog[data-cy="preview-dialog"]')
    await expect(dialog.locator('[data-cy="preview-empty"]')).toBeVisible()
    // Inline icon <svg>s are template-authored; what must not exist is any
    // element whose src could pull the SVG's bytes into a rendering context.
    await expect(dialog.locator('.preview-body :is(img, iframe, object, embed, video, audio)')).toHaveCount(0)
    await expect(dialog.locator('.preview-body [src]')).toHaveCount(0)
    expect(await page.title()).not.toBe('svg-xss')
  })

  test('a malformed ZIP shows the no-preview state and its download works', async ({ page }) => {
    const content = `zip-ish bytes ${Date.now()}`
    await uploadFile(page, 'bundle.zip', Buffer.from(content), 'application/zip')

    await page.locator('tr[data-name="bundle.zip"] a[data-cy="file-link"]').click()

    const dialog = page.locator('dialog[data-cy="preview-dialog"]')
    const empty = dialog.locator('[data-cy="preview-empty"]')
    await expect(empty).toBeVisible()
    await expect(empty).toContainText(/no preview/i)
    // Size and type stay visible so the user knows what they are holding.
    await expect(dialog.locator('[data-cy="preview-meta"]')).toContainText('application/zip')

    const [download] = await Promise.all([
      page.waitForEvent('download'),
      empty.locator('[data-cy="preview-empty-download"]').click(),
    ])
    expect(download.suggestedFilename()).toBe('bundle.zip')
    const downloadPath = await download.path()
    expect(fs.readFileSync(downloadPath!, 'utf-8')).toBe(content)
  })

  test('ZIP browsing downloads a selected member and disables unsafe paths', async ({ page }) => {
    const archive = Buffer.from(fs.readFileSync(path.join(fixtures, 'preview.zip.base64'), 'utf8').trim(), 'base64')
    await uploadFile(page, 'archive.zip', archive, 'application/zip')
    await page.locator('tr[data-name="archive.zip"] [data-cy="file-link"]').click()
    const table = page.locator('[data-cy="preview-archive"]')
    await expect(table.locator('tbody tr')).toHaveCount(2)
    const unsafe = table.locator('tr[data-name="../unsafe.txt"]')
    await expect(unsafe).toContainText('Unsafe entry path')
    await expect(unsafe.locator('[data-cy="preview-entry-download"]')).not.toBeVisible()
    const [download] = await Promise.all([
      page.waitForEvent('download'),
      table.locator('tr[data-name="nested/notes.txt"] [data-cy="preview-entry-download"]').click(),
    ])
    expect(download.suggestedFilename()).toBe('notes.txt')
    const downloaded = await download.path()
    if (!downloaded) throw new Error('Member download produced no file')
    expect(fs.readFileSync(downloaded, 'utf8')).toBe('Archive download roundtrip\n')
    expect(page.url()).toContain(`/p/${slug}`)
  })

  test('a text file over the preview ceiling is not fetched into the DOM', async ({ page }) => {
    // 2 MB + 1 byte: one over the text ceiling.
    const big = Buffer.alloc(2 * 1024 * 1024 + 1, 97)
    await uploadFile(page, 'huge.log', big)

    await page.locator('tr[data-name="huge.log"] a[data-cy="file-link"]').click()

    const dialog = page.locator('dialog[data-cy="preview-dialog"]')
    await expect(dialog.locator('[data-cy="preview-empty"]')).toBeVisible()
    await expect(dialog.locator('[data-cy="preview-empty"]')).toContainText(/over 2 MB are not previewed/)
    await expect(dialog.locator('[data-cy="preview-text"]')).toHaveCount(0)
  })

  test('the row download control saves the right bytes and the page stays', async ({ page }) => {
    const content = `row download roundtrip ${Date.now()}`
    await uploadFile(page, 'saved.txt', content)

    const [download] = await Promise.all([
      page.waitForEvent('download'),
      page.locator('tr[data-name="saved.txt"] [data-cy="btn-download"]').click(),
    ])

    expect(download.suggestedFilename()).toBe('saved.txt')
    const downloadPath = await download.path()
    expect(fs.readFileSync(downloadPath!, 'utf-8')).toBe(content)

    // Downloads must not navigate: the listing is still on screen.
    expect(page.url()).toContain(`/p/${slug}`)
    await expect(page.locator('tr[data-name="saved.txt"]')).toBeVisible()
  })

  test('arrow keys step through the folder\'s files', async ({ page }) => {
    await uploadFile(page, 'a.txt', 'file a')
    await uploadFile(page, 'b.txt', 'file b')

    await page.locator('tr[data-name="a.txt"] a[data-cy="file-link"]').click()

    const dialog = page.locator('dialog[data-cy="preview-dialog"]')
    await expect(dialog.locator('[data-cy="preview-name"]')).toHaveText('a.txt')

    await page.keyboard.press('ArrowRight')
    await expect(dialog.locator('[data-cy="preview-name"]')).toHaveText('b.txt')
    await expect(dialog.locator('[data-cy="preview-text"]')).toContainText('file b')

    await page.keyboard.press('ArrowLeft')
    await expect(dialog.locator('[data-cy="preview-name"]')).toHaveText('a.txt')
  })
})

function samplePDF() {
  const drawing = 'BT /F1 20 Tf 35 80 Td (FileMonk PDF preview) Tj ET'
  const objects = [
    '<< /Type /Catalog /Pages 2 0 R >>',
    '<< /Type /Pages /Kids [3 0 R] /Count 1 >>',
    '<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 150] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>',
    '<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>',
    `<< /Length ${drawing.length} >>\nstream\n${drawing}\nendstream`,
  ]
  let pdf = '%PDF-1.4\n'
  const offsets = objects.map((object, index) => {
    const offset = pdf.length
    pdf += `${index + 1} 0 obj\n${object}\nendobj\n`
    return offset
  })
  return Buffer.from(`${pdf}xref\n0 6\n0000000000 65535 f \n${offsets.map(offset => `${String(offset).padStart(10, '0')} 00000 n \n`).join('')}trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n${pdf.length}\n%%EOF\n`)
}
