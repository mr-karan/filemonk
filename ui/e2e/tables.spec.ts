import { test, expect } from '@playwright/test'
import { login, createProject, deleteProject, uploadFile, OUTSIDER, TEST_USER } from './helpers'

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

    const header = page.getByRole('columnheader').filter({ has: page.getByRole('button', { name: 'User', exact: true }) })
    const rows = page.getByRole('row')
    const admin = rows.filter({ has: page.getByText(TEST_USER.email, { exact: true }) })
    const outsider = rows.filter({ has: page.getByText(OUTSIDER.email, { exact: true }) })
    const adminName = await admin.locator('.entry-name').innerText()
    const names = admin.or(outsider).locator('.entry-name')

    await expect(names).toHaveText([adminName, OUTSIDER.name])
    await expect(header).toHaveAttribute('aria-sort', 'ascending')

    await header.getByRole('button').click()
    await expect(header).toHaveAttribute('aria-sort', 'descending')
    await expect(names).toHaveText([OUTSIDER.name, adminName])
  })

  test('keeps accounts that never signed in at the bottom either way', async ({ page }) => {
    await login(page)
    const email = `e2e-never-signed-${Date.now()}@example.com`
    const created = await page.request.post('/api/v1/users', {
      data: { name: 'Never Signed In', email, is_admin: false },
    })
    expect(created.ok(), await created.text()).toBeTruthy()
    const userID = (await created.json()).data.user.id

    try {
      await page.goto('/admin/users')

      const signed = page.getByRole('button', { name: 'Last signed in' })
      const rows = page.getByRole('row').filter({
        has: page.getByText(TEST_USER.email, { exact: true }).or(page.getByText(email, { exact: true })),
      })
      await expect(rows.filter({ hasText: email }).getByRole('cell', { name: 'Never', exact: true })).toBeVisible()

      for (const direction of ['ascending', 'descending']) {
        await signed.click()
        await expect(page.getByRole('columnheader').filter({ has: signed })).toHaveAttribute('aria-sort', direction)
        await expect(rows.locator('.entry-meta')).toHaveText([TEST_USER.email, email])
      }
    } finally {
      await page.request.delete(`/api/v1/users/${userID}`)
    }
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

    const entries = page.getByRole('row').locator('[data-cy="folder-link"], [data-cy="file-link"]')
    for (const name of ['Name', 'Size', 'Modified']) {
      const header = page.getByRole('button', { name, exact: true })
      await header.click()
      await expect(entries).toHaveText(['zzz-folder', 'aaa-file.txt'])
      await header.click()
      await expect(entries).toHaveText(['zzz-folder', 'aaa-file.txt'])
    }

    await deleteProject(page, slug)
  })
})

test('pages a large folder in the project and behind a public link', async ({ page }) => {
  test.setTimeout(90_000)
  await login(page)
  const slug = await createProject(page, 'E2E Large Folder')
  const api = `/api/v1/projects/${slug}`
  const createFolder = async (name: string, parent_id?: string) => {
    const created = await page.request.post(`${api}/folders`, { data: { name, parent_id } })
    expect(created.ok(), await created.text()).toBeTruthy()
    return (await created.json()).data.id
  }

  try {
    // Page two holds item-201 and, because files follow folders, taken.txt.
    const shared = await createFolder('Shared')
    const large = await createFolder('Large', shared)
    for (let i = 1; i <= 201; i++) await createFolder(`item-${i}`, large)
    const uploaded = await page.request.post(`${api}/files`, {
      multipart: { folder_id: large, file: { name: 'taken.txt', mimeType: 'text/plain', buffer: Buffer.from('theirs') } },
    })
    expect(uploaded.status(), await uploaded.text()).toBe(201)
    const rows = page.locator('[data-cy="entry-row"]')
    const rename = async (from: string, to: string) => {
      await page.locator(`tr[data-name="${from}"] .row-actions > ot-dropdown > button`).click()
      await page.getByRole('menuitem', { name: 'Rename' }).click()
      await page.locator('[data-cy="rename-name"]').fill(to)
      await page.getByRole('button', { name: 'Rename', exact: true }).click()
    }

    await page.goto(`/p/${slug}/folders/${large}`)
    await expect(rows).toHaveCount(200)

    // Names on another page are still taken.
    await page.locator('[data-cy="upload-input"]').setInputFiles({ name: 'taken.txt', mimeType: 'text/plain', buffer: Buffer.from('mine') })
    await expect(page.locator('[data-cy="conflict-dialog"]')).toContainText('“taken.txt” already exists')
    await page.locator('[data-cy="conflict-cancel"]').click()
    await rename('item-1', 'item-201')
    await expect(page.locator('.toast-container output')).toBeVisible()
    await page.getByRole('button', { name: 'Cancel', exact: true }).click()
    await expect(page.locator('tr[data-name="item-1"]')).toBeVisible()

    await page.getByRole('checkbox', { name: 'Select all on this page' }).check()
    await expect(page.locator('[data-cy="selection-toolbar"]')).toContainText('200 selected on this page')

    await page.locator('[data-cy="next"]').click()
    await expect(rows).toHaveCount(2)
    await rename('item-201', 'item-202')
    await expect(page.locator('tr[data-name="item-202"]')).toBeVisible()
    await expect(page).toHaveURL(/page=2/)

    await page.getByRole('link', { name: 'Name', exact: true }).click()
    await expect(page.getByRole('columnheader', { name: 'Name' })).toHaveAttribute('aria-sort', 'descending')
    await expect(rows.first()).toHaveAttribute('data-name', 'item-202')

    const link = await page.request.post(`${api}/share-links`, { data: { resource_type: 'folder', resource_id: shared } })
    expect(link.ok(), await link.text()).toBeTruthy()
    await page.goto(`/s/${(await link.json()).data.token}`)
    await page.locator('[data-cy="folder-link"]').click()
    await expect(rows).toHaveCount(200)

    await page.route('**/contents?*page=2*', route => route.abort(), { times: 1 })
    await page.locator('[data-cy="next"]').click()
    await expect(page.locator('.toast-container output')).toBeVisible()
    await expect(rows).toHaveCount(200)
    await page.locator('[data-cy="next"]').click()
    await expect(rows).toHaveCount(2)
    await page.locator('[data-cy="previous"]').click()
    await expect(rows).toHaveCount(200)

    // Emptying the last page leaves the one before it.
    await page.goto(`/p/${slug}/folders/${large}?page=2`)
    await page.getByRole('checkbox', { name: 'Select all on this page' }).check()
    await page.locator('[data-cy="btn-bulk-delete"]').click()
    await page.locator('dialog[open] [data-confirm-ok]').click()
    await expect(rows).toHaveCount(200)
    await expect(page.locator('.pagination')).toHaveCount(0)
  } finally {
    await deleteProject(page, slug)
  }
})

test.describe('Table filtering', () => {
  test('filters the user list as you type and reports no matches', async ({ page }) => {
    await login(page)
    await page.goto('/admin/users')

    const rows = page.locator('tr[data-cy="user-row"]:visible')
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

    const emails = page.locator('tr[data-cy="user-row"]:visible .entry-meta')
    const search = page.getByRole('searchbox', { name: 'Search users' })
    const [first, last] = OUTSIDER.name.split(' ')

    for (const query of [OUTSIDER.email.slice(1), `${last.toUpperCase()} ${first}`, `${first} ${last}`]) {
      await search.fill(query)
      await expect(emails).toHaveText([OUTSIDER.email])
    }
    await search.fill(`${first} no-match`)
    await expect(emails).toHaveCount(0)
  })

  test('narrows the user list by type', async ({ page }) => {
    await login(page)
    await page.goto('/admin/users')

    const rows = page.locator('tr[data-cy="user-row"]:visible')
    const all = await rows.count()

    const facet = page.getByRole('combobox', { name: 'Filter by type' })
    await expect(rows.getByText(OUTSIDER.email, { exact: true })).toBeVisible()
    await facet.selectOption({ label: 'Admins' })
    await expect(rows.getByText(TEST_USER.email, { exact: true })).toBeVisible()
    await expect(rows.getByText(OUTSIDER.email, { exact: true })).toBeHidden()

    await facet.selectOption({ label: 'All types' })
    await expect(rows).toHaveCount(all)
  })

  test('keeps a submitted search when the type changes', async ({ page }) => {
    await login(page)
    await page.goto(`/admin/users?q=${encodeURIComponent(OUTSIDER.email)}`)

    const rows = page.locator('tr[data-cy="user-row"]:visible')
    await expect(page.getByRole('searchbox', { name: 'Search users' })).toHaveValue(OUTSIDER.email)
    await page.getByRole('combobox', { name: 'Filter by type' }).selectOption({ label: 'Members' })

    await expect(page).toHaveURL(/type=member/)
    await expect(rows.locator('.entry-meta')).toHaveText([OUTSIDER.email])
  })

  test('select all takes only the rows a filter shows', async ({ page }) => {
    // Trash is the page that has both checkboxes and a filter, so it is where
    // the two can disagree. A bulk action must never reach a row nobody can see.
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
    const rows = page.locator('tr[data-cy="trash-row"]:visible')
    await expect(rows).toHaveCount(2)

    const selectAll = page.getByRole('checkbox', { name: 'Select all trash items' })
    await selectAll.check()
    await expect(page.locator('[role="status"]')).toContainText('2 selected')
    await selectAll.uncheck()

    await page.locator('[data-cy="trash-filter"]').fill('keep-me')
    await expect(rows).toHaveCount(1)
    await selectAll.check()
    await expect(page.getByRole('checkbox', { name: 'Select keep-me.txt' })).toBeChecked()
    await expect(page.getByRole('status')).toContainText('1 selected')
    await page.getByRole('button', { name: 'Restore', exact: true }).click()
    await expect(page.getByRole('checkbox', { name: 'Select keep-me.txt' })).toHaveCount(0)
    await page.getByRole('link', { name: 'Back to files' }).click()
    await expect(page.getByRole('link', { name: 'keep-me.txt' })).toBeVisible()
    await expect(page.getByRole('link', { name: 'hide-me.txt' })).toHaveCount(0)

    await deleteProject(page, slug)
  })
})
