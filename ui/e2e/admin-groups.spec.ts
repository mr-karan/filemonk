import { test, expect } from '@playwright/test'
import { login, OUTSIDER } from './helpers'

test.describe('Admin group membership', () => {
  for (const view of ['group dialog', 'team page']) {
    test(`finds and adds a member from the ${view}`, async ({ page }) => {
      await login(page)
      const name = `E2E Member Search ${Date.now()}`
      const created = await page.request.post('/api/v1/groups', { data: { name } })
      expect(created.ok(), await created.text()).toBeTruthy()
      const groupID = (await created.json()).data.id

      try {
        if (view === 'group dialog') {
          await page.goto('/admin/groups')
          const row = page.locator('[data-cy="group-row"]', { hasText: name })
          await row.locator('.row-actions > ot-dropdown > button').click()
          await page.getByRole('menuitem', { name: /manage members/i }).click()
        } else {
          await page.goto(`/admin/groups/${groupID}`)
        }

        const picker = view === 'group dialog' ? page.getByRole('dialog') : page
        await picker.getByRole('searchbox', { name: 'Search users' }).fill(OUTSIDER.email)
        const select = view === 'group dialog' ? picker.getByRole('combobox') : page.locator('[data-cy="add-member-select"]')
        const label = `${OUTSIDER.name} (${OUTSIDER.email})`
        await expect(select.getByRole('option', { name: label })).toBeAttached()
        await select.selectOption({ label })
        const add = view === 'group dialog' ? picker.getByRole('button', { name: 'Add', exact: true }) : page.locator('[data-cy="btn-add-member"]')
        await add.click()
        await expect(picker.locator('[data-cy="member-list"]')).toContainText(OUTSIDER.email)
      } finally {
        await page.request.delete(`/api/v1/groups/${groupID}`)
      }
    })
  }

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

  test('saving limits keeps the sizes nobody edited', async ({ page }) => {
    await login(page)
    const created = await page.request.post('/api/v1/groups', { data: { name: `E2E Small Limits ${Date.now()}` } })
    expect(created.ok(), await created.text()).toBeTruthy()
    const groupID = (await created.json()).data.id

    try {
      const limits = { storage_quota_bytes: 1500 * 1024 ** 2, max_file_size_bytes: 5 * 1024 ** 2, default_ttl_days: null }
      const stored = await page.request.put(`/api/v1/groups/${groupID}/limits`, { data: limits })
      expect(stored.ok(), await stored.text()).toBeTruthy()

      await page.goto(`/admin/groups/${groupID}`)
      await page.locator('[data-cy="btn-edit-limits"]').click()
      await expect(page.locator('[data-cy="limit-max-file"]')).toHaveValue('5')
      await expect(page.locator('[data-cy="limit-max-file-unit"]')).toHaveValue('MiB')

      const [request] = await Promise.all([
        page.waitForRequest((r) => r.method() === 'PUT' && r.url().endsWith(`/groups/${groupID}/limits`)),
        page.locator('[data-cy="btn-save-limits"]').click(),
      ])
      expect(request.postDataJSON()).toEqual(limits)
    } finally {
      await page.request.delete(`/api/v1/groups/${groupID}`)
    }
  })
})
