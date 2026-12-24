import { expect, test } from '@playwright/test'
import { createProject, deleteProject, login, uploadFile } from './helpers'

test.use({ timezoneId: 'Asia/Kolkata' })

test('expands audit details by pointer and keyboard on desktop and mobile', async ({ page }) => {
  await login(page)
  const project = `Audit details ${Date.now()}`
  const slug = await createProject(page, project)
  try {
    await page.goto(`/p/${slug}`)
    await uploadFile(page, 'runbook.txt', 'handover notes')
    await page.goto(`/p/${slug}/audit`)
    const upload = page.locator('[data-cy="project-audit-row"]', { hasText: 'runbook.txt' })
    const projectDetails = page.locator('[data-cy="audit-detail"]', { hasText: '/runbook.txt' })
    await expect(async () => {
      await page.reload()
      expect(await upload.count()).toBe(1)
    }).toPass({ timeout: 5_000 })
    await expect(upload).toContainText('Uploaded')
    await upload.click()
    await expect(projectDetails).toBeVisible()
    await expect(projectDetails.getByText('Resumable upload', { exact: true })).toBeVisible()

    await page.setViewportSize({ width: 390, height: 844 })
    await page.goto('/admin/audit?action=file&project=' + encodeURIComponent(project))
    const row = page.locator('[data-cy="audit-row"]', { hasText: 'runbook.txt' })
    const toggle = row.getByRole('button', { name: 'Uploaded' })
    const details = page.locator('[data-cy="audit-detail"]', { hasText: '/runbook.txt' })
    await expect(row).toContainText(project)
    await expect(toggle).toHaveAttribute('aria-expanded', 'false')
    await expect(details).toBeHidden()

    await toggle.press('Enter')
    await expect(toggle).toHaveAttribute('aria-expanded', 'true')
    await expect(details.getByText('/runbook.txt', { exact: true })).toBeVisible()
    await expect(details.getByText('Timestamp (UTC)')).toBeVisible()
    await expect(details.locator('[data-audit-local]')).toHaveText(/GMT\+5:30/)
    // Oat turns the title into a popover tooltip on hover, not on load.
    await row.locator('[data-audit-time]:visible').hover()
    await expect(page.locator('.ot-tooltip')).toHaveAttribute('data-tooltip', /GMT\+5:30/)
    await page.mouse.move(0, 0)
    await details.getByText('Raw user agent').click()
    await expect(details.getByText(/Mozilla\//)).toBeVisible()
    const table = page.locator('[data-cy="audit-table"]')
    const box = await table.boundingBox()
    expect(box && box.x + box.width).toBeLessThanOrEqual(390)
    const resource = await row.getByRole('cell', { name: /runbook.txt/ }).boundingBox()
    expect(resource && resource.width).toBeGreaterThan(100)

    await toggle.press('Space')
    await expect(toggle).toHaveAttribute('aria-expanded', 'false')
    await expect(details).toBeHidden()
  } finally {
    await deleteProject(page, slug)
  }
})
