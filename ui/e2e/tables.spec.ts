import { test, expect, type Page } from '@playwright/test'
import { login, createProject, deleteProject, uploadFile } from './helpers'

// Sorting and filtering are client-side: the component reorders and hides rows
// that are already in the DOM. These tests assert the parts that unit tests on
// the comparator cannot reach, namely that the wiring reaches the right rows
// and that a filter and a selection cannot disagree.

const visibleNames = (page: Page, rowSelector: string) =>
  page.$$eval(
    `${rowSelector}:not([hidden])`,
    (rows) => rows.map((r) => (r as HTMLElement).dataset.name ?? ''),
  )

test.describe('Table sorting', () => {
  test('sorts access tokens by name in both directions', async ({ page }) => {
    await login(page)
    const prefix = `e2e-token-sort-${Date.now()}`
    const names = [`${prefix}-A`, `${prefix}-Z`]
    const ids: string[] = []

    try {
      for (const name of names) {
        const created = await page.request.post('/api/v1/tokens', { data: { name } })
        expect(created.ok()).toBeTruthy()
        ids.push((await created.json()).data.pat.id)
      }

      await page.goto('/tokens')
      const rows = page.locator('[data-cy="token-row"]', { hasText: prefix }).locator('.entry-name')
      const header = page.getByRole('button', { name: 'Name', exact: true })
      await expect(rows).toHaveText([...names].reverse())

      await header.click()
      await expect(rows).toHaveText(names)
      await header.click()
      await expect(rows).toHaveText([...names].reverse())
    } finally {
      for (const id of ids) await page.request.delete(`/api/v1/tokens/${id}`)
    }
  })

  test('sorts the user list by name in both directions', async ({ page }) => {
    await login(page)
    await page.goto('/admin/users')

    const header = page.locator('th button[data-sort="name"]')
    await expect(header).toBeVisible()

    // The page loads sorted by name ascending.
    const asc = await visibleNames(page, 'tr[data-cy="user-row"]')
    expect(asc.length).toBeGreaterThan(1)
    expect(asc).toEqual([...asc].sort((a, b) => a.localeCompare(b, undefined, { sensitivity: 'base' })))
    await expect(page.locator('th:has(button[data-sort="name"])')).toHaveAttribute('aria-sort', 'ascending')

    await header.click()
    await expect(page.locator('th:has(button[data-sort="name"])')).toHaveAttribute('aria-sort', 'descending')
    expect(await visibleNames(page, 'tr[data-cy="user-row"]')).toEqual([...asc].reverse())
  })

  test('keeps accounts that never signed in at the bottom either way', async ({ page }) => {
    await login(page)
    const email = `e2e-never-signed-${Date.now()}@example.com`
    const created = await page.request.post('/api/v1/users', {
      data: { name: 'Never Signed In', email, is_admin: false },
    })
    expect(created.ok(), await created.text()).toBeTruthy()
    const userID = (await created.json()).data.user.id

    await page.goto('/admin/users')

    const signed = page.locator('th button[data-sort="signed"]')
    const keys = async () =>
      page.$$eval('tr[data-cy="user-row"]:not([hidden])', (rows) =>
        rows.map((r) => (r as HTMLElement).dataset.signed ?? ''),
      )

    // Ascending, then descending. A blank is absent rather than small, so it
    // belongs last in both. Negating the comparator used to float every
    // never-signed-in account to the top.
    await signed.click()
    const asc = await keys()
    expect(asc.filter(Boolean).length).toBeGreaterThan(0)
    expect(asc.indexOf('')).toBe(asc.filter(Boolean).length)

    await signed.click()
    const desc = await keys()
    expect(desc.indexOf('')).toBe(desc.filter(Boolean).length)

    await page.request.delete(`/api/v1/users/${userID}`)
  })

  test('keeps folders above files however the browser is sorted', async ({ page }) => {
    await login(page)
    const slug = await createProject(page, 'E2E Sort')
    await page.goto(`/p/${slug}`)

    // A folder named last alphabetically and with no size, so both a name
    // sort and a size sort would move it if grouping were not applied.
    await page.locator('[data-cy="btn-new-folder"]').click()
    await page.locator('[data-cy="folder-name"]').fill('zzz-folder')
    await page.locator('[data-cy="btn-create-folder"]').click()
    await expect(page.locator('[data-cy="folder-link"]')).toBeVisible({ timeout: 15_000 })

    await uploadFile(page, 'aaa-file.txt', 'x')

    const groups = async () =>
      page.$$eval('tr[data-cy="entry-row"]:not([hidden])', (rows) =>
        rows.map((r) => (r as HTMLElement).dataset.group ?? ''),
      )

    for (const key of ['name', 'size', 'modified']) {
      const header = page.locator(`th button[data-sort="${key}"]`)
      await header.click()
      expect(await groups()).toEqual(['0', '1'])
      await header.click()
      expect(await groups()).toEqual(['0', '1'])
    }

    await deleteProject(page, slug)
  })
})

test.describe('Table filtering', () => {
  test('filters the user list as you type and reports no matches', async ({ page }) => {
    await login(page)
    await page.goto('/admin/users')

    const rows = page.locator('tr[data-cy="user-row"]:not([hidden])')
    const before = await rows.count()
    expect(before).toBeGreaterThan(1)

    const search = page.locator('[data-cy="search"]')
    // The filter is local, so nothing navigates: the URL must not gain ?q=.
    const url = page.url()
    await search.fill('sam')
    await expect(rows).toHaveCount(1)
    expect(page.url()).toBe(url)
    // The heading keeps the instance total, so the match count has to say how
    // much of it is on screen or the two contradict each other.
    await expect(page.locator('[data-cy="match-count"]')).toHaveText(`1 of ${before}`)

    await search.fill('definitely-nobody')
    await expect(rows).toHaveCount(0)
    await expect(page.locator('.table-no-matches')).toBeVisible()

    await page.locator('.table-no-matches').getByRole('button', { name: 'Clear' }).click()
    await expect(rows).toHaveCount(before)
    await expect(page.locator('.table-no-matches')).toBeHidden()
    await expect(page.locator('[data-cy="match-count"]')).toBeHidden()
  })

  test('matches an email fragment and every token in any order', async ({ page }) => {
    await login(page)
    await page.goto('/admin/users')

    const rows = page.locator('tr[data-cy="user-row"]:not([hidden])')
    const search = page.locator('[data-cy="search"]')

    await search.fill('sam@example.com')
    await expect(rows).toHaveCount(1)

    await search.fill('carter sam')
    await expect(rows).toHaveCount(1)

    await search.fill('sam carter')
    await expect(rows).toHaveCount(1)
  })

  test('narrows the user list by type', async ({ page }) => {
    await login(page)
    await page.goto('/admin/users')

    const rows = page.locator('tr[data-cy="user-row"]:not([hidden])')
    const all = await rows.count()

    await page.locator('[data-cy="facet-type"]').selectOption('admin')
    const admins = await rows.count()
    expect(admins).toBeGreaterThan(0)
    expect(admins).toBeLessThan(all)
    for (const t of await page.$$eval('tr[data-cy="user-row"]:not([hidden])', (r) =>
      r.map((x) => (x as HTMLElement).dataset.type),
    )) {
      expect(t).toBe('admin')
    }

    await page.locator('[data-cy="facet-type"]').selectOption('')
    await expect(rows).toHaveCount(all)
  })

  test('a filtered-out row cannot stay selected', async ({ page }) => {
    // Trash is the page that has both checkboxes and a filter, so it is where
    // the two can disagree. A bulk action must never reach a row nobody can
    // see, which is why hiding a row also unchecks it.
    await login(page)
    const slug = await createProject(page, 'E2E Filter Select')
    await page.goto(`/p/${slug}`)

    await uploadFile(page, 'keep-me.txt', 'a')
    await uploadFile(page, 'hide-me.txt', 'b')
    await expect(page.locator('[data-cy="file-link"]')).toHaveCount(2, { timeout: 30_000 })

    for (const name of ['keep-me.txt', 'hide-me.txt']) {
      await page.locator(`tr[data-name="${name}"] .row-actions > ot-dropdown > button`).click()
      await page.locator(`tr[data-name="${name}"] [data-cy="btn-delete"]`).click()
      await page.locator('dialog[open] [data-confirm-ok]').click()
      await expect(page.locator(`tr[data-name="${name}"]`)).toHaveCount(0, { timeout: 15_000 })
    }

    await page.goto(`/p/${slug}/trash`)
    const rows = page.locator('tr[data-cy="trash-row"]:not([hidden])')
    await expect(rows).toHaveCount(2)

    await page.locator('thead input[type="checkbox"]').check()
    await expect(page.locator('[role="status"]')).toContainText('2 selected')

    // Filtering to one row must drop the other from the selection.
    await page.locator('[data-cy="trash-filter"]').fill('keep-me')
    await expect(rows).toHaveCount(1)
    await expect(page.locator('[role="status"]')).toContainText('1 selected')
    expect(await page.locator('tbody input[name="id"]:checked').count()).toBe(1)

    // And "select all" under a filter means these, not all of them.
    await page.locator('thead input[type="checkbox"]').uncheck()
    await page.locator('thead input[type="checkbox"]').check()
    expect(await page.locator('tbody input[name="id"]:checked').count()).toBe(1)

    await deleteProject(page, slug)
  })
})
