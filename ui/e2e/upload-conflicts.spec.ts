import fs from 'node:fs'
import path from 'node:path'
import { test, expect } from '@playwright/test'
import { answerConflict, login, createProject, deleteProject, uploadFile } from './helpers'

test('skip preserves the original and keep-both shows the resulting filename', async ({ page }) => {
  await login(page)
  const slug = await createProject(page, 'Upload conflicts')
  try {
    await page.goto(`/p/${slug}`)
    await uploadFile(page, 'report.txt', 'original')
    const input = page.locator('[data-cy="upload-input"]')
    await input.setInputFiles({ name: 'report.txt', mimeType: 'text/plain', buffer: Buffer.from('replacement') })
    await answerConflict(page, 'skip')
    await expect(page.locator('[data-cy="upload-item"]').getByRole('status')).toContainText('Skipped')
    await input.setInputFiles({ name: 'report.txt', mimeType: 'text/plain', buffer: Buffer.from('replacement') })
    await answerConflict(page, 'keep-both')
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
    await page.locator('[data-cy="upload-input"]').setInputFiles([
      { name: 'one.txt', mimeType: 'text/plain', buffer: Buffer.from('new one') },
      { name: 'two.txt', mimeType: 'text/plain', buffer: Buffer.from('new two') },
    ])
    await expect(page.locator('[data-cy="conflict-dialog"]')).toContainText('2 files already exist')
    await answerConflict(page, 'skip')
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

test('only taken names ask, against the current listing, and cancel uploads nothing', async ({ page }) => {
  await login(page)
  const slug = await createProject(page, 'Conflict prompt')
  try {
    await page.goto(`/p/${slug}`)
    await uploadFile(page, 'fresh.txt', 'no prompt for a new name')

    // Added after this page loaded, as another person would.
    const added = await page.request.post(`/api/v1/projects/${slug}/files`, {
      multipart: { file: { name: 'late.txt', mimeType: 'text/plain', buffer: Buffer.from('theirs') } },
    })
    expect(added.status()).toBe(201)
    const files = ['late.txt', 'new.txt'].map(name => ({ name, mimeType: 'text/plain', buffer: Buffer.from('mine') }))
    const dialog = page.locator('[data-cy="conflict-dialog"]')
    await page.locator('[data-cy="upload-input"]').setInputFiles(files)
    await expect(dialog).toContainText('“late.txt” already exists')
    await expect(dialog).toContainText('The other file uploads as usual.')
    await page.keyboard.press('Escape')
    await expect(dialog).toBeHidden()
    await expect(page.locator('[data-cy="upload-item"]')).toHaveCount(0)

    await page.locator('[data-cy="upload-input"]').setInputFiles(files)
    await page.locator('[data-cy="conflict-cancel"]').click()
    await expect(dialog).toBeHidden()
    await expect(page.locator('[data-cy="upload-item"]')).toHaveCount(0)

    // Enter takes the highlighted choice, not the Cancel button before it.
    await page.locator('[data-cy="upload-input"]').setInputFiles(files)
    await expect(dialog).toBeVisible()
    await page.locator('[data-cy="conflict-replace"]').press('Enter')
    await expect(page.locator('tr[data-name="new.txt"]')).toBeVisible()
    const href = await page.locator('tr[data-name="late.txt"] [data-cy="file-link"]').getAttribute('href')
    expect(await (await page.request.get(href || '')).text()).toBe('mine')
  } finally {
    await deleteProject(page, slug)
  }
})

test('an expiry chosen for one upload does not carry over to the next', async ({ page }) => {
  await login(page)
  const slug = await createProject(page, 'Upload expiry')
  try {
    await page.goto(`/p/${slug}`)
    await page.locator('[data-cy="btn-upload-menu"]').click()
    await page.locator('[data-cy="btn-upload-ttl"]').click()
    await page.locator('[data-cy="upload-ttl"]').selectOption('7')
    let chooser = page.waitForEvent('filechooser')
    await page.locator('[data-cy="btn-upload-ttl-pick"]').click()
    await (await chooser).setFiles({ name: 'week.txt', mimeType: 'text/plain', buffer: Buffer.from('week') })
    await expect(page.locator('tr[data-name="week.txt"]')).toContainText('Expires')
    chooser = page.waitForEvent('filechooser')
    await page.locator('[data-cy="btn-upload"]').click()
    await (await chooser).setFiles({ name: 'plain.txt', mimeType: 'text/plain', buffer: Buffer.from('plain') })
    await expect(page.locator('tr[data-name="plain.txt"]')).toBeVisible()
    const listing = await (await page.request.get(`/api/v1/projects/${slug}/search?q=.txt`)).json()
    const expiry = Object.fromEntries(listing.data.files.map((f: any) => [f.name, f.expires_at]))
    expect(new Date(expiry['week.txt']).getTime()).toBeLessThan(Date.now() + 8 * 86400_000)
    expect(expiry['plain.txt']).not.toBe(expiry['week.txt'])
  } finally {
    await deleteProject(page, slug)
  }
})

test('files added while the prompt is open wait for the answer', async ({ page }) => {
  await login(page)
  const slug = await createProject(page, 'Two batches')
  try {
    await page.goto(`/p/${slug}`)
    await uploadFile(page, 'one.txt', 'one')
    await uploadFile(page, 'two.txt', 'two')
    const input = page.locator('[data-cy="upload-input"]')
    const dialog = page.locator('[data-cy="conflict-dialog"]')
    const mine = (name: string) => ({ name, mimeType: 'text/plain', buffer: Buffer.from('mine') })
    await input.setInputFiles(mine('one.txt'))
    await expect(dialog).toContainText('“one.txt” already exists')
    await input.setInputFiles(mine('two.txt'))
    await input.setInputFiles(mine('fresh.txt'))
    await expect(dialog).toContainText('“one.txt” already exists')
    await page.locator('[data-cy="conflict-continue"]').click()
    await expect(dialog).toContainText('“two.txt” already exists')
    await page.locator('[data-cy="conflict-continue"]').click()
    await expect(page.locator('tr[data-name="fresh.txt"]')).toBeVisible()
    for (const name of ['one.txt', 'two.txt']) {
      const href = await page.locator(`tr[data-name="${name}"] [data-cy="file-link"]`).getAttribute('href')
      expect(await (await page.request.get(href || '')).text()).toBe('mine')
    }
  } finally {
    await deleteProject(page, slug)
  }
})

test('a name that is a folder or repeats in the batch gets a number', async ({ page }) => {
  await login(page)
  const slug = await createProject(page, 'Repeated names')
  try {
    await page.goto(`/p/${slug}`)
    await page.locator('[data-cy="btn-new-folder"]').click()
    await page.locator('[data-cy="folder-name"]').fill('Docs')
    await page.locator('[data-cy="btn-create-folder"]').click()
    await expect(page.locator('tr[data-name="Docs"]')).toBeVisible()
    await page.waitForLoadState()
    await page.locator('[data-cy="upload-input"]').setInputFiles(['Docs', 'same.txt', 'same.txt']
      .map(name => ({ name, mimeType: 'text/plain', buffer: Buffer.from(name) })))
    const statuses = page.locator('[data-cy="upload-item"]').getByRole('status')
    await expect(statuses).toHaveText(['Uploaded as Docs (1)', 'Uploaded as same.txt', 'Uploaded as same (1).txt'])
  } finally {
    await deleteProject(page, slug)
  }
})

test('cancelling a folder upload creates no folders', async ({ page }, testInfo) => {
  await login(page)
  const slug = await createProject(page, 'Folder cancel')
  const local = testInfo.outputPath('Nested')
  fs.mkdirSync(path.join(local, 'New'), { recursive: true })
  fs.writeFileSync(path.join(local, 'taken.txt'), 'mine')
  fs.writeFileSync(path.join(local, 'New', 'hello.txt'), 'hello')
  try {
    await page.goto(`/p/${slug}`)
    await page.locator('[data-cy="btn-new-folder"]').click()
    await page.locator('[data-cy="folder-name"]').fill('Nested')
    await page.locator('[data-cy="btn-create-folder"]').click()
    await page.locator('tr[data-name="Nested"] [data-cy="folder-link"]').click()
    await uploadFile(page, 'taken.txt', 'theirs')
    await page.goto(`/p/${slug}`)

    await page.locator('[data-cy="upload-folder-input"]').setInputFiles(local)
    await expect(page.locator('[data-cy="conflict-dialog"]')).toContainText('“taken.txt” already exists')
    await page.locator('[data-cy="conflict-cancel"]').click()
    await page.locator('tr[data-name="Nested"] [data-cy="folder-link"]').click()
    await expect(page.locator('tr[data-name="taken.txt"]')).toBeVisible()
    await expect(page.locator('tr[data-name="New"]')).toHaveCount(0)

    await page.goto(`/p/${slug}`)
    await page.locator('[data-cy="upload-folder-input"]').setInputFiles(local)
    await answerConflict(page, 'keep-both')
    await expect(page.locator('[data-cy="upload-item"]')).toHaveCount(2)
    await expect(page.locator('[data-cy="upload-item"]').getByRole('status').filter({ hasText: 'Uploaded as' })).toHaveCount(2)
    await page.goto(`/p/${slug}`)
    await page.locator('tr[data-name="Nested"] [data-cy="folder-link"]').click()
    await expect(page.locator('tr[data-name="New"]')).toBeVisible()
    await expect(page.locator('tr[data-name="taken (1).txt"]')).toBeVisible()
  } finally {
    await deleteProject(page, slug)
  }
})
