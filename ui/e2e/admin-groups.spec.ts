import { test, expect } from '@playwright/test'
import { login, OUTSIDER } from './helpers'

test.describe('Admin group membership', () => {
  test('Manage members refreshes state when opened', async ({ page }) => {
    await login(page)
    const name = `E2E Fresh Group ${Date.now()}`
    let groupID = ''

    try {
      const created = await page.request.post('/api/v1/groups', { data: { name } })
      expect(created.ok(), await created.text()).toBeTruthy()
      groupID = (await created.json()).data.id

      // Render the stale, memberless SSR row first, then change the group
      // behind the page before opening its member dialog.
      await page.goto('/admin/groups')
      const users = await page.request.get(`/api/v1/users/search?q=${encodeURIComponent(OUTSIDER.email)}&limit=10`)
      expect(users.ok(), await users.text()).toBeTruthy()
      const user = (await users.json()).data.data.find(
        (candidate: { email: string }) => candidate.email === OUTSIDER.email,
      )
      if (!user) throw new Error(`test user ${OUTSIDER.email} was not found`)

      const added = await page.request.post(`/api/v1/groups/${groupID}/members`, {
        data: { user_id: user.id },
      })
      expect(added.ok(), await added.text()).toBeTruthy()

      const row = page.locator('[data-cy="group-row"]', { hasText: name })
      await row.locator('.row-actions > ot-dropdown > button').click()
      await page.getByRole('menuitem', { name: /manage members/i }).click()

      await expect(page.locator('[data-cy="member-list"]')).toContainText(OUTSIDER.email, { timeout: 15_000 })
    } finally {
      if (groupID) await page.request.delete(`/api/v1/groups/${groupID}`)
    }
  })
})
