import { test, expect } from '@playwright/test'
import { createProject, deleteProject, login, uploadFile } from './helpers'

test('the page header is one row of controls at every width and reaches every action', async ({ page }) => {
  await login(page)
  const slug = await createProject(page, 'Toolbar')
  const projectPath = `/p/${slug}`
  const toolbar = page.locator('[data-cy="folder-toolbar"]')
  const menu = page.locator('[data-cy="btn-project-menu"]')
  try {
    for (const width of [1440, 1024, 390]) {
      await page.setViewportSize({ width, height: 844 })
      await page.goto(projectPath)
      const boxes = await toolbar.locator('button:visible').evaluateAll(buttons =>
        buttons.map(button => {
          const { left, right, top, bottom } = button.getBoundingClientRect()
          return { left, right, top: Math.round(top), bottom: Math.round(bottom) }
        }),
      )
      expect(new Set(boxes.map(box => `${box.top}-${box.bottom}`)).size, JSON.stringify(boxes)).toBe(1)
      expect(boxes.every(box => box.left >= 0 && box.right <= width)).toBe(true)
    }

    const fileChooser = page.waitForEvent('filechooser')
    await page.locator('[data-cy="btn-upload"]').click()
    expect(await fileChooser).toBeTruthy()

    for (const [label, path] of [['Audit log', 'audit'], ['Trash', 'trash']]) {
      await menu.click()
      await toolbar.getByRole('menuitem', { name: label, exact: true }).click()
      await expect(page).toHaveURL(`${projectPath}/${path}`)
      await page.goto(projectPath)
    }

    for (const [label, heading] of [['Members', 'Members of “Toolbar”'], ['Project settings', 'Project settings']]) {
      await menu.click()
      await toolbar.getByRole('menuitem', { name: label, exact: true }).click()
      await expect(page.getByRole('dialog').getByRole('heading', { name: heading })).toBeVisible()
      await page.keyboard.press('Escape')
      await expect(page.getByRole('dialog')).toHaveCount(0)
    }

    await page.locator('[data-cy="btn-upload-menu"]').click()
    const folderChooser = page.waitForEvent('filechooser')
    await toolbar.getByRole('menuitem', { name: 'Upload folder', exact: true }).click()
    expect(await folderChooser).toBeTruthy()

    await expect(page.locator('[data-cy="list-toolbar"]')).toHaveCount(0)
    await uploadFile(page, 'first.txt', 'first')
    await expect(page.locator('[data-cy="list-toolbar"]')).toBeVisible()
  } finally {
    await deleteProject(page, slug)
  }
})
