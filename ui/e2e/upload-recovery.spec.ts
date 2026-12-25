import { test, expect } from '@playwright/test'
import { login, createProject, deleteProject } from './helpers'

test('an interrupted upload resumes after reload and rejects different bytes', async ({ page }) => {
  test.slow() // The waits below allow 30 seconds each.
  await login(page)
  const slug = await createProject(page, 'Upload recovery')
  try {
    await page.goto(`/p/${slug}`)
    const bytes = Buffer.alloc(12 * 1024 * 1024, 'resumable bytes ')
    const payload = { name: 'resume.bin', mimeType: 'application/octet-stream', buffer: bytes }
    let committed = false
    let savedOffset = 0
    let creations = 0
    page.on('request', request => {
      if (request.method() === 'POST' && request.url().includes('/upload')) creations++
    })
    await page.route('**/upload/**', async route => {
      if (route.request().method() !== 'PATCH') return route.continue()
      if (committed) return route.abort('internetdisconnected')
      const response = await route.fetch()
      savedOffset = Number(response.headers()['upload-offset'])
      committed = true
      await route.fulfill({ response })
    })
    await page.locator('[data-cy="upload-input"]').setInputFiles(payload)
    const item = page.locator('[data-cy="upload-item"][data-name="resume.bin"]')
    await expect(item.getByLabel('Reselect file')).toBeVisible({ timeout: 30000 })
    expect(savedOffset).toBeGreaterThan(0)
    expect(savedOffset).toBeLessThan(bytes.length)
    await page.reload()
    await expect(item).toContainText('Reselect the original file')
    await item.locator('[data-cy="upload-resume"]').setInputFiles({ ...payload, buffer: Buffer.alloc(bytes.length, 1) })
    await expect(item).toContainText('This is not the original file')
    expect(creations).toBe(1)
    await page.unroute('**/upload/**')
    let resumedOffset: number | undefined
    page.on('request', request => {
      if (request.method() === 'PATCH' && resumedOffset === undefined) {
        resumedOffset = Number(request.headers()['upload-offset'])
      }
    })
    await item.locator('[data-cy="upload-resume"]').setInputFiles(payload)
    const row = page.locator('tr[data-name="resume.bin"]')
    await expect(row).toBeVisible({ timeout: 30000 })
    expect(resumedOffset).toBe(savedOffset)
    expect(creations).toBe(1)
    const id = await row.locator('[data-cy="file-link"]').getAttribute('data-id')
    const response = await page.request.get(`/api/v1/projects/${slug}/files/${id}/download?preview=1`)
    expect(response.status()).toBe(200)
    expect(await response.body()).toEqual(bytes)
    await page.reload()
    await expect(row).toBeVisible()
    await expect(item).toHaveCount(0)
  } finally {
    await deleteProject(page, slug)
  }
})

test('a lost final response is confirmed by HEAD without another upload', async ({ page }) => {
  await login(page)
  const slug = await createProject(page, 'Lost upload response')
  try {
    await page.goto(`/p/${slug}`)
    let patches = 0
    let confirmedAfterPatch = false
    await page.route('**/upload/**', async route => {
      if (route.request().method() === 'HEAD' && patches > 0) confirmedAfterPatch = true
      if (route.request().method() !== 'PATCH') return route.continue()
      patches++
      const response = await route.fetch()
      expect(response.status()).toBe(204)
      await route.abort('connectionreset')
    })
    await page.locator('[data-cy="upload-input"]').setInputFiles({ name: 'final.txt', mimeType: 'text/plain', buffer: Buffer.from('final response lost') })
    await expect(page.locator('tr[data-name="final.txt"]')).toBeVisible({ timeout: 30000 })
    expect(patches).toBe(1)
    expect(confirmedAfterPatch).toBe(true)
  } finally {
    await deleteProject(page, slug)
  }
})

test('another tab cannot resume an active transfer and cancellation removes recovery metadata', async ({ page, context }) => {
  await login(page)
  const slug = await createProject(page, 'Upload tab ownership')
  let releaseResponse: () => void = () => {}
  const heldResponse = new Promise<void>(resolve => { releaseResponse = resolve })
  let receivedPatch: () => void = () => {}
  const patchArrived = new Promise<void>(resolve => { receivedPatch = resolve })
  const other = await context.newPage()
  try {
    await page.goto(`/p/${slug}`)
    await page.route('**/upload/**', async route => {
      if (route.request().method() !== 'PATCH') return route.continue()
      const response = await route.fetch()
      receivedPatch()
      await heldResponse
      await route.fulfill({ response }).catch(() => {})
    })
    const payload = { name: 'tabs.bin', mimeType: 'application/octet-stream', buffer: Buffer.alloc(12 * 1024 * 1024, 7) }
    await page.locator('[data-cy="upload-input"]').setInputFiles(payload)
    await patchArrived
    await other.goto(`/p/${slug}`)
    const otherItem = other.locator('[data-cy="upload-item"]')
    await otherItem.locator('[data-cy="upload-resume"]').setInputFiles(payload)
    await expect(otherItem).toContainText('active in another tab')
    await page.locator('[data-cy="upload-pause"]').click()
    await expect(page.locator('[data-cy="upload-item"]').getByRole('status')).toContainText('Paused')
    releaseResponse()
    await otherItem.getByRole('button', { name: 'Cancel upload of tabs.bin' }).click()
    await expect(otherItem.getByRole('status')).toHaveText('Cancelled')
    await other.reload()
    await expect(other.locator('[data-cy="upload-item"]')).toHaveCount(0)
  } finally {
    releaseResponse()
    await other.close()
    await deleteProject(page, slug)
  }
})
