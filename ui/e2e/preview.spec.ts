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

  test('a markdown file with markup previews as source, not as HTML', async ({ page }) => {
    // If this ever renders as HTML the <img onerror> would execute — the
    // assertion is that the markup stays literal text.
    const payload = '# heading\n<img src=x onerror="document.title=\'xss\'">\n'
    await uploadFile(page, 'evil.md', payload)

    await page.locator('tr[data-name="evil.md"] a[data-cy="file-link"]').click()

    const text = page.locator('dialog[data-cy="preview-dialog"] [data-cy="preview-text"]')
    await expect(text).toContainText('<img src=x onerror=')
    await expect(page.locator('dialog[data-cy="preview-dialog"] .preview-body img')).toHaveCount(0)
    expect(await page.title()).not.toBe('xss')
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

  test('an unsupported type shows the no-preview state and its download works', async ({ page }) => {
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

  test('a text file over the preview ceiling is not fetched into the DOM', async ({ page }) => {
    // 2 MB + 1 byte: one over the text ceiling.
    const big = Buffer.alloc(2 * 1024 * 1024 + 1, 97)
    await uploadFile(page, 'huge.log', big)

    await page.locator('tr[data-name="huge.log"] a[data-cy="file-link"]').click()

    const dialog = page.locator('dialog[data-cy="preview-dialog"]')
    await expect(dialog.locator('[data-cy="preview-empty"]')).toBeVisible()
    await expect(dialog.locator('[data-cy="preview-empty"]')).toContainText(/too large/i)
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
