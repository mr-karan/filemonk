import { test, expect } from '@playwright/test'
import { createProject, deleteProject, login } from './helpers'

test('folder toolbar fits in two rows at 390px and keeps all actions reachable', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await login(page)
  const slug = await createProject(page, 'Mobile toolbar')
  const projectPath = `/p/${slug}`
  try {
    await page.goto(projectPath)
    const toolbar = page.locator('[data-cy="folder-toolbar"]')
    const upload = toolbar.getByRole('button', { name: 'Upload', exact: true })
    await expect(upload).toBeVisible()

    const controls = await toolbar.locator(':scope > :is(form, a, button, label, ot-dropdown):visible').evaluateAll(elements =>
      elements.map(element => {
        const { left, right, top, height } = element.getBoundingClientRect()
        return { label: element.textContent?.trim(), left, right, row: Math.round(top + height / 2) }
      }),
    )
    expect(new Set(controls.map(control => control.row)).size, JSON.stringify(controls)).toBeLessThanOrEqual(2)
    expect(controls.every(control => control.left >= 0 && control.right <= 390)).toBe(true)

    const fileChooser = page.waitForEvent('filechooser')
    await upload.click()
    expect(await fileChooser).toBeTruthy()

    const more = toolbar.getByRole('button', { name: 'More', exact: true })
    for (const [label, path] of [['Audit log', 'audit'], ['Trash', 'trash']]) {
      await more.click()
      await toolbar.getByRole('menuitem', { name: label, exact: true }).click()
      await expect(page).toHaveURL(`${projectPath}/${path}`)
      await page.goto(projectPath)
    }

    for (const [label, heading] of [['New folder', 'New folder'], ['Members', 'Members of “Mobile toolbar”']]) {
      await more.click()
      await toolbar.getByRole('menuitem', { name: label, exact: true }).click()
      await expect(page.getByRole('dialog').getByRole('heading', { name: heading })).toBeVisible()
      await page.keyboard.press('Escape')
      await expect(page.getByRole('dialog')).toHaveCount(0)
    }

    await more.click()
    const folderChooser = page.waitForEvent('filechooser')
    await toolbar.getByRole('menuitem', { name: 'Upload folder', exact: true }).click()
    expect(await folderChooser).toBeTruthy()
  } finally {
    await deleteProject(page, slug)
  }
})
