import { expect, type Page } from '@playwright/test'

export const TEST_USER = {
  email: process.env.FILEMONK_TEST_EMAIL || 'alex@example.com',
  password: process.env.FILEMONK_TEST_PASSWORD || 'devpass123',
}

// A second account that is NOT a member of the projects these tests create.
// Needed to prove that sharing works for someone outside the project; the
// admin user-creation API takes no password, so this account is seeded.
export const OUTSIDER = {
  email: process.env.FILEMONK_OUTSIDER_EMAIL || 'sam@example.com',
  password: process.env.FILEMONK_OUTSIDER_PASSWORD || 'devpass123',
  name: process.env.FILEMONK_OUTSIDER_NAME || 'Sam Carter',
}

// signIn logs an arbitrary account in and proves it worked.
//
// Asserting on a signed-in element rather than the URL: a URL check like
// /\/(?!login)/ is unanchored and matches the "//" in the scheme, so it
// passes while still sitting on the login page.
export async function signIn(page: Page, email: string, password: string) {
  await page.goto('/login')
  await page.fill('input[name="email"]', email)
  await page.fill('input[name="password"]', password)
  await page.click('button[type="submit"]')

  await expect(page.locator('[data-cy="user-menu"]')).toBeVisible({ timeout: 15_000 })
}

// Sign in through the real form. The session is a cookie, so once this has
// run the page is authenticated for every subsequent navigation.
export async function login(page: Page) {
  await signIn(page, TEST_USER.email, TEST_USER.password)
}

// Create a project via the API and return its slug. Setup goes through the
// API rather than the UI so a failure here reads as a broken fixture, not a
// failing assertion about the thing under test.
export async function createProject(page: Page, name: string) {
  const slug = `${name.toLowerCase().replace(/[^a-z0-9]+/g, '-')}-${Date.now()}`

  const resp = await page.request.post('/api/v1/projects', {
    // No storage_backend: it is an instance-wide setting now, and sending one
    // is rejected outright rather than ignored.
    data: { name, slug, description: 'Created by the e2e suite' },
  })
  expect(resp.ok(), `failed to create project: ${await resp.text()}`).toBeTruthy()

  return slug
}

export async function deleteProject(page: Page, slug: string) {
  await page.request.delete(`/api/v1/projects/${slug}`)
}

// Upload a file through the browser UI and wait for the listing to show it.
export async function uploadFile(page: Page, name: string, body: string | Buffer, mimeType = 'text/plain') {
  // A file chosen before the page's script runs is ignored.
  await page.waitForLoadState()
  await page.setInputFiles('input[type="file"]', {
    name,
    mimeType,
    buffer: Buffer.isBuffer(body) ? body : Buffer.from(body),
  })

  // The page reloads once the whole batch settles.
  await expect(page.locator(`tr[data-name="${name}"]`)).toBeVisible({ timeout: 30_000 })
  await page.waitForLoadState()
}

export async function answerConflict(page: Page, choice: 'replace' | 'keep-both' | 'skip') {
  await page.locator(`[data-cy="conflict-${choice}"]`).check()
  await page.locator('[data-cy="conflict-continue"]').click()
}
