import { execFileSync } from 'node:child_process'
import { expect, test } from '@playwright/test'
import { login } from './helpers'

test('connected apps are listed and can be disconnected', async ({ page }, testInfo) => {
  await login(page)
  const me = await (await page.request.get('/api/v1/users/me')).json()
  const name = `Example App ${Date.now()}`

  // Approving a real app needs its public website, so the connection is made here.
  execFileSync('bun', ['--eval', `
    const db = new Bun.SQL(process.env.FILEMONK_TEST_DATABASE_URL ??
      'postgres://filemonk:devpassword@localhost:5432/filemonk?sslmode=disable')
    const [userID, name] = process.argv.slice(1)
    const id = crypto.randomUUID()
    await db.unsafe(
      "INSERT INTO oauth_connections (id, user_id, client_id, client_name) VALUES ($1, $2, 'https://app.example.com/client.json', $3)",
      [id, userID, name],
    )
    await db.unsafe(
      "INSERT INTO oauth_tokens (id, connection_id, kind, token_hash, expires_at) VALUES ($1, $2, 'refresh', $3, NOW() + INTERVAL '1 day')",
      [crypto.randomUUID(), id, crypto.randomUUID()],
    )
    await db.close()
  `, me.data.id, name], { timeout: 5_000 })

  await page.goto('/tokens')
  await expect(page.locator('[data-cy="agent-url"]')).toHaveText(`${new URL(page.url()).origin}/mcp`)
  const row = page.locator(`[data-cy="app-row"][data-name="${name}"]`)
  await expect(row).toContainText('app.example.com')
  await expect(row).toContainText('Read only')
  await page.screenshot({ path: testInfo.outputPath('connected-apps.png'), fullPage: true })
  await page.setViewportSize({ width: 390, height: 844 })
  await page.reload()
  const card = await page.locator('[data-cy="connected-apps"]').boundingBox()
  const button = await row.locator('[data-cy="btn-disconnect"]').boundingBox()
  expect(button!.x + button!.width).toBeLessThanOrEqual(card!.x + card!.width)
  await page.screenshot({ path: testInfo.outputPath('connected-apps-mobile.png'), fullPage: true })

  await row.locator('[data-cy="btn-disconnect"]').click()
  await page.locator('dialog[open] [data-confirm-ok]').click()
  await expect(row).toHaveCount(0)
})

test('an app that cannot be verified is refused', async ({ page }) => {
  await login(page)
  await page.goto('/oauth/authorize?client_id=http%3A%2F%2Fapp.example.com%2Fclient.json')
  await expect(page.getByRole('heading', { name: 'This app cannot be connected' })).toBeVisible()
  await expect(page.locator('[data-cy="authorize-return"]')).toHaveCount(0)
})
