import { test, expect } from '@playwright/test'
import { login, createProject, deleteProject, uploadFile, signIn, OUTSIDER } from './helpers'

// A grantee is by definition not a project member, so /p/{slug} refuses them.
// These tests prove the person a folder was shared with can actually open it.
test.describe('Shared-with-me access', () => {
  let slug: string

  test.afterEach(async ({ page }) => {
    if (slug) await deleteProject(page, slug)
  })

  test('a grantee opens a shared folder and downloads from it', async ({ page, browser }) => {
    await login(page)
    slug = await createProject(page, 'E2E Shared Access')

    await page.goto(`/p/${slug}`)
    await page.click('[data-cy="btn-new-folder"]')
    await page.fill('[data-cy="folder-name"]', 'Handover')
    await page.click('[data-cy="btn-create-folder"]')
    await expect(page.locator('tr[data-name="Handover"]')).toBeVisible({ timeout: 15_000 })

    await page.locator('tr[data-name="Handover"] a[data-cy="folder-link"]').click()
    await uploadFile(page, 'brief.txt', 'the shared brief')

    await page.goto(`/p/${slug}`)
    await page.locator('tr[data-name="Handover"] .row-actions > ot-dropdown > button').click()
    await page.locator('tr[data-name="Handover"] [data-cy="btn-share"]').click()

    await page.fill('[data-cy="grant-search"]', OUTSIDER.name.split(' ')[0])
    // Select the person by label — option order mixes people and groups,
    // so an index would silently grant to the wrong subject.
    const option = page.locator(`[data-cy="grant-subject"] option:has-text("${OUTSIDER.email}")`)
    await expect(option).toHaveCount(1, { timeout: 15_000 })
    await page.selectOption('[data-cy="grant-subject"]', { label: `${OUTSIDER.name} (${OUTSIDER.email})` })
    await page.click('[data-cy="btn-add-grant"]')
    await expect(page.locator('.share-list li')).toHaveCount(1, { timeout: 15_000 })

    // Now act as the outsider, in a clean context.
    const ctx = await browser.newContext()
    const guest = await ctx.newPage()
    await signIn(guest, OUTSIDER.email, OUTSIDER.password)

    await guest.goto('/shared')
    await expect(guest.locator('tr[data-name="Handover"]')).toBeVisible({ timeout: 15_000 })

    // The regression: this used to land on the 403 page.
    await guest.locator('tr[data-name="Handover"] a').first().click()
    await expect(guest.getByRole('heading', { name: 'Handover' })).toBeVisible({ timeout: 15_000 })
    await expect(guest.locator('tr[data-name="brief.txt"]')).toBeVisible()

    const href = await guest.locator('tr[data-name="brief.txt"] a[data-cy="file-link"]').getAttribute('href')
    const resp = await guest.request.get(href!)
    expect(resp.ok()).toBeTruthy()
    expect(await resp.text()).toBe('the shared brief')

    // The project itself stays closed: a grant is not membership.
    await guest.goto(`/p/${slug}`)
    await expect(guest.getByRole('heading', { name: /not found|not allowed/i })).toBeVisible()

    await ctx.close()
  })

  test('an uploader can append but cannot replace, rename or delete', async ({ page, browser }) => {
    await login(page)
    slug = await createProject(page, 'E2E Shared Uploader')

    await page.goto(`/p/${slug}`)
    await page.click('[data-cy="btn-new-folder"]')
    await page.fill('[data-cy="folder-name"]', 'IB Trade Drop')
    await page.click('[data-cy="btn-create-folder"]')
    await expect(page.locator('tr[data-name="IB Trade Drop"]')).toBeVisible({ timeout: 15_000 })

    await page.locator('tr[data-name="IB Trade Drop"] .row-actions > ot-dropdown > button').click()
    await page.locator('tr[data-name="IB Trade Drop"] [data-cy="btn-share"]').click()
    await page.fill('[data-cy="grant-search"]', OUTSIDER.email)
    const option = page.locator(`[data-cy="grant-subject"] option:has-text("${OUTSIDER.email}")`)
    await expect(option).toHaveCount(1, { timeout: 15_000 })
    await page.selectOption('[data-cy="grant-subject"]', { label: `${OUTSIDER.name} (${OUTSIDER.email})` })
    await page.selectOption('[data-cy="grant-role"]', { label: 'Uploader' })
    await page.click('[data-cy="btn-add-grant"]')
    await expect(page.locator('.share-list li .badge')).toContainText(/uploader/i)

    const ctx = await browser.newContext({ extraHTTPHeaders: { Origin: new URL(page.url()).origin } })
    const uploader = await ctx.newPage()
    await signIn(uploader, OUTSIDER.email, OUTSIDER.password)
    await uploader.goto('/shared')
    await uploader.locator('tr[data-name="IB Trade Drop"] a').first().click()

    await expect(uploader.getByRole('heading', { name: 'IB Trade Drop' })).toBeVisible()
    await expect(uploader.getByRole('button', { name: 'Upload', exact: true })).toBeVisible()
    await expect(uploader.locator('[data-cy="btn-new-folder"]')).toBeVisible()

    await uploadFile(uploader, 'append-only.txt', 'original bytes')
    const row = uploader.locator('tr[data-name="append-only.txt"]')
    await expect(row).toHaveCount(1)
    // Uploaders get a download control, but no action menu that could expose
    // rename or delete.
    await expect(row.locator('ot-dropdown')).toHaveCount(0)

    const href = await row.locator('[data-cy="file-link"]').getAttribute('href')
    const fileID = href!.split('/').at(-2)
    const rename = await uploader.request.patch(`/api/v1/shared/files/${fileID}`, {
      data: { name: 'tampered.txt' },
    })
    expect(rename.status()).toBe(403)
    const remove = await uploader.request.delete(`/api/v1/shared/files/${fileID}`)
    expect(remove.status()).toBe(403)

    // The same name is a conflict, not an overwrite of the first upload.
    await uploader.setInputFiles('input[type="file"]', {
      name: 'append-only.txt',
      mimeType: 'text/plain',
      buffer: Buffer.from('replacement bytes'),
    })
    await expect(uploader.getByRole('heading', { name: 'Already exists' })).toBeVisible({ timeout: 15_000 })
    await expect(uploader.locator('tr[data-name="append-only.txt"]')).toHaveCount(1)

    await uploader.goto(`/p/${slug}`)
    await expect(uploader.getByRole('heading', { name: /not found|not allowed/i })).toBeVisible()
    await ctx.close()

    // The custodian still has the lifecycle controls the uploader lacks.
    await page.goto(`/p/${slug}`)
    await page.locator('tr[data-name="IB Trade Drop"] a[data-cy="folder-link"]').click()
    await page.locator('tr[data-name="append-only.txt"] .row-actions > ot-dropdown > button').click()
    await expect(page.getByRole('menuitem', { name: 'Rename' })).toBeVisible()
    await expect(page.getByRole('menuitem', { name: 'Delete' })).toBeVisible()
  })

  // The bug this covers: an editor grantee saw only "Open" on every subfolder,
  // so they could delete any file in the share but could not rename a folder
  // they had just created themselves.
  test('an editor renames and deletes subfolders but not the share itself', async ({ page, browser }) => {
    await login(page)
    slug = await createProject(page, 'E2E Shared Editor Folders')

    await page.goto(`/p/${slug}`)
    await page.click('[data-cy="btn-new-folder"]')
    await page.fill('[data-cy="folder-name"]', 'Secure Share')
    await page.click('[data-cy="btn-create-folder"]')
    await expect(page.locator('tr[data-name="Secure Share"]')).toBeVisible({ timeout: 15_000 })

    await page.locator('tr[data-name="Secure Share"] .row-actions > ot-dropdown > button').click()
    await page.locator('tr[data-name="Secure Share"] [data-cy="btn-share"]').click()
    await page.fill('[data-cy="grant-search"]', OUTSIDER.email)
    const option = page.locator(`[data-cy="grant-subject"] option:has-text("${OUTSIDER.email}")`)
    await expect(option).toHaveCount(1, { timeout: 15_000 })
    await page.selectOption('[data-cy="grant-subject"]', { label: `${OUTSIDER.name} (${OUTSIDER.email})` })
    await page.selectOption('[data-cy="grant-role"]', { label: 'Editor' })
    await page.click('[data-cy="btn-add-grant"]')
    await expect(page.locator('.share-list li .badge')).toContainText(/editor/i)

    const ctx = await browser.newContext({ extraHTTPHeaders: { Origin: new URL(page.url()).origin } })
    const editor = await ctx.newPage()
    await signIn(editor, OUTSIDER.email, OUTSIDER.password)
    await editor.goto('/shared')
    await editor.locator('tr[data-name="Secure Share"] a').first().click()
    await expect(editor.getByRole('heading', { name: 'Secure Share' })).toBeVisible()

    // Create a subfolder, then rename it — the pair the old build broke.
    await editor.click('[data-cy="btn-new-folder"]')
    await editor.fill('[data-cy="folder-name"]', 'test1')
    await editor.click('[data-cy="btn-create-folder"]')
    await expect(editor.locator('tr[data-name="test1"]')).toBeVisible({ timeout: 15_000 })

    await editor.locator('tr[data-name="test1"] .row-actions > ot-dropdown > button').click()
    await editor.locator('tr[data-name="test1"] [data-cy="btn-rename-folder"]').click()
    await editor.fill('[data-cy="rename-name"]', 'test1-renamed')
    await editor.getByRole('button', { name: 'Rename', exact: true }).click()
    await expect(editor.locator('tr[data-name="test1-renamed"]')).toBeVisible({ timeout: 15_000 })

    await editor.locator('tr[data-name="test1-renamed"] .row-actions > ot-dropdown > button').click()
    await editor.locator('tr[data-name="test1-renamed"] [data-cy="btn-delete-folder"]').click()
    await editor.getByRole('button', { name: 'Delete', exact: true }).click()
    await expect(editor.locator('tr[data-name="test1-renamed"]')).toHaveCount(0, { timeout: 15_000 })

    // The granted folder itself is not theirs to remove. The UI never offers
    // it — it is the page, not a row — so drive the API directly.
    const folderID = editor.url().split('/').at(-1)
    const removeRoot = await editor.request.delete(`/api/v1/shared/folders/${folderID}`)
    expect(removeRoot.status()).toBe(403)

    // Renaming the share is allowed: a grant binds to the folder id.
    const renameRoot = await editor.request.patch(`/api/v1/shared/folders/${folderID}`, {
      data: { name: 'Secure Share Renamed' },
    })
    expect(renameRoot.status()).toBe(200)

    await ctx.close()

    // The owner still sees the folder, under its new name.
    await page.goto(`/p/${slug}`)
    await expect(page.locator('tr[data-name="Secure Share Renamed"]')).toBeVisible({ timeout: 15_000 })
  })
})
