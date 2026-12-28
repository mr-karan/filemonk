import { test, expect } from '@playwright/test'
import { login, createProject, deleteProject } from './helpers'

test.describe('Projects', () => {
  test('lists projects and opens one', async ({ page }) => {
    await login(page)
    const slug = await createProject(page, 'E2E Projects')

    await page.goto('/')
    await expect(page.getByRole('heading', { name: /^Projects/, level: 1 })).toBeVisible()

    await page.click(`a[href="/p/${slug}"]`)
    await expect(page).toHaveURL(`/p/${slug}`)

    await deleteProject(page, slug)
  })

  test('creates a project through the dialog', async ({ page }) => {
    await login(page)
    await page.goto('/')

    const name = `Dialog Project ${Date.now()}`
    await page.click('[data-cy="btn-new-project"]')
    await page.fill('[data-cy="project-name"]', name)

    // The slug is derived from the name.
    await expect(page.locator('[data-cy="project-slug"]')).not.toHaveValue('')
    const slug = await page.locator('[data-cy="project-slug"]').inputValue()

    await page.click('[data-cy="btn-create-project"]')
    await expect(page).toHaveURL(`/p/${slug}`, { timeout: 15_000 })

    await deleteProject(page, slug)
  })

  test('deletes an administered project from its actions menu', async ({ page }) => {
    await login(page)
    const name = `Delete Project ${Date.now()}`
    const slug = await createProject(page, name)

    await page.goto('/')
    const row = page.locator(`[data-cy="project-row"][data-name="${name}"]`)
    await row.getByRole('button', { name: 'Project actions' }).click()
    await row.locator('[data-cy="btn-delete-project"]').click()

    const prompt = page.locator('dialog[open]')
    await expect(prompt.getByRole('heading')).toHaveText(`Delete “${name}”?`)
    await expect(prompt).toContainText('Its files, folders and share links are deleted for good.')
    await Promise.all([
      page.waitForNavigation({ waitUntil: 'load' }),
      page.locator('dialog[open] [data-confirm-ok]').click(),
    ])

    await expect(page.locator(`[data-cy="project-row"][data-name="${name}"]`)).toHaveCount(0)
    expect((await page.request.get(`/api/v1/projects/${slug}`)).status()).toBe(404)
  })
})

test.describe('Access tokens', () => {
  test('creates a token, shows it once, then revokes it', async ({ page }) => {
    await login(page)
    await page.goto('/tokens')

    const name = `e2e-token-${Date.now()}`
    await page.click('[data-cy="btn-new-token"]')
    await page.fill('[data-cy="token-name"]', name)
    await page.click('[data-cy="btn-create-token"]')

    const value = page.locator('[data-cy="token-value"]')
    await expect(value).toBeVisible({ timeout: 15_000 })
    expect(await value.inputValue()).toMatch(/^fm_pat_/)

    await page.click('[data-cy="agent-setup"] summary')
    const setup = `${new URL(page.url()).origin}/mcp`
    for (const app of ['claude', 'codex', 'cursor']) {
      await page.click(`[data-cy="agent-${app}"]`)
      const text = page.locator(`[data-cy="agent-${app}-text"]`)
      await expect(text).toContainText(setup)
      await expect(text).toContainText(`Bearer ${await value.inputValue()}`)
    }

    await page.mouse.click(5, 5)
    await expect(value).toHaveValue(/^fm_pat_/)
    await expect(value).toBeVisible()

    // Escape takes the same cleanup path as Done and must not leave the
    // plaintext value behind or skip the refresh.
    await page.keyboard.press('Escape')
    await expect(page.locator(`tr:has-text("${name}")`)).toBeVisible({ timeout: 15_000 })

    // The plaintext token is never shown again. The dialog element stays in
    // the DOM; what matters is that it is closed and holds no value.
    await page.reload()
    await expect(page.locator('[data-cy="token-value"]')).not.toBeVisible()
    expect(await page.locator('[data-cy="token-value"]').inputValue()).toBe('')

    await page.locator(`tr:has-text("${name}") [data-cy="btn-revoke"]`).click()
    await page.locator('dialog[open] [data-confirm-ok]').click()
    await expect(page.locator(`tr:has-text("${name}")`)).toContainText('Revoked', { timeout: 15_000 })
  })
})

test.describe('Settings and shared frontend state', () => {
  test('the Accounts "Discard" action resets Oat taginput chips and Alpine state', async ({ page }) => {
    await login(page)
    await page.goto('/admin/settings/accounts')

    const tags = page.locator('[data-cy="allowlist-input"] .badge')
    const before = await tags.allTextContents()
    const input = page.locator('[data-cy="allowlist-input"] input')
    await input.fill(`discard-${Date.now()}.example.com`)
    await input.press('Enter')
    await expect(tags).toHaveCount(before.length + 1)

    await page.getByRole('button', { name: 'Discard', exact: true }).click()
    await expect(tags).toHaveCount(before.length)
    expect(await tags.allTextContents()).toEqual(before)
  })

  test('read-only account settings stay inside their card', async ({ page }) => {
    await login(page)

    for (const viewport of [
      { width: 1280, height: 800 },
      { width: 390, height: 844 },
    ]) {
      await page.setViewportSize(viewport)
      await page.goto('/admin/settings/system')

      const layout = await page.locator('[data-cy="system-section"]').evaluate((card) => {
        const details = Array.from(card.querySelectorAll<HTMLElement>('.entry-meta'))
        return {
          cardOverflows: card.scrollWidth > card.clientWidth + 1,
          detailOverflows: details.some((detail) => detail.scrollWidth > detail.clientWidth + 1),
        }
      })

      expect(layout).toEqual({ cardOverflows: false, detailOverflows: false })
    }
  })

  test('parallel calls with one name keep loading until both settle', async ({ page }) => {
    await page.goto('/login')
    const result = await page.evaluate(async () => {
      const { api, isLoading } = await import('/static/js/main.js')
      const pending: Array<(response: Response) => void> = []
      const originalFetch = window.fetch
      window.fetch = () => new Promise((resolve) => pending.push(resolve))

      try {
        const first = api('parallel-test', '/first')
        const second = api('parallel-test', '/second')
        await new Promise((resolve) => setTimeout(resolve, 0))
        const both = isLoading('parallel-test')

        const firstResponse = pending.shift()
        if (!firstResponse) throw new Error('first request did not start')
        firstResponse(new Response(JSON.stringify({ data: null }), { status: 200 }))
        await new Promise((resolve) => setTimeout(resolve, 0))
        const whileOneRemains = isLoading('parallel-test')

        const secondResponse = pending.shift()
        if (!secondResponse) throw new Error('second request did not start')
        secondResponse(new Response(JSON.stringify({ data: null }), { status: 200 }))
        await Promise.all([first, second])
        return { both, whileOneRemains, after: isLoading('parallel-test') }
      } finally {
        window.fetch = originalFetch
      }
    })

    expect(result).toEqual({ both: true, whileOneRemains: true, after: false })
  })
})

test.describe('Administration', () => {
  test('every admin page renders', async ({ page }) => {
    await login(page)

    for (const [path, heading] of [
      ['/admin/status', 'Status'],
      ['/admin/users', 'Users'],
      ['/admin/groups', 'Teams'],
      ['/admin/service-accounts', 'Service accounts'],
      ['/admin/jobs', 'Background jobs'],
    ]) {
      await page.goto(path)
      // level: 1 pins this to the page title. Without it the match also picks
      // up the "No teams yet" empty state, so the assertion only worked while
      // the database held rows left over from an earlier run.
      await expect(page.getByRole('heading', { name: heading, level: 1 })).toBeVisible()
    }
  })

  test('opens on the status of the instance', async ({ page }) => {
    await login(page)
    await page.click('[data-cy="nav-admin"]')

    await expect(page).toHaveURL(/\/admin\/status$/)
    await expect(page.locator('[data-cy="subnav-status"]')).toHaveAttribute('aria-current', 'page')
    await expect(page.locator('[data-cy="status-health"]')).toBeVisible()
    await expect(page.locator('[data-cy="status-storage"] [data-name="Current files"]')).toBeVisible()
    await expect(page.locator('[data-cy="status-locations"] [data-name="local"]')).toContainText('Local disk')

    await page.setViewportSize({ width: 390, height: 800 })
    const hidden = await page.locator('main').evaluate((main) => main.scrollWidth - main.clientWidth)
    expect(hidden).toBe(0)
  })

  test('creates and deletes a group', async ({ page }) => {
    await login(page)
    await page.goto('/admin/groups')

    const name = `E2E Group ${Date.now()}`
    await page.click('[data-cy="btn-new-group"]')
    await page.fill('[data-cy="group-name"]', name)
    await page.click('[data-cy="btn-save-group"]')

    const row = page.locator(`tr:has-text("${name}")`)
    await expect(row).toBeVisible({ timeout: 15_000 })

    await row.locator('.row-actions > ot-dropdown > button').click()
    await page.getByRole('menuitem', { name: /delete/i }).click()
    await page.locator('dialog[open] [data-confirm-ok]').click()

    await expect(page.locator(`tr:has-text("${name}")`)).toHaveCount(0, { timeout: 15_000 })
  })
})

test.describe('Errors', () => {
  test('unknown paths render the 404 page', async ({ page }) => {
    await login(page)
    await page.goto('/definitely/not/a/page')

    await expect(page.getByRole('heading', { name: /not found/i })).toBeVisible()
    await expect(page.getByRole('link', { name: /back to projects/i })).toBeVisible()
  })

  test('a project the user cannot see is not found', async ({ page }) => {
    await login(page)
    await page.goto('/p/there-is-no-such-project')

    await expect(page.getByRole('heading', { name: /not found/i })).toBeVisible()
  })
})
