import { test, expect } from '@playwright/test'
import { login, createProject, deleteProject, uploadFile } from './helpers'

test.describe('File operations', () => {
  let slug: string

  test.beforeEach(async ({ page }) => {
    await login(page)
    slug = await createProject(page, 'E2E Files')
    await page.goto(`/p/${slug}`)
  })

  test.afterEach(async ({ page }) => {
    await deleteProject(page, slug)
  })

  test('an empty project shows the empty state', async ({ page }) => {
    await expect(page.getByRole('heading', { name: /this folder is empty/i })).toBeVisible()
  })

  test('a search with no results offers clear search instead of upload', async ({ page }) => {
    await uploadFile(page, 'existing.txt', 'a file to find again')
    await page.goto(`/p/${slug}?q=nothing-matches`)

    await expect(page.getByRole('heading', { name: 'No matches' })).toBeVisible()
    await expect(page.getByRole('link', { name: 'existing.txt' })).toBeHidden()
    await expect(page.getByRole('heading', { name: /this folder is empty/i })).toBeHidden()
    await expect(page.getByRole('button', { name: /^upload( files)?$/i })).toBeHidden()

    await page.getByRole('link', { name: /clear search/i }).click()
    await expect(page.getByRole('link', { name: 'existing.txt' })).toBeVisible()
  })

  test('uploads a file and serves back the same bytes', async ({ page }) => {
    const content = `hello from the e2e suite\n${'x'.repeat(5000)}`
    await uploadFile(page, 'roundtrip.txt', content)

    await expect(page.locator('tr[data-name="roundtrip.txt"]')).toBeVisible()

    // Follow the row's own download link rather than a constructed URL, so a
    // broken href fails the test too.
    const href = await page.locator('tr[data-name="roundtrip.txt"] a[data-cy="file-link"]').getAttribute('href')
    const resp = await page.request.get(href!)

    expect(resp.ok()).toBeTruthy()
    expect(await resp.text()).toBe(content)
  })

  test('reports the uploaded size', async ({ page }) => {
    await uploadFile(page, 'sized.bin', Buffer.alloc(2048, 7), 'application/octet-stream')

    const row = page.locator('tr[data-name="sized.bin"]')
    await expect(row).toContainText('2 KB')
  })

  test('uploads several files in one go', async ({ page }) => {
    await page.setInputFiles('input[type="file"]', [
      { name: 'one.txt', mimeType: 'text/plain', buffer: Buffer.from('one') },
      { name: 'two.txt', mimeType: 'text/plain', buffer: Buffer.from('two') },
      { name: 'three.txt', mimeType: 'text/plain', buffer: Buffer.from('three') },
    ])

    for (const name of ['one.txt', 'two.txt', 'three.txt']) {
      await expect(page.locator(`tr[data-name="${name}"]`)).toBeVisible({ timeout: 30_000 })
    }
  })

  test('accepts a file dropped anywhere in the viewport', async ({ page }) => {
    await page.evaluate(() => {
      const transfer = new DataTransfer()
      transfer.items.add(new File(['dragged'], 'full-screen-drop.txt', { type: 'text/plain' }))
      document.body.dispatchEvent(new DragEvent('dragenter', {
        bubbles: true,
        dataTransfer: transfer,
      }))
    })

    const overlay = page.locator('.dropzone-overlay')
    await expect(overlay).toBeVisible()
    await expect.poll(() => overlay.evaluate((el) => {
      const bounds = el.getBoundingClientRect()
      return [bounds.left, bounds.top, bounds.right - innerWidth, bounds.bottom - innerHeight]
    })).toEqual([0, 0, 0, 0])

    await page.evaluate(() => {
      const transfer = new DataTransfer()
      transfer.items.add(new File(['dragged'], 'full-screen-drop.txt', { type: 'text/plain' }))
      document.body.dispatchEvent(new DragEvent('drop', {
        bubbles: true,
        dataTransfer: transfer,
      }))
    })

    await expect(page.locator('tr[data-name="full-screen-drop.txt"]')).toBeVisible({ timeout: 30_000 })
  })

  test('creates a folder and navigates into it', async ({ page }) => {
    await page.click('[data-cy="btn-new-folder"]')
    await page.fill('[data-cy="folder-name"]', 'Reports')
    await page.click('[data-cy="btn-create-folder"]')

    const row = page.locator('tr[data-name="Reports"]')
    await expect(row).toBeVisible({ timeout: 15_000 })

    await row.locator('a[data-cy="folder-link"]').click()
    await expect(page).toHaveURL(/\/folders\//)
    await expect(page.locator('nav[aria-label="Breadcrumb"] [aria-current]')).toHaveText('Reports')
  })

  test('uploads into a subfolder, not the root', async ({ page }) => {
    await page.click('[data-cy="btn-new-folder"]')
    await page.fill('[data-cy="folder-name"]', 'Nested')
    await page.click('[data-cy="btn-create-folder"]')
    await page.locator('tr[data-name="Nested"] a[data-cy="folder-link"]').click()
    await expect(page).toHaveURL(/\/folders\//)

    await uploadFile(page, 'inside.txt', 'nested content')

    // The root must not have picked it up.
    await page.goto(`/p/${slug}`)
    await expect(page.locator('tr[data-name="inside.txt"]')).toHaveCount(0)
    await expect(page.locator('tr[data-name="Nested"]')).toBeVisible()
  })

  test('renames a file', async ({ page }) => {
    await uploadFile(page, 'before.txt', 'rename me')

    await page.locator('tr[data-name="before.txt"] .row-actions > ot-dropdown > button').click()
    await page.getByRole('menuitem', { name: /rename/i }).click()
    await page.fill('[data-cy="rename-name"]', 'after.txt')
    await page.getByRole('button', { name: /^rename$/i }).click()

    await expect(page.locator('tr[data-name="after.txt"]')).toBeVisible({ timeout: 15_000 })
    await expect(page.locator('tr[data-name="before.txt"]')).toHaveCount(0)
  })

  test('deletes a file and stops serving it', async ({ page }) => {
    await uploadFile(page, 'doomed.txt', 'delete me')
    const href = await page.locator('tr[data-name="doomed.txt"] a[data-cy="file-link"]').getAttribute('href')

    await page.locator('tr[data-name="doomed.txt"] .row-actions > ot-dropdown > button').click()
    await page.locator('tr[data-name="doomed.txt"] [data-cy="btn-delete"]').click()
    await page.locator('dialog[open] [data-confirm-ok]').click()

    await expect(page.locator('tr[data-name="doomed.txt"]')).toHaveCount(0, { timeout: 15_000 })

    // Gone from storage too, not just from the listing.
    const resp = await page.request.get(href!)
    expect(resp.status()).toBe(404)
  })

  test('deletes several files at once', async ({ page }) => {
    await page.setInputFiles('input[type="file"]', [
      { name: 'bulk-a.txt', mimeType: 'text/plain', buffer: Buffer.from('a') },
      { name: 'bulk-b.txt', mimeType: 'text/plain', buffer: Buffer.from('b') },
    ])
    await expect(page.locator('tr[data-name="bulk-b.txt"]')).toBeVisible({ timeout: 30_000 })

    await page.locator('tr[data-name="bulk-a.txt"] input[name="id"]').check()
    await page.locator('tr[data-name="bulk-b.txt"] input[name="id"]').check()
    await expect(page.locator('[data-cy="selection-toolbar"]')).toContainText('2 selected')
    await expect(page.locator('[data-cy="list-toolbar"]')).toBeHidden()

    await page.click('[data-cy="btn-bulk-delete"]')
    await page.locator('dialog[open] [data-confirm-ok]').click()

    await expect(page.locator('tr[data-name="bulk-a.txt"]')).toHaveCount(0, { timeout: 20_000 })
    await expect(page.locator('tr[data-name="bulk-b.txt"]')).toHaveCount(0)
  })

  test('restores and purges selected trash entries', async ({ page }) => {
    await page.setInputFiles('input[type="file"]', [
      { name: 'restore-a.txt', mimeType: 'text/plain', buffer: Buffer.from('a') },
      { name: 'restore-b.txt', mimeType: 'text/plain', buffer: Buffer.from('b') },
    ])
    await expect(page.locator('tr[data-name="restore-b.txt"]')).toBeVisible({ timeout: 30_000 })

    for (const name of ['restore-a.txt', 'restore-b.txt']) {
      await page.locator(`tr[data-name="${name}"] .row-actions > ot-dropdown > button`).click()
      await page.locator(`tr[data-name="${name}"] [data-cy="btn-delete"]`).click()
      await page.locator('dialog[open] [data-confirm-ok]').click()
      await expect(page.locator(`tr[data-name="${name}"]`)).toHaveCount(0, { timeout: 15_000 })
    }

    await page.goto(`/p/${slug}/trash`)
    await expect(page.locator('tr[data-name="restore-a.txt"]')).toBeVisible()
    await page.locator('tr[data-name="restore-a.txt"] input[name="id"]').check()
    await page.locator('tr[data-name="restore-b.txt"] input[name="id"]').check()
    await page.click('[data-cy="btn-restore-selected"]')
    await expect(page.locator('tr[data-name="restore-a.txt"]')).toHaveCount(0, { timeout: 15_000 })
    await expect(page.locator('tr[data-name="restore-b.txt"]')).toHaveCount(0)

    await page.goto(`/p/${slug}`)
    await expect(page.locator('tr[data-name="restore-a.txt"]')).toBeVisible()
    await expect(page.locator('tr[data-name="restore-b.txt"]')).toBeVisible()

    await page.locator('tr[data-name="restore-a.txt"] .row-actions > ot-dropdown > button').click()
    await page.locator('tr[data-name="restore-a.txt"] [data-cy="btn-delete"]:visible').click()
    await page.locator('dialog[open] [data-confirm-ok]').click()
    await expect(page.locator('tr[data-name="restore-a.txt"]')).toHaveCount(0, { timeout: 15_000 })
    await page.goto(`/p/${slug}/trash`)
    await page.locator('tr[data-name="restore-a.txt"] input[name="id"]').check()
    await page.click('[data-cy="btn-empty-trash"]')
    await page.locator('dialog[open] [data-confirm-ok]').click()
    await expect(page.locator('tr[data-name="restore-a.txt"]')).toHaveCount(0, { timeout: 15_000 })
  })

  test('purging a trashed folder also counts a file trashed earlier from it', async ({ page }) => {
    const api = `/api/v1/projects/${slug}`
    const folder = await page.request.post(`${api}/folders`, { data: { name: 'reports' } })
    expect(folder.status()).toBe(201)
    const { id } = (await folder.json()).data
    await page.goto(`/p/${slug}/folders/${id}`)
    await uploadFile(page, 'q3.txt', 'quarterly')
    const file = await page.locator('tr[data-name="q3.txt"] [data-cy="file-link"]').getAttribute('data-id')
    expect((await page.request.delete(`${api}/files/${file}`)).status()).toBe(204)
    expect((await page.request.delete(`${api}/folders/${id}`)).status()).toBe(204)

    await page.goto(`/p/${slug}/trash`)
    await expect(page.locator('tr[data-cy="trash-row"]')).toHaveCount(2)
    await page.getByRole('checkbox', { name: 'Select all trash items' }).check()
    await page.click('[data-cy="btn-empty-trash"]')
    await page.locator('dialog[open] [data-confirm-ok]').click()
    await expect(page.getByRole('heading', { name: 'The trash is empty' })).toBeVisible({ timeout: 15_000 })
    await expect(page.getByText('2 items deleted for good')).toBeVisible()
  })

  test('emptying the trash includes items past the listed 500', async ({ page }) => {
    test.setTimeout(120_000)
    const api = `/api/v1/projects/${slug}/folders`
    for (let made = 0; made < 501; made += 10) {
      await Promise.all(Array.from({ length: Math.min(10, 501 - made) }, async (_, i) => {
        const folder = await page.request.post(api, { data: { name: `old-${made + i}` } })
        expect(folder.status()).toBe(201)
        expect((await page.request.delete(`${api}/${(await folder.json()).data.id}`)).status()).toBe(204)
      }))
    }

    await page.goto(`/p/${slug}/trash`)
    await expect(page.locator('tr[data-cy="trash-row"]')).toHaveCount(500)
    await expect(page.getByText('501 items')).toBeVisible()
    await page.locator('[data-cy="next"]').click()
    await expect(page.locator('tr[data-cy="trash-row"]')).toHaveCount(1)
    await page.locator('[data-cy="previous"]').click()
    await expect(page.locator('tr[data-cy="trash-row"]')).toHaveCount(500)
    await page.getByRole('checkbox', { name: 'Select all trash items' }).check()
    await page.click('[data-cy="btn-empty-trash"]')
    await expect(page.locator('dialog[open]')).toContainText('older items that are not listed here')
    await page.locator('dialog[open] [data-confirm-ok]').click()
    await expect(page.getByText(/items? deleted for good/)).toBeVisible({ timeout: 60_000 })
    await expect(page.getByRole('heading', { name: 'The trash is empty' })).toBeVisible()
  })

  test('shows distinct icons for images and code files', async ({ page }) => {
    await uploadFile(page, 'photo.png', Buffer.alloc(64), 'image/png')
    await uploadFile(page, 'script.js', 'console.log(1)', 'text/javascript')

    await expect(page.getByRole('row', { name: /photo\.png/ }).locator('.entry-icon use'))
      .toHaveAttribute('href', /#icon-image$/)
    await expect(page.getByRole('row', { name: /script\.js/ }).locator('.entry-icon use'))
      .toHaveAttribute('href', /#icon-file-code$/)
  })
})

test.describe('Expiry', () => {
  let slug: string

  test.beforeEach(async ({ page }) => {
    await login(page)
    slug = await createProject(page, 'E2E Expiry')
    await page.goto(`/p/${slug}`)
  })

  test.afterEach(async ({ page }) => {
    await deleteProject(page, slug)
  })

  test('sets and clears a file expiry', async ({ page }) => {
    await uploadFile(page, 'perishable.txt', 'gone soon')

    await page.locator('tr[data-name="perishable.txt"] .row-actions > ot-dropdown > button').click()
    await page.click('tr[data-name="perishable.txt"] [data-cy="btn-expiry"]')
    await expect(page.locator('dialog[open]')).toContainText('moves to the trash')
    await page.selectOption('[data-cy="expiry-days"]', '7')
    await page.click('[data-cy="btn-save-expiry"]')

    const row = page.locator('tr[data-name="perishable.txt"]')
    await expect(row).toContainText('Expires', { timeout: 15_000 })

    // Reopening and saving without changing the selection preserves the file's
    // absolute expiry instead of treating the missing folder TTL as a clear.
    await row.locator('.row-actions > ot-dropdown > button').click()
    await page.click('tr[data-name="perishable.txt"] [data-cy="btn-expiry"]')
    await expect(page.locator('[data-cy="expiry-days"]')).toHaveValue('current')
    await expect(page.locator('dialog[open]')).toContainText('Keep current expiry (')
    await page.click('[data-cy="btn-save-expiry"]')
    await expect(row).toContainText('Expires', { timeout: 15_000 })

    // Clearing it removes the notice, not just the label.
    await row.locator('.row-actions > ot-dropdown > button').click()
    await page.click('tr[data-name="perishable.txt"] [data-cy="btn-expiry"]')
    await page.selectOption('[data-cy="expiry-days"]', '')
    await page.click('[data-cy="btn-save-expiry"]')
    await expect(page.locator('tr[data-name="perishable.txt"]')).not.toContainText('Expires', { timeout: 15_000 })
  })

  test('a folder lifetime applies to files uploaded into it', async ({ page }) => {
    await page.click('[data-cy="btn-new-folder"]')
    await page.fill('[data-cy="folder-name"]', 'Temp')
    await page.click('[data-cy="btn-create-folder"]')
    await expect(page.locator('tr[data-name="Temp"]')).toBeVisible({ timeout: 15_000 })

    await page.locator('tr[data-name="Temp"] .row-actions > ot-dropdown > button').click()
    await page.click('tr[data-name="Temp"] [data-cy="btn-expiry"]')
    await page.selectOption('[data-cy="expiry-days"]', '30')
    await page.click('[data-cy="btn-save-expiry"]')
    await expect(page.locator('tr[data-name="Temp"]')).toContainText('lifetime', { timeout: 15_000 })

    // A file uploaded inside inherits it.
    await page.locator('tr[data-name="Temp"] a[data-cy="folder-link"]').click()
    await uploadFile(page, 'inherited.txt', 'inherits the folder lifetime')
    await expect(page.locator('tr[data-name="inherited.txt"]')).toContainText('Expires', { timeout: 15_000 })
  })
})

// Renaming through the real API, not the repository. A repository-level test
// can be fed a correctly-computed path by hand and pass while the handler
// never computes one — which is exactly what happened.
test.describe('Folder rename through the API', () => {
  let slug: string

  test.beforeEach(async ({ page }) => {
    await login(page)
    slug = await createProject(page, 'E2E Rename')
    await page.goto(`/p/${slug}`)
  })

  test.afterEach(async ({ page }) => {
    await deleteProject(page, slug)
  })

  test('renaming a folder moves everything beneath it', async ({ page }) => {
    await page.click('[data-cy="btn-new-folder"]')
    await page.fill('[data-cy="folder-name"]', 'before')
    await page.click('[data-cy="btn-create-folder"]')
    await expect(page.locator('tr[data-name="before"]')).toBeVisible({ timeout: 15_000 })

    // A file one level down, so the descendant rewrite has something to move.
    await page.locator('tr[data-name="before"] a[data-cy="folder-link"]').click()
    await uploadFile(page, 'inside.txt', 'moves with its folder')
    const folderURL = page.url()

    await page.goto(`/p/${slug}`)
    await page.locator('tr[data-name="before"] .row-actions > ot-dropdown > button').click()
    await page.getByRole('menuitem', { name: /rename/i }).click()
    await page.fill('[data-cy="rename-name"]', 'after')
    await page.getByRole('button', { name: /^rename$/i }).click()
    await expect(page.locator('tr[data-name="after"]')).toBeVisible({ timeout: 15_000 })

    // The folder still opens, and still holds its file.
    await page.goto(folderURL)
    await expect(page.getByRole('heading', { name: 'after' })).toBeVisible()
    await expect(page.locator('tr[data-name="inside.txt"]')).toBeVisible()

    // The rename must be reusable: creating "before" again has to work, which
    // it cannot if the old row still occupies that path.
    await page.goto(`/p/${slug}`)
    await page.click('[data-cy="btn-new-folder"]')
    await page.fill('[data-cy="folder-name"]', 'before')
    await page.click('[data-cy="btn-create-folder"]')
    await expect(page.locator('tr[data-name="before"]')).toBeVisible({ timeout: 15_000 })
    await expect(page.locator('tr[data-name="after"]')).toBeVisible()
  })
})
