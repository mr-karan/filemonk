import { execFileSync } from 'node:child_process'
import { expect, test, type Page } from '@playwright/test'
import { createProject, deleteProject, login, uploadFile } from './helpers'

// Private addresses are refused when the connection opens, so a delivery to
// this one fails without leaving the machine.
const ADDRESS = 'https://localhost/hook'

async function openMenu(page: Page) {
  await page.locator('[data-cy="btn-webhook-menu"]').click()
}

test('adds a webhook, retries a failed delivery and deletes it', async ({ page }) => {
  // The delivery job may only run at the next full minute.
  test.setTimeout(120_000)
  await login(page)
  const slug = await createProject(page, 'Change feed')
  try {
    await page.goto(`/p/${slug}`)
    await page.locator('[data-cy="btn-project-menu"]').click()
    await page.locator('[data-cy="btn-project-webhooks"]').click()
    await expect(page.getByRole('heading', { name: /^Webhooks/, level: 1 })).toBeVisible()

    // The keyboard alone is enough to add one.
    const url = page.locator('[data-cy="webhook-url"]')
    const save = page.locator('[data-cy="btn-save-webhook"]')
    await page.locator('[data-cy="btn-new-webhook"]').press('Enter')
    await expect(url).toBeFocused()
    await page.keyboard.type(ADDRESS)
    await page.keyboard.press('Enter')
    await expect(page.locator('[data-cy="webhook-error"]')).toHaveText('Choose at least one event type')
    await page.getByRole('checkbox', { name: 'Uploaded' }).press('Space')
    await url.press('Enter')

    const secretField = page.locator('[data-cy="webhook-secret"]')
    await expect(secretField).toHaveValue(/^whsec_/)
    const secret = await secretField.inputValue()
    await expect(page.locator('[data-cy="old-secret-works"]')).toBeHidden()
    await page.locator('[data-cy="btn-secret-done"]').click()

    const row = page.locator('[data-cy="webhook-row"]')
    const state = row.locator('[data-cy="webhook-state"]')
    await expect(row).toHaveAttribute('data-name', ADDRESS)
    await expect(row.locator('[data-cy="webhook-events"]')).toHaveText('Files: uploaded')
    await expect(secretField).toHaveValue('')
    expect(await page.content()).not.toContain(secret)

    await openMenu(page)
    await page.locator('[data-cy="btn-replace-secret"]').click()
    await page.locator('dialog[open] [data-confirm-ok]').click()
    await expect(page.locator('[data-cy="old-secret-works"]')).toBeVisible()
    await expect(secretField).toHaveValue(/^whsec_/)
    expect(await secretField.inputValue()).not.toBe(secret)
    await page.keyboard.press('Escape')
    await expect(secretField).toHaveValue('')

    await openMenu(page)
    await page.locator('[data-cy="btn-edit-webhook"]').click()
    await expect(url).toHaveValue(ADDRESS)
    await expect(page.getByRole('checkbox', { name: 'Uploaded' })).toBeChecked()
    await url.fill('http://localhost/hook')
    await save.click()
    await expect(page.locator('[data-cy="webhook-error"]')).toHaveText('The address must use https')
    await url.fill(`${ADDRESS}/files`)
    await page.getByRole('button', { name: 'Select all Folders' }).click()
    await save.click()
    await expect(row).toHaveAttribute('data-name', `${ADDRESS}/files`)
    await expect(row.locator('[data-cy="webhook-events"]')).toHaveText('Files: uploaded · Folders: all')

    for (const [action, result] of [['Turn off', 'Off'], ['Turn on', 'On']]) {
      await openMenu(page)
      await expect(page.locator('[data-cy="btn-toggle-webhook"]')).toHaveText(action)
      await page.locator('[data-cy="btn-toggle-webhook"]').click()
      await expect(state).toHaveText(result)
    }

    await page.goto(`/p/${slug}`)
    await uploadFile(page, 'report.txt', 'quarterly numbers')
    await page.goto(`/p/${slug}/webhooks`)
    await row.locator('[data-cy="btn-webhook-deliveries"]').click()
    const delivery = page.locator('[data-cy="delivery-row"][data-name="/report.txt"]')
    await page.request.post('/api/v1/admin/jobs/webhook_delivery/run')
    await expect(async () => {
      await page.reload()
      await expect(delivery.locator('[data-cy="delivery-result"]')).toContainText('Address is not allowed', { timeout: 1_000 })
    }).toPass({ timeout: 90_000 })
    await expect(delivery).toContainText('File uploaded')
    await expect(delivery.locator('[data-cy="btn-retry-delivery"]')).toHaveCount(0)

    // A delivery fails for good after a day of attempts.
    execFileSync('bun', ['--eval', `
      const db = new Bun.SQL(process.env.FILEMONK_TEST_DATABASE_URL ??
        'postgres://filemonk:devpassword@localhost:5432/filemonk?sslmode=disable')
      const rows = await db.unsafe(
        "UPDATE webhook_deliveries SET status = 'failed', next_attempt_at = NULL WHERE endpoint_id = $1 RETURNING id",
        [process.argv[1]],
      )
      if (rows.length !== 1) throw new Error('Expected one delivery in the test database')
      await db.close()
    `, page.url().split('/').pop() as string], { timeout: 5_000 })
    await page.reload()
    await expect(delivery.locator('[data-cy="delivery-result"]')).toContainText('Failed')
    await delivery.locator('[data-cy="btn-retry-delivery"]').click()
    await expect(delivery.locator('[data-cy="delivery-result"]')).toContainText('Waiting')

    await page.getByRole('link', { name: 'Webhooks', exact: true }).click()
    await openMenu(page)
    await page.locator('[data-cy="btn-delete-webhook"]').click()
    await expect(page.locator('dialog[open]').getByRole('heading')).toHaveText('Delete the webhook for localhost?')
    await page.locator('dialog[open] [data-confirm-ok]').click()
    await expect(row).toHaveCount(0)
    await expect(page.getByRole('heading', { name: 'No webhooks' })).toBeVisible()
  } finally {
    await deleteProject(page, slug)
  }
})
