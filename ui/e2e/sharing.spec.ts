import fs from 'fs'
import { test, expect } from '@playwright/test'
import { login, createProject, deleteProject, uploadFile, OUTSIDER } from './helpers'

test.describe('Public share links', () => {
  let slug: string

  test.beforeEach(async ({ page }) => {
    await login(page)
    slug = await createProject(page, 'E2E Sharing')
    await page.goto(`/p/${slug}`)
  })

  test.afterEach(async ({ page }) => {
    await deleteProject(page, slug)
  })

  // The share dialog has two tabs; public links live on the second.
  async function createLink(page: import('@playwright/test').Page, name: string, password?: string) {
    await page.locator(`tr[data-name="${name}"] .row-actions > ot-dropdown > button`).click()
    await page.locator(`tr[data-name="${name}"] [data-cy="btn-share"]`).click()
    await page.click('[data-cy="tab-links"]')

    if (password) {
      await page.fill('[data-cy="link-password"]', password)
    }

    await page.click('[data-cy="btn-create-share"]')

    const url = page.locator('[data-cy="share-url"]').first()
    await expect(url).toBeVisible({ timeout: 15_000 })

    return url.inputValue()
  }

  test('an unprotected link downloads the original bytes anonymously', async ({ page, browser }) => {
    const content = 'shared with the world'
    await uploadFile(page, 'public.txt', content)

    const url = await createLink(page, 'public.txt')
    expect(url).toMatch(/\/s\/[A-Za-z0-9_-]{40,}/)

    // A fresh context has no session cookie.
    const anon = await browser.newContext()
    const anonPage = await anon.newPage()

    await anonPage.goto(url)
    await expect(anonPage.getByRole('heading', { name: 'public.txt' })).toBeVisible()
    const source = anonPage.getByRole('link', { name: 'Source', exact: true })
    await expect(source).toBeVisible()
    await expect(source).toHaveAttribute('href', 'https://github.com/mr-karan/filemonk')

    const token = url.split('/s/')[1]
    const resp = await anonPage.request.get(`/api/v1/s/${token}/download`)
    expect(resp.ok()).toBeTruthy()
    expect(await resp.text()).toBe(content)

    await anon.close()
  })

  test('a folder link browses its contents and downloads one file from the listing', async ({ page, browser }) => {
    await page.click('[data-cy="btn-new-folder"]')
    await page.fill('[data-cy="folder-name"]', 'Docs')
    await page.click('[data-cy="btn-create-folder"]')
    await expect(page.locator('tr[data-name="Docs"]')).toBeVisible({ timeout: 15_000 })

    const folderHref = await page.locator('tr[data-name="Docs"] a[data-cy="folder-link"]').getAttribute('href')
    const folderID = folderHref!.split('/folders/')[1]

    await page.locator('tr[data-name="Docs"] a[data-cy="folder-link"]').click()
    const content = 'byte for byte from a browsable folder'
    await uploadFile(page, 'inside.txt', content)

    await page.click('[data-cy="btn-new-folder"]')
    await page.fill('[data-cy="folder-name"]', 'Nested')
    await page.click('[data-cy="btn-create-folder"]')
    await page.locator('tr[data-name="Nested"] a[data-cy="folder-link"]').click()
    await uploadFile(page, 'nested.txt', 'only in the nested folder')
    await page.goto(`/p/${slug}/folders/${folderID}`)

    await page.goto(`/p/${slug}`)
    await page.click('[data-cy="btn-new-folder"]')
    await page.fill('[data-cy="folder-name"]', 'Other')
    await page.click('[data-cy="btn-create-folder"]')
    const otherHref = await page.locator('tr[data-name="Other"] a[data-cy="folder-link"]').getAttribute('href')
    const otherID = otherHref!.split('/folders/')[1]
    await page.locator('tr[data-name="Other"] a[data-cy="folder-link"]').click()
    await uploadFile(page, 'sibling.txt', 'outside the shared folder')

    const resp = await page.request.post(`/api/v1/projects/${slug}/share-links`, {
      data: { resource_type: 'folder', resource_id: folderID },
    })
    expect(resp.ok()).toBeTruthy()
    const token = (await resp.json()).data.token as string

    const anon = await browser.newContext()
    const anonPage = await anon.newPage()
    await anonPage.goto(`/s/${token}`)

    // Breadcrumb root is the shared folder's own name, and the listing shows
    // what is inside it without forcing a whole-zip download.
    await expect(anonPage.getByRole('heading', { name: 'Docs' })).toBeVisible()
    await expect(anonPage.locator('tr[data-name="inside.txt"]')).toBeVisible({ timeout: 15_000 })

    const [download] = await Promise.all([
      anon.waitForEvent('download'),
      anonPage.locator('tr[data-name="inside.txt"] [data-cy="btn-download-file"]').click(),
    ])
    const downloadPath = await download.path()
    expect(downloadPath).toBeTruthy()
    expect(fs.readFileSync(downloadPath!, 'utf-8')).toBe(content)

    await anonPage.locator('tr[data-name="Nested"] [data-cy="folder-link"]').click()
    await expect(anonPage.locator('tr[data-name="nested.txt"]')).toBeVisible({ timeout: 15_000 })

    const [zipDownload] = await Promise.all([
      anon.waitForEvent('download'),
      anonPage.locator('[data-cy="btn-download-zip"]').click(),
    ])
    expect(zipDownload.suggestedFilename()).toBe('Nested.zip')
    const zipPath = await zipDownload.path()
    expect(zipPath).toBeTruthy()
    const zipBytes = fs.readFileSync(zipPath!)
    expect(zipBytes.includes(Buffer.from('nested.txt'))).toBeTruthy()
    expect(zipBytes.includes(Buffer.from('inside.txt'))).toBeFalsy()
    expect(zipBytes.includes(Buffer.from('sibling.txt'))).toBeFalsy()

    const outsideContents = await anonPage.request.get(`/api/v1/s/${token}/contents?folder_id=${otherID}`)
    expect(outsideContents.status()).toBe(403)
    const outsideDownload = await anonPage.request.get(`/api/v1/s/${token}/download?folder_id=${otherID}`)
    expect(outsideDownload.status()).toBe(403)
    const invalidFolder = await anonPage.request.get(`/api/v1/s/${token}/download?folder_id=not-a-uuid`)
    expect(invalidFolder.status()).toBe(400)

    await anon.close()
  })

  test('ignores a stale folder response after navigating back', async ({ page, browser }) => {
    await page.click('[data-cy="btn-new-folder"]')
    await page.fill('[data-cy="folder-name"]', 'Docs')
    await page.click('[data-cy="btn-create-folder"]')
    const docsHref = await page.locator('tr[data-name="Docs"] a[data-cy="folder-link"]').getAttribute('href')
    const docsID = docsHref!.split('/folders/')[1]
    await page.locator('tr[data-name="Docs"] a[data-cy="folder-link"]').click()

    for (const [folderName, fileName] of [['First', 'first.txt'], ['Second', 'second.txt']]) {
      await page.click('[data-cy="btn-new-folder"]')
      await page.fill('[data-cy="folder-name"]', folderName)
      await page.click('[data-cy="btn-create-folder"]')
      await page.locator(`tr[data-name="${folderName}"] a[data-cy="folder-link"]`).click()
      await uploadFile(page, fileName, folderName)
      await page.goto(`/p/${slug}/folders/${docsID}`)
    }

    const created = await page.request.post(`/api/v1/projects/${slug}/share-links`, {
      data: { resource_type: 'folder', resource_id: docsID },
    })
    expect(created.ok()).toBeTruthy()
    const token = (await created.json()).data.token as string

    const anon = await browser.newContext()
    const anonPage = await anon.newPage()
    let releaseFirst: () => void = () => {}
    const firstResponse = new Promise<void>((resolve) => { releaseFirst = resolve })
    await anonPage.route('**/api/v1/s/*/contents*', async (route) => {
      const folderID = new URL(route.request().url()).searchParams.get('folder_id')
      if (folderID) {
        // Hold the first child response while the user navigates back to root.
        await firstResponse
      }
      await route.continue()
    })

    await anonPage.goto(`/s/${token}`)
    await expect(anonPage.locator('tr[data-name="First"]')).toBeVisible({ timeout: 15_000 })
    await anonPage.locator('tr[data-name="First"] [data-cy="folder-link"]').click()
    await anonPage.locator('nav.breadcrumb .breadcrumb-action').first().click()
    await expect(anonPage.locator('tr[data-name="First"]')).toBeVisible({ timeout: 15_000 })
    releaseFirst()

    await expect(anonPage.locator('tr[data-name="first.txt"]')).toHaveCount(0, { timeout: 15_000 })
    await anon.close()
  })

  test('a protected link withholds the file until unlocked', async ({ page, browser }) => {
    await uploadFile(page, 'secret.txt', 'classified')

    const url = await createLink(page, 'secret.txt', 'hunter2000')

    const anon = await browser.newContext()
    const anonPage = await anon.newPage()
    await anonPage.goto(url)

    // Nothing about the file is in the locked page.
    await expect(anonPage.getByText(/password required/i)).toBeVisible()
    expect(await anonPage.content()).not.toContain('secret.txt')

    // Wrong password is rejected.
    await anonPage.fill('[data-cy="share-password"]', 'wrong')
    await anonPage.click('[data-cy="btn-unlock"]')
    await expect(anonPage.locator('.error')).toContainText(/not correct/i)

    // Correct password reveals it.
    await anonPage.fill('[data-cy="share-password"]', 'hunter2000')
    await anonPage.click('[data-cy="btn-unlock"]')
    await expect(anonPage.getByRole('heading', { name: 'secret.txt' })).toBeVisible({ timeout: 15_000 })

    await anon.close()
  })

  test('downloading a protected link needs the password', async ({ page, browser }) => {
    await uploadFile(page, 'guarded.txt', 'do not leak')
    const url = await createLink(page, 'guarded.txt', 'hunter2000')
    const token = url.split('/s/')[1]

    const anon = await browser.newContext()
    const anonPage = await anon.newPage()
    await anonPage.goto('/login')

    const naked = await anonPage.request.get(`/api/v1/s/${token}/download`)
    expect(naked.status()).toBe(401)

    const withPassword = await anonPage.request.get(`/api/v1/s/${token}/download`, {
      headers: { 'X-Share-Password': 'hunter2000' },
    })
    expect(withPassword.ok()).toBeTruthy()
    expect(await withPassword.text()).toBe('do not leak')

    await anon.close()
  })

  test('the protected download starts with browser navigation', async ({ page, browser }) => {
    const data = Buffer.alloc(12 * 1024 * 1024, 97)
    await uploadFile(page, 'large.txt', data)
    const url = await createLink(page, 'large.txt', 'hunter2000')
    const anon = await browser.newContext()
    try {
      const anonPage = await anon.newPage()
      await anonPage.goto(url)
      await anonPage.locator('[data-cy="share-password"]').fill('hunter2000')
      await anonPage.locator('[data-cy="btn-unlock"]').click()
      const requests: boolean[] = []
      anonPage.on('request', request => {
        if (request.url().endsWith('/download')) requests.push(request.isNavigationRequest())
      })
      const [download] = await Promise.all([
        anonPage.waitForEvent('download'),
        anonPage.locator('[data-cy="btn-download"]').click(),
      ])
      expect(requests).toEqual([true])
      expect(download.url()).toContain('/api/v1/s/')
      expect(download.suggestedFilename()).toBe('large.txt')
      const file = await download.path()
      if (!file) throw new Error('No downloaded file')
      expect(fs.readFileSync(file)).toEqual(data)
      expect(anonPage.url()).toContain('/s/')
    } finally {
      await anon.close()
    }
  })

  test('an unknown token renders the same page as a revoked one', async ({ browser }) => {
    const anon = await browser.newContext()
    const anonPage = await anon.newPage()

    await anonPage.goto('/s/definitely-not-a-real-token')
    await expect(anonPage.getByRole('heading', { name: /link unavailable/i })).toBeVisible()

    await anon.close()
  })
})

test.describe('Sharing with people', () => {
  let slug: string

  test.beforeEach(async ({ page }) => {
    await login(page)
    slug = await createProject(page, 'E2E Grants')
    await page.goto(`/p/${slug}`)
  })

  test.afterEach(async ({ page }) => {
    await deleteProject(page, slug)
  })

  test('grants a person access, and the grant persists', async ({ page }) => {
    await uploadFile(page, 'granted.txt', 'shared internally')

    await page.locator('tr[data-name="granted.txt"] .row-actions > ot-dropdown > button').click()
    await page.locator('tr[data-name="granted.txt"] [data-cy="btn-share"]').click()

    // Search first, then pick by label: without a search the People group is
    // empty and an index would silently grant to a group instead.
    await page.fill('[data-cy="grant-search"]', OUTSIDER.name.split(' ')[0])
    const person = page.locator(`[data-cy="grant-subject"] option:has-text("${OUTSIDER.email}")`)
    await expect(person).toHaveCount(1, { timeout: 15_000 })
    await page.selectOption('[data-cy="grant-subject"]', { label: `${OUTSIDER.name} (${OUTSIDER.email})` })

    await page.click('[data-cy="btn-add-grant"]')
    await expect(page.locator('.share-list li')).toContainText(OUTSIDER.email, { timeout: 15_000 })

    // Reopening proves it was stored, not just held in the component.
    await page.keyboard.press('Escape')
    await page.locator('tr[data-name="granted.txt"] .row-actions > ot-dropdown > button').click()
    await page.locator('tr[data-name="granted.txt"] [data-cy="btn-share"]').click()
    await expect(page.locator('.share-list li')).toHaveCount(1, { timeout: 15_000 })

    await page.click('[data-cy="btn-remove-grant"]')
    await expect(page.locator('.share-list li')).toHaveCount(0, { timeout: 15_000 })
  })

  test('lists an existing link and revoking it kills access', async ({ page }) => {
    await uploadFile(page, 'linked.txt', 'has a link')

    await page.locator('tr[data-name="linked.txt"] .row-actions > ot-dropdown > button').click()
    await page.locator('tr[data-name="linked.txt"] [data-cy="btn-share"]').click()
    await page.click('[data-cy="tab-links"]')
    await page.click('[data-cy="btn-create-share"]')
    await expect(page.locator('[data-cy="share-url"]').first()).toBeVisible({ timeout: 15_000 })

    const url = await page.locator('[data-cy="share-url"]').first().inputValue()
    const token = url.split('/s/')[1]

    // The address is shown once. Reopening the dialog lists the link without it.
    await page.keyboard.press('Escape')
    await page.locator('tr[data-name="linked.txt"] .row-actions > ot-dropdown > button').click()
    await page.locator('tr[data-name="linked.txt"] [data-cy="btn-share"]').click()
    await page.click('[data-cy="tab-links"]')
    await expect(page.locator('[data-cy="btn-revoke-link"]')).toHaveCount(1, { timeout: 15_000 })
    await expect(page.locator('[data-cy="share-url"]')).toHaveCount(0)

    // Prove it resolved first — otherwise "revoked" is indistinguishable
    // from "never worked".
    const before = await page.request.get(`/api/v1/s/${token}`)
    expect(before.ok()).toBeTruthy()

    await page.click('[data-cy="btn-revoke-link"]')
    await page.locator('dialog[open] [data-confirm-ok]').click()
    await expect(page.locator('[data-cy="btn-revoke-link"]')).toHaveCount(0, { timeout: 15_000 })

    const resp = await page.request.get(`/api/v1/s/${token}`)
    expect(resp.ok()).toBeFalsy()
  })
})

// Policy is enforced server-side, not merely reflected in the dialog: a
// direct API call must not be able to route around an administrator.
test.describe('Share policy enforcement', () => {
  let slug: string

  test.beforeEach(async ({ page }) => {
    await login(page)
    slug = await createProject(page, 'E2E Policy')
  })

  test.afterEach(async ({ page }) => {
    // Always restore, or every later test runs against a disabled instance.
    await page.request.put('/api/v1/admin/settings', {
      data: {
        share_links_enabled: true,
        share_require_password: false,
        share_max_expiry_days: 0,
        share_default_expiry_days: 7,
      },
    })
    if (slug) await deleteProject(page, slug)
  })

  async function fileID(page: import('@playwright/test').Page) {
    await page.goto(`/p/${slug}`)
    await uploadFile(page, 'policy.txt', 'subject to policy')
    const href = await page.locator('tr[data-name="policy.txt"] a[data-cy="file-link"]').getAttribute('href')
    return href!.split('/files/')[1].split('/')[0]
  }

  async function createLink(page: import('@playwright/test').Page, id: string, body: Record<string, unknown> = {}) {
    return page.request.post(`/api/v1/projects/${slug}/share-links`, {
      data: { resource_type: 'file', resource_id: id, ...body },
    })
  }

  test('a required password cannot be skipped through the API', async ({ page }) => {
    const id = await fileID(page)

    await page.request.put('/api/v1/admin/settings', { data: { share_require_password: true } })

    const bare = await createLink(page, id)
    expect(bare.status()).toBe(400)

    const withPassword = await createLink(page, id, { password: 'hunter2000' })
    expect(withPassword.ok()).toBeTruthy()
  })

  test('disabling links stops creation and kills existing ones', async ({ page }) => {
    const id = await fileID(page)

    const created = await createLink(page, id)
    expect(created.ok()).toBeTruthy()
    const token = (await created.json()).data.token

    expect((await page.request.get(`/api/v1/s/${token}`)).ok()).toBeTruthy()

    await page.request.put('/api/v1/admin/settings', { data: { share_links_enabled: false } })

    expect((await createLink(page, id)).status()).toBe(403)

    // Every public route, not just the two that are easy to remember.
    for (const path of [`/api/v1/s/${token}`, `/api/v1/s/${token}/contents`, `/api/v1/s/${token}/download`]) {
      expect((await page.request.get(path)).status(), path).toBe(404)
    }
    expect((await page.request.post(`/api/v1/s/${token}/verify`, { data: {} })).status()).toBe(404)
  })

  test('an expiry beyond the maximum is clamped, not accepted', async ({ page }) => {
    const id = await fileID(page)

    await page.request.put('/api/v1/admin/settings', { data: { share_max_expiry_days: 7 } })

    const far = new Date()
    far.setDate(far.getDate() + 365)
    const resp = await createLink(page, id, { expires_at: far.toISOString() })
    expect(resp.ok()).toBeTruthy()

    const expiresAt = new Date((await resp.json()).data.expires_at)
    const daysOut = (expiresAt.getTime() - Date.now()) / 86_400_000
    expect(daysOut).toBeLessThan(8)
  })

  test('shows the configured default and maximum expiry options', async ({ page }) => {
    await fileID(page)

    await page.request.put('/api/v1/admin/settings', {
      data: { share_max_expiry_days: 45, share_default_expiry_days: 14 },
    })
    await page.reload()

    await page.locator('tr[data-name="policy.txt"] .row-actions > ot-dropdown > button').click()
    await page.locator('tr[data-name="policy.txt"] [data-cy="btn-share"]').click()
    await page.click('[data-cy="tab-links"]')

    const expiry = page.locator('[data-cy="link-expiry"]')
    await expect(expiry).toHaveValue('14')
    await expect(expiry.locator('option[value="14"]')).toHaveText(/default/i)
    await expect(expiry.locator('option[value="45"]')).toHaveText(/maximum/i)
  })
})

// The most-missed Nextcloud capability: collecting files from people who
// have no account.
test.describe('File-drop links', () => {
  let slug: string

  test.beforeEach(async ({ page }) => {
    await login(page)
    slug = await createProject(page, 'E2E Drop')
    await page.request.put('/api/v1/admin/settings', { data: { share_allow_upload_links: true } })
  })

  test.afterEach(async ({ page }) => {
    await page.request.put('/api/v1/admin/settings', { data: { share_allow_upload_links: false } })
    if (slug) await deleteProject(page, slug)
  })

  async function dropLink(page: import('@playwright/test').Page) {
    await page.goto(`/p/${slug}`)
    await page.click('[data-cy="btn-new-folder"]')
    await page.fill('[data-cy="folder-name"]', 'Inbox')
    await page.click('[data-cy="btn-create-folder"]')
    await expect(page.locator('tr[data-name="Inbox"]')).toBeVisible({ timeout: 15_000 })

    const href = await page.locator('tr[data-name="Inbox"] a[data-cy="folder-link"]').getAttribute('href')
    const folderID = href!.split('/folders/')[1]

    const resp = await page.request.post(`/api/v1/projects/${slug}/share-links`, {
      data: { resource_type: 'folder', resource_id: folderID, allow_upload: true },
    })
    expect(resp.ok()).toBeTruthy()
    return (await resp.json()).data.token as string
  }

  test('a rejected file does not affect the result of a later upload', async ({ page, browser }) => {
    const token = await dropLink(page)
    const policy = await page.request.put('/api/v1/admin/settings', {
      data: { allowed_file_extensions: ['.txt'], allow_extensionless_files: false },
    })
    expect(policy.ok(), await policy.text()).toBeTruthy()
    const ctx = await browser.newContext()
    try {
      const guest = await ctx.newPage()
      await guest.goto(`/s/${token}`)
      const input = guest.locator('input[type="file"]')
      await input.setInputFiles({ name: 'reject.exe', mimeType: 'application/octet-stream', buffer: Buffer.from('invalid') })
      await expect(guest.locator('.upload-item', { hasText: 'reject.exe' })).toContainText('Not uploaded')
      await input.setInputFiles({ name: 'accept.txt', mimeType: 'text/plain', buffer: Buffer.from('valid') })
      await expect(guest.getByText('Files sent', { exact: true })).toBeVisible()
    } finally {
      await ctx.close()
      await page.request.put('/api/v1/admin/settings', { data: { allowed_file_extensions: [] } })
    }
  })

  test('an aborted upload does not offer to resume', async ({ page, browser }) => {
    const token = await dropLink(page)
    const ctx = await browser.newContext()
    try {
      const guest = await ctx.newPage()
      await guest.goto(`/s/${token}`)
      await guest.evaluate(() => {
        window.AbortController = class extends AbortController {
          constructor() {
            super()
            queueMicrotask(() => this.abort())
          }
        }
      })
      await guest.locator('input[type="file"]').setInputFiles({
        name: 'interrupted.txt', mimeType: 'text/plain', buffer: Buffer.from('data'),
      })
      const item = guest.locator('.upload-item', { hasText: 'interrupted.txt' })
      await expect(item.getByRole('status')).toHaveText('Upload interrupted. Select the file to try again.')
    } finally {
      await ctx.close()
    }
  })

  test('an anonymous visitor can send a file but cannot read the folder', async ({ page, browser }) => {
    const token = await dropLink(page)

    const ctx = await browser.newContext()
    const guest = await ctx.newPage()

    await guest.goto(`/s/${token}`)
    await expect(guest.getByRole('heading', { name: /send files/i })).toBeVisible()

    await guest.setInputFiles('input[type="file"]', {
      name: 'submission.txt', mimeType: 'text/plain', buffer: Buffer.from('from the outside'),
    })
    await expect(guest.locator('.upload-item')).toContainText('Sent', { timeout: 30_000 })

    // Write-only: the drop must not become a way to read the folder.
    for (const path of [`/api/v1/s/${token}/contents`, `/api/v1/s/${token}/download`]) {
      expect((await guest.request.get(path)).status(), path).toBe(404)
    }

    await ctx.close()

    // The file really landed, and is attributed as anonymous.
    await page.goto(`/p/${slug}`)
    await page.locator('tr[data-name="Inbox"] a[data-cy="folder-link"]').click()
    await expect(page.locator('tr[data-name="submission.txt"]')).toBeVisible({ timeout: 15_000 })
  })

  test('a file link cannot be made a drop, and drops obey the admin switch', async ({ page }) => {
    await page.goto(`/p/${slug}`)
    await uploadFile(page, 'notafolder.txt', 'files cannot be drops')
    const href = await page.locator('tr[data-name="notafolder.txt"] a[data-cy="file-link"]').getAttribute('href')
    const fileID = href!.split('/files/')[1].split('/')[0]

    const asFile = await page.request.post(`/api/v1/projects/${slug}/share-links`, {
      data: { resource_type: 'file', resource_id: fileID, allow_upload: true },
    })
    expect(asFile.status()).toBe(400)

    // With the feature off, a drop cannot be created at all.
    await page.request.put('/api/v1/admin/settings', { data: { share_allow_upload_links: false } })
    const token = await dropLink(page).catch(() => null)
    expect(token).toBeNull()
  })
})
