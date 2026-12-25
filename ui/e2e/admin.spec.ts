import { test, expect, type Page } from '@playwright/test'
import { login, createProject, deleteProject, uploadFile, TEST_USER } from './helpers'

test.describe('Admin projects & quotas', () => {
  test('lists projects with usage and sets a quota', async ({ page }) => {
    await login(page)
    const slug = await createProject(page, 'E2E Quota')

    await page.goto('/admin/projects')
    await expect(page.getByRole('heading', { name: /^Projects/, level: 1 })).toBeVisible()

    const row = page.locator(`tr[data-slug="${slug}"]`)
    await expect(row).toBeVisible()
    await expect(row.locator('[data-cy="usage"]')).toHaveText(/^\s*0 B\s*$/)

    await row.hover()
    await row.locator('[data-cy="btn-edit-storage"]').click()

    const dialog = page.locator('dialog[open]')
    await expect(dialog).toBeVisible()
    // Storage is selected once for the instance, never per project.
    await expect(dialog.locator('[data-cy="storage-backend"]')).toHaveCount(0)

    await dialog.locator('[data-cy="quota-value"]').fill('2')
    await dialog.locator('[data-cy="quota-unit"]').selectOption('GiB')
    await dialog.locator('[data-cy="btn-save-storage"]').click()

    // The page reloads with the quota reflected against usage.
    await expect(page.locator(`tr[data-slug="${slug}"] [data-cy="usage"]`))
      .toContainText('of 2 GB', { timeout: 15_000 })
    await expect(page.locator(`tr[data-slug="${slug}"] meter`)).toBeVisible()

    await deleteProject(page, slug)
  })

  test('orders projects by fraction of quota used on first load', async ({ page }) => {
    await login(page)
    const roomier = await createProject(page, 'A Headroom')
    const fuller = await createProject(page, 'Z Nearly Full')
    try {
      for (const [slug, quota] of [[roomier, 1000], [fuller, 20]]) {
        const result = await page.request.patch(`/api/v1/projects/${slug}`, { data: { storage_quota_bytes: quota } })
        expect(result.ok(), await result.text()).toBeTruthy()
        await page.goto(`/p/${slug}`)
        await uploadFile(page, 'data.txt', '1234567890')
      }

      await page.goto('/admin/projects')
      const rows = page.locator(`tr[data-slug="${roomier}"], tr[data-slug="${fuller}"]`)
      await expect(rows.first()).toHaveAttribute('data-slug', fuller)
    } finally {
      await deleteProject(page, roomier)
      await deleteProject(page, fuller)
    }
  })

  test('project creation does not expose a backend choice', async ({ page }) => {
    await login(page)
    // The project list is the root page, not /projects — which 404s.
    await page.goto('/')
    await page.locator('[data-cy="btn-new-project"]').click()

    const dialog = page.locator('dialog[open]')
    await expect(dialog).toBeVisible()
    await expect(dialog.getByText('Storage backend')).toHaveCount(0)
    await expect(dialog.locator('[data-cy="storage-backend"]')).toHaveCount(0)
  })

  test('deletes a project from the administration list', async ({ page }) => {
    await login(page)
    const slug = await createProject(page, 'E2E Project Deletion')

    await page.goto('/admin/projects')
    const row = page.locator(`tr[data-slug="${slug}"]`)
    await expect(row).toBeVisible()

    await row.locator('[data-cy="btn-delete-project"]').click()
    await page.locator('dialog[open] [data-confirm-ok]').click()
    await expect(row).toHaveCount(0, { timeout: 15_000 })
  })
})

test.describe('Admin roles', () => {
  test('shows the permissions granted by built-in roles', async ({ page }) => {
    await login(page)
    await page.goto('/admin/roles')

    const projectViewer = page.locator('[data-cy="project-role-row"]', { hasText: 'Viewer' })
    await projectViewer.locator('[data-cy="role-permissions"] summary').click()
    await expect(projectViewer.locator('[data-permission="project.read"]')).toContainText('View project')
    await expect(projectViewer.locator('[data-permission="file.download"]')).toContainText('Download files')
    await expect(projectViewer.locator('[data-permission="project.delete"]')).toHaveCount(0)

    const shareEditor = page.locator('[data-cy="share-role-row"]', { hasText: 'Editor' })
    await shareEditor.locator('[data-cy="role-permissions"] summary').click()
    await expect(shareEditor.locator('[data-permission="file.upload"]')).toContainText('Upload files')
    await expect(shareEditor.locator('[data-permission="file.delete"]')).toContainText('Delete files')
  })
})

test.describe('Project members', () => {
  test('adds, re-roles and removes a member', async ({ page }) => {
    await login(page)
    const slug = await createProject(page, 'E2E Members')

    await page.goto(`/p/${slug}`)
    await page.click('[data-cy="btn-project-menu"]')
    await page.click('[data-cy="btn-members"]')

    const dialog = page.locator('dialog[open]')
    // The owner is listed without editable controls.
    await expect(dialog.locator('[data-cy="member-row"]')).toHaveCount(1)
    await expect(dialog.locator('[data-cy="member-row"]').first()).toContainText('Owner')

    await dialog.locator('[data-cy="member-email"]').fill('sam@example.com')
    await dialog.locator('[data-cy="member-new-role"]').selectOption({ label: 'Viewer' })
    await dialog.locator('[data-cy="btn-add-member"]').click()

    const added = dialog.locator('[data-cy="member-row"]', { hasText: 'sam@example.com' })
    await expect(added).toBeVisible()

    await added.locator('[data-cy="member-role"]').selectOption({ label: 'Editor' })
    await expect(added.locator('[data-cy="member-role"] option:checked')).toHaveText('Editor')

    await added.locator('[data-cy="btn-remove-member"]').click()
    await page.locator('dialog[open] [data-confirm-ok]').click()
    await expect(dialog.locator('[data-cy="member-row"]')).toHaveCount(1)

    await deleteProject(page, slug)
  })
})

test.describe('User invitations', () => {
  test('creates a user, shows the token once, reissues, and redeems', async ({ page }) => {
    await login(page)
    await page.goto('/admin/users')

    const stamp = Date.now()
    const email = `e2e-invitee-${stamp}@example.com`

    await page.click('[data-cy="btn-invite-user"]')
    await page.fill('[data-cy="invite-name"]', 'E2E Invitee')
    await page.fill('[data-cy="invite-email"]', email)
    await page.click('[data-cy="btn-create-user"]')

    // The link carries a one-time token, so this dialog is its only showing.
    const tokenField = page.locator('[data-cy="invite-link"]')
    await expect(tokenField).toBeVisible({ timeout: 15_000 })
    expect(await tokenField.inputValue()).toMatch(/\/invite#fm_inv_/)
    await expect(page.locator('[data-cy="btn-copy-link"]')).toBeVisible()

    // Escape must clear the one-time token and refresh exactly like Done.
    await Promise.all([
      page.waitForNavigation({ waitUntil: 'load' }),
      page.keyboard.press('Escape'),
    ])

    // After the reload the new account is listed as awaiting redemption, and
    // the token is nowhere on the page.
    const row = page.locator(`tr:has-text("${email}")`)
    await expect(row).toBeVisible({ timeout: 15_000 })
    await expect(row.locator('[data-cy="badge-invited"]')).toBeVisible()
    expect(await tokenField.inputValue()).not.toContain('fm_inv_')

    // Reissue produces a fresh token for the same account.
    await row.hover()
    await row.locator('.row-actions > ot-dropdown > button').click()
    await page.locator('[data-cy="btn-reissue-invite"]:visible').click()
    await page.locator('dialog[open] [data-confirm-ok]').click()

    await expect(tokenField).toBeVisible({ timeout: 15_000 })
    const reissued = await tokenField.inputValue()
    expect(reissued).toMatch(/\/invite#fm_inv_/)
    await Promise.all([
      page.waitForNavigation({ waitUntil: 'load' }),
      page.click('[data-cy="btn-token-done"]'),
    ])

    // Redemption establishes the browser session immediately; onboarding
    // must not ask for the password a second time.
    await page.request.post('/api/v1/auth/logout').catch(() => {})
    await page.context().clearCookies()

    await page.goto(reissued)
    await page.fill('[data-cy="redeem-password"]', 'e2e-devpass-123')
    await page.fill('[data-cy="redeem-confirm"]', 'e2e-devpass-123')
    await page.click('[data-cy="btn-redeem"]')
    await expect(page).toHaveURL('/', { timeout: 15_000 })
    await expect(page.locator('[data-cy="user-menu"]')).toBeVisible()

    // Clean up: back as the admin, delete the account.
    await page.context().clearCookies()
    await login(page)
    const users = await (await page.request.get(`/api/v1/users?limit=100`)).json()
    const created = users.data.data.find((u: { email: string }) => u.email === email)
    expect(created).toBeTruthy()
    await page.request.delete(`/api/v1/users/${created.id}`)
  })

  test('changes a user role and deletes the account', async ({ page }) => {
    await login(page)
    const stamp = Date.now()
    const name = 'E2E Role Target'
    const email = `e2e-role-target-${stamp}@example.com`
    const created = await page.request.post('/api/v1/users', {
      data: { name, email, is_admin: false },
    })
    expect(created.ok(), `failed to create user: ${await created.text()}`).toBeTruthy()

    await page.goto('/admin/users')
    const row = page.locator('[data-cy="user-row"]', { hasText: email })
    await expect(row).toBeVisible()

    await row.locator('.row-actions > ot-dropdown > button').click()
    await row.locator('[data-cy="btn-change-role"]').click()
    await page.locator('dialog[open] [data-confirm-ok]').click()
    await expect(row.locator('[data-role="admin"]')).toHaveText(/Admin/, { timeout: 15_000 })

    await row.locator('.row-actions > ot-dropdown > button').click()
    await row.locator('[data-cy="btn-change-role"]').click()
    await page.locator('dialog[open] [data-confirm-ok]').click()
    await expect(row.locator('[data-role="admin"]')).toHaveCount(0, { timeout: 15_000 })

    await row.locator('.row-actions > ot-dropdown > button').click()
    await row.locator('[data-cy="btn-delete-user"]').click()
    await page.locator('dialog[open] [data-confirm-ok]').click()
    await expect(row).toHaveCount(0, { timeout: 15_000 })
  })
})

test.describe('User management', () => {
  test('changes the groups a user belongs to', async ({ page }) => {
    await login(page)
    const stamp = Date.now()
    const email = `e2e-groups-${stamp}@example.com`
    const groupName = `E2E Group ${stamp}`
    const user = (await (await page.request.post('/api/v1/users', {
      data: { name: 'E2E Grouped', email, is_admin: false },
    })).json()).data.user
    const group = (await (await page.request.post('/api/v1/groups', { data: { name: groupName } })).json()).data

    try {
      await page.goto('/admin/users')
      await page.locator('[data-cy="tab-invited"]').click()
      await expect(page).toHaveURL(/status=invited/)
      const row = page.locator('[data-cy="user-row"]', { hasText: email })
      const option = page.locator(`[data-cy="group-option"][data-name="${groupName}"]`)
      const openGroups = async () => {
        await row.locator('.row-actions > ot-dropdown > button').click()
        await row.locator('[data-cy="btn-edit-groups"]').click()
      }

      await openGroups()
      await option.check()
      await page.locator('[data-cy="btn-save-groups"]').click()
      await expect(row.locator('[data-cy="user-groups"]')).toHaveText(groupName, { timeout: 15_000 })

      await openGroups()
      await expect(option).toBeChecked()
      await option.uncheck()
      await page.locator('[data-cy="btn-save-groups"]').click()
      await expect(row.locator('[data-cy="user-groups"]')).toHaveText('', { timeout: 15_000 })
    } finally {
      await page.request.delete(`/api/v1/users/${user.id}`)
      await page.request.delete(`/api/v1/groups/${group.id}`)
    }
  })
})

test.describe('Audit log', () => {
  test('filters survive the URL and feed the export link', async ({ page }) => {
    await login(page)
    const project = `E2E Audit ${Date.now()}`
    const slug = await createProject(page, project)
    await page.goto(`/p/${slug}`)
    await uploadFile(page, 'audit-source.txt', 'audited')
    await deleteProject(page, slug)

    await page.goto('/admin/audit')

    await page.selectOption('#audit-action', 'file')
    await page.click('[data-cy="audit-filters"] button[type="submit"]')

    await expect(page).toHaveURL(/action=file/)
    const upload = page.locator('[data-cy="audit-row"][data-action="file.upload"]', { hasText: project })
    // Audit persistence is asynchronous, so wait for this test's upload to arrive.
    await expect(async () => {
      await page.reload()
      expect(await upload.count()).toBe(1)
    }).toPass({ timeout: 5_000 })
    // Every visible action belongs to the filtered family.
    const actions = page.locator('[data-cy="audit-row"]')
    const count = await actions.count()
    expect(count).toBeGreaterThan(0)
    for (let i = 0; i < Math.min(count, 10); i += 1) {
      await expect(actions.nth(i)).toHaveAttribute('data-action', /^file\./)
    }

    // The export carries the same filter.
    await expect(page.locator('a:has-text("Export CSV")')).toHaveAttribute('href', /action=file/)

    // Text search narrows further and clears back to everything.
    await page.fill('#audit-q', TEST_USER.email)
    await page.click('[data-cy="audit-filters"] button[type="submit"]')
    await expect(page).toHaveURL(new RegExp(`q=${encodeURIComponent(TEST_USER.email)}`))
    await expect(upload).toContainText(TEST_USER.email)

    // A search with no hits renders the empty state, not an error.
    await page.fill('#audit-q', `nothing-matches-${Date.now()}`)
    await page.click('[data-cy="audit-filters"] button[type="submit"]')
    await expect(page.getByRole('heading', { name: /no matching events/i })).toBeVisible()

    await page.click('a:has-text("Clear")')
    await expect(page).toHaveURL(/\/admin\/audit$/)
  })
})

test.describe('Admin pages render', () => {
  test('projects and settings pages render with the shared nav', async ({ page }) => {
    await login(page)

    for (const [path, heading] of [
      ['/admin/projects', 'Projects'],
      ['/admin/settings', 'Settings'],
      ['/admin/audit', 'Audit log'],
    ]) {
      await page.goto(path)
      await expect(page.getByRole('heading', { name: heading, level: 1 })).toBeVisible()
      // Scoped to the admin row: Settings renders a second row of its own, so
      // an unscoped selector matches two elements and resolves to neither.
      await expect(
        page.locator('.subnav:not([data-level="2"]) [aria-current="page"]'),
      ).toBeVisible()
    }
  })

  test('settings is a section, and every tab in it renders', async ({ page }) => {
    await login(page)

    // The bare path is a redirect, so a link to it still lands somewhere.
    await page.goto('/admin/settings')
    await expect(page).toHaveURL(/\/admin\/settings\/files$/)

    for (const [slug, marker] of [
      ['files', 'max-file-size'],
      ['sharing', 'share-enabled'],
      ['accounts', 'allowlist-section'],
      ['storage', 'settingsnav-storage'],
      ['mail', 'smtp-section'],
      ['system', 'system-section'],
    ]) {
      await page.goto(`/admin/settings/${slug}`)

      // The Settings tab in the admin row stays lit on every page inside it.
      await expect(
        page.locator('.subnav:not([data-level="2"]) [data-cy="subnav-settings"][aria-current="page"]'),
      ).toBeVisible()
      // And exactly one tab in the settings row is current.
      await expect(
        page.locator(`.subnav[data-level="2"] [data-cy="settingsnav-${slug}"][aria-current="page"]`),
      ).toBeVisible()
      await expect(page.locator(`[data-cy="${marker}"]`).first()).toBeVisible()
    }
  })

  // Saving is a fetch, and reloading straight after it cancels the request in
  // flight — so "save then reload then assert" passed or failed depending on
  // timing. Wait for the write to land.
  const saveSettings = async (page: Page) => {
    await Promise.all([
      page.waitForResponse(
        (r) => r.url().includes('/api/v1/admin/settings')
          && r.request().method() === 'PUT'
          && r.ok(),
      ),
      page.click('[data-cy="btn-save-settings"]'),
    ])
  }

  test('files settings save when the maximum file size is not a round number of GiB', async ({ page }) => {
    await login(page)
    const settings = '/api/v1/admin/settings'
    const original = (await (await page.request.get(settings)).json()).data
    const maxFileSize = 100 * 1024 ** 2
    const stored = await page.request.put(settings, { data: { max_file_size_bytes: maxFileSize } })
    expect(stored.ok(), await stored.text()).toBeTruthy()

    try {
      await page.goto('/admin/settings/files')
      await expect(page.locator('[data-cy="max-file-size"]')).toHaveValue('100')
      await expect(page.locator('[data-cy="max-file-size-unit"]')).toHaveValue('MiB')

      await page.locator('[data-cy="trash-retention"]').fill(String(original.trash_retention_days + 1))
      await saveSettings(page)
      const saved = (await (await page.request.get(settings)).json()).data
      expect(saved.max_file_size_bytes).toBe(maxFileSize)
    } finally {
      await page.request.put(settings, {
        data: { max_file_size_bytes: original.max_file_size_bytes, trash_retention_days: original.trash_retention_days },
      })
    }
  })

  test('the email domain allowlist can be edited', async ({ page }) => {
    await login(page)

    // Put the instance in a known state first, the way the sharing tests do.
    // This test writes a setting the whole suite depends on, so it cannot
    // start from "whatever the last run left behind".
    await page.request.put('/api/v1/admin/settings', {
      data: { allowed_email_domains: [] },
    })

    await page.goto('/admin/settings/accounts')

    // Empty is the default, and it says so rather than looking like a
    // restriction that is quietly not working.
    await expect(page.locator('[data-cy="allowlist-empty"]')).toBeVisible()

    // Typed as a full address, on purpose: that is what people reach for, and
    // the domain is what the check actually compares.
    await page.locator('[data-cy="allowlist-input"] input').fill('Someone@Added-By-Test.example')
    await page.locator('[data-cy="allowlist-input"] input').press('Enter')
    await expect(page.locator('[data-cy="allowlist-empty"]')).toBeHidden()

    await saveSettings(page)

    // The server normalises — address to domain, and lowercased — and the tags
    // on screen are replaced with what was stored rather than what was typed.
    await expect(page.locator('[data-cy="allowlist-input"]')).toContainText('added-by-test.example')
    await expect(page.locator('[data-cy="allowlist-input"]')).not.toContainText('Someone@')

    await page.reload()
    await expect(page.locator('[data-cy="allowlist-input"]')).toContainText('added-by-test.example')

    // Put it back: every later test that creates an account on another domain
    // depends on there being no restriction.
    await page.request.put('/api/v1/admin/settings', {
      data: { allowed_email_domains: [] },
    })
    await page.reload()
    await expect(page.locator('[data-cy="allowlist-empty"]')).toBeVisible()
  })

  test('the sign-up rules can be edited', async ({ page }) => {
    await login(page)
    const clear = { registration_email_domains: [], registration_requires_approval: false }
    await page.request.put('/api/v1/admin/settings', { data: clear })

    try {
      await page.goto('/admin/settings/accounts')
      await page.locator('[data-cy="signup-approval-toggle"]').check()
      await page.locator('[data-cy="signup-domains-input"] input').fill('Someone@Signup-Test.example')
      await page.locator('[data-cy="signup-domains-input"] input').press('Enter')
      await saveSettings(page)
      await expect(page.locator('[data-cy="signup-domains-input"]')).not.toContainText('Someone@')

      await page.reload()
      await expect(page.locator('[data-cy="signup-approval-toggle"]')).toBeChecked()
      await expect(page.locator('[data-cy="signup-domains-input"]')).toContainText('signup-test.example')
    } finally {
      await page.request.put('/api/v1/admin/settings', { data: clear })
    }
  })

  test('password sign-in cannot be turned off without an identity provider', async ({ page }) => {
    await login(page)
    await page.goto('/admin/settings/accounts')

    const section = page.locator('[data-cy="signin-section"]')
    await expect(section).toBeVisible()
    await expect(section).toContainText(/None set up/)
    await expect(page.locator('[data-cy="password-login-toggle"]')).toBeDisabled()
  })

  test.afterAll(async ({ browser }) => {
    // Leave no restriction behind, or every later test that creates an account
    // on another domain fails for a reason it cannot see.
    const page = await browser.newPage()
    await login(page)
    await page.request.put('/api/v1/admin/settings', {
      data: { allowed_email_domains: [] },
    })
    await page.close()
  })
})
