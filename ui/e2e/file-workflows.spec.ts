import { mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { inflateRawSync } from 'node:zlib'
import { test, expect, type Download, type Page } from '@playwright/test'
import { createProject, deleteProject, login, OUTSIDER, signIn, uploadFile } from './helpers'

function row(page: Page, name: string) {
  return page.locator(`tr[data-name="${name}"]`)
}

async function openFolder(page: Page, name: string) {
  await row(page, name).locator('[data-cy="folder-link"]').click()
  await expect(page.getByRole('heading', { name, exact: true })).toBeVisible()
}

async function createFolder(page: Page, slug: string, name: string, parentID?: string) {
  const response = await page.request.post(`/api/v1/projects/${slug}/folders`, { data: { name, parent_id: parentID } })
  expect(response.status()).toBe(201)
  return (await response.json()).data.id
}

async function zipContents(download: Download) {
  const file = await download.path()
  if (!file) throw new Error('ZIP download produced no file')
  const zip = readFileSync(file)
  const footer = zip.length - 22
  expect(zip.readUInt32LE(footer)).toBe(0x06054b50)
  const count = zip.readUInt16LE(footer + 10)
  let offset = zip.readUInt32LE(footer + 16)
  const entries: Record<string, string> = {}
  for (let i = 0; i < count; i++) {
    expect(zip.readUInt32LE(offset)).toBe(0x02014b50)
    const method = zip.readUInt16LE(offset + 10)
    const size = zip.readUInt32LE(offset + 20)
    const nameLength = zip.readUInt16LE(offset + 28)
    const local = zip.readUInt32LE(offset + 42)
    const name = zip.toString('utf8', offset + 46, offset + 46 + nameLength)
    const dataStart = local + 30 + zip.readUInt16LE(local + 26) + zip.readUInt16LE(local + 28)
    const data = zip.subarray(dataStart, dataStart + size)
    entries[name] = (method === 8 ? inflateRawSync(data) : data).toString('utf8')
    offset += 46 + nameLength + zip.readUInt16LE(offset + 30) + zip.readUInt16LE(offset + 32)
  }
  return entries
}

test.describe('File workflows', () => {
  let slug: string

  test.beforeEach(async ({ page }) => {
    await login(page)
    slug = await createProject(page, 'File workflows')
    await page.goto(`/p/${slug}`)
  })

  test.afterEach(async ({ page }) => {
    await deleteProject(page, slug)
  })

  test('moves a file and then moves a selection to a nested folder', async ({ page }) => {
    const target = await createFolder(page, slug, 'Destination')
    await createFolder(page, slug, 'Nested', target)
    await uploadFile(page, 'single.txt', 'one')
    await uploadFile(page, 'second.txt', 'two')
    await uploadFile(page, 'third.txt', 'three')

    await page.getByRole('button', { name: 'Actions for single.txt' }).click()
    await row(page, 'single.txt').locator('[data-cy="btn-move"]').click()
    const dialog = page.locator('[data-cy="move-dialog"]')
    await dialog.getByRole('button', { name: 'Destination' }).click()
    await dialog.locator('[data-cy="btn-confirm-move"]').click()
    await expect(row(page, 'single.txt')).toHaveCount(0)

    await page.getByRole('checkbox', { name: 'Select second.txt' }).check()
    await page.getByRole('checkbox', { name: 'Select third.txt' }).check()
    await page.locator('[data-cy="btn-bulk-move"]').click()
    await dialog.getByRole('button', { name: 'Destination' }).click()
    await dialog.getByRole('button', { name: 'Nested' }).click()
    await dialog.locator('[data-cy="btn-confirm-move"]').click()
    await expect(row(page, 'third.txt')).toHaveCount(0)
    await openFolder(page, 'Destination')
    await expect(row(page, 'single.txt')).toBeVisible()
    await openFolder(page, 'Nested')
    await expect(row(page, 'second.txt')).toBeVisible()
    await expect(row(page, 'third.txt')).toBeVisible()
  })

  test('picking a directory uploads its files under existing and new folders', async ({ page }, testInfo) => {
    await createFolder(page, slug, 'Picked')
    await page.reload()
    const directory = testInfo.outputPath('Picked')
    mkdirSync(join(directory, 'Notes'), { recursive: true })
    writeFileSync(join(directory, 'Notes', 'picked.txt'), 'picked folder bytes')
    const chooser = page.waitForEvent('filechooser')
    await page.locator('[data-cy="btn-upload-menu"]').click()
    await page.locator('[data-cy="btn-upload-folder"]').click()
    await (await chooser).setFiles(directory)
    await expect(page.getByText('Uploaded 1 file', { exact: true })).toBeVisible()
    await expect(row(page, 'Picked')).toHaveCount(1)
    await openFolder(page, 'Picked')
    await openFolder(page, 'Notes')
    await expect(row(page, 'picked.txt')).toBeVisible()
  })

  test('dropping a directory keeps nested files and empty folders', async ({ page }, testInfo) => {
    const directory = testInfo.outputPath('Dropped')
    mkdirSync(join(directory, 'Empty'), { recursive: true })
    mkdirSync(join(directory, 'Nested'))
    writeFileSync(join(directory, 'Nested', 'dropped.txt'), 'dropped folder bytes')
    const cdp = await page.context().newCDPSession(page)
    try {
      const data = { items: [], files: [directory], dragOperationsMask: 1 }
      const point = { x: 450, y: 300 }
      await cdp.send('Input.dispatchDragEvent', { type: 'dragEnter', ...point, data })
      await cdp.send('Input.dispatchDragEvent', { type: 'dragOver', ...point, data })
      await cdp.send('Input.dispatchDragEvent', { type: 'drop', ...point, data })
    } finally {
      await cdp.detach()
    }
    await openFolder(page, 'Dropped')
    await expect(row(page, 'Empty')).toBeVisible()
    await openFolder(page, 'Nested')
    await expect(row(page, 'dropped.txt')).toBeVisible()
  })

  test('project and shared downloads stream ZIPs with the selected paths and bytes', async ({ page, browser }) => {
    const folderID = await createFolder(page, slug, 'Bundle')
    const nestedID = await createFolder(page, slug, 'Nested', folderID)
    await uploadFile(page, 'outside.txt', 'private')
    const outsideID = await row(page, 'outside.txt').getAttribute('data-file-id')
    await openFolder(page, 'Bundle')
    await uploadFile(page, 'top.txt', 'top bytes')
    await page.goto(`/p/${slug}/folders/${nestedID}`)
    await uploadFile(page, 'deep.txt', 'deep bytes')
    await page.goto(`/p/${slug}`)

    const folderDownload = page.waitForEvent('download')
    await row(page, 'Bundle').locator('[data-cy="btn-folder-zip"]').click()
    const folderZIP = await folderDownload
    expect(folderZIP.suggestedFilename()).toBe('Bundle.zip')
    expect(await zipContents(folderZIP)).toEqual({ 'Nested/': '', 'Nested/deep.txt': 'deep bytes', 'top.txt': 'top bytes' })

    await page.getByRole('checkbox', { name: 'Select Bundle' }).check()
    await page.getByRole('checkbox', { name: 'Select outside.txt' }).check()
    const selection = page.waitForEvent('download')
    await page.locator('[data-cy="btn-selection-zip"]').click()
    expect(await zipContents(await selection)).toEqual({
      'Bundle/': '', 'Bundle/Nested/': '', 'Bundle/Nested/deep.txt': 'deep bytes', 'Bundle/top.txt': 'top bytes', 'outside.txt': 'private',
    })

    await page.getByRole('button', { name: 'Actions for Bundle' }).click()
    await row(page, 'Bundle').locator('[data-cy="btn-share"]').click()
    await page.locator('[data-cy="grant-search"]').fill(OUTSIDER.email)
    const label = `${OUTSIDER.name} (${OUTSIDER.email})`
    await expect(page.locator('[data-cy="grant-subject"] option').filter({ hasText: label })).toHaveCount(1)
    await page.locator('[data-cy="grant-subject"]').selectOption({ label })
    await page.locator('[data-cy="btn-add-grant"]').click()
    await expect(page.locator('.share-list li')).toHaveCount(1)

    const outsider = await browser.newContext()
    try {
      const guest = await outsider.newPage()
      await signIn(guest, OUTSIDER.email, OUTSIDER.password)
      await guest.goto('/shared')
      const sharedFolder = guest.waitForEvent('download')
      await row(guest, 'Bundle').locator('[data-cy="btn-folder-zip"]').click()
      expect(await zipContents(await sharedFolder)).toEqual({ 'Nested/': '', 'Nested/deep.txt': 'deep bytes', 'top.txt': 'top bytes' })
      await openFolder(guest, 'Bundle')
      await guest.getByRole('checkbox', { name: 'Select Nested' }).check()
      await guest.getByRole('checkbox', { name: 'Select top.txt' }).check()
      const sharedSelection = guest.waitForEvent('download')
      await guest.locator('[data-cy="btn-selection-zip"]').click()
      expect(await zipContents(await sharedSelection)).toEqual({ 'Nested/': '', 'Nested/deep.txt': 'deep bytes', 'top.txt': 'top bytes' })
      const denied = await guest.request.get(`/api/v1/shared/download-zip?item=folder:${folderID}&item=file:${outsideID}`)
      expect(denied.status()).toBe(404)

      const membership = await page.request.post(`/api/v1/projects/${slug}/members`, { data: { email: OUTSIDER.email, role: 'viewer' } })
      expect(membership.status()).toBe(201)
      await guest.goto(`/p/${slug}`)
      await expect(guest.locator('[data-cy="btn-project-audit"]')).toHaveCount(0)
      expect((await guest.request.get(`/p/${slug}/audit`)).status()).toBe(403)
    } finally {
      await outsider.close()
    }

    await page.goto(`/p/${slug}`)
    await page.locator('[data-cy="btn-project-menu"]').click()
    await page.locator('[data-cy="btn-project-audit"]').click()
    await expect(page.getByRole('heading', { name: 'Audit log' })).toBeVisible()
    await expect.poll(async () => {
      await page.reload()
      return page.locator('[data-cy="project-audit-row"][data-action="file.download"]').count()
    }).toBe(9)
  })
})
