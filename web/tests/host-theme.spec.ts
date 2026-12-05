import { expect, test } from './fixtures'

test('host quiet theme uses shared dark colors', async ({ page, kata }) => {
  await page.addInitScript(() => {
    Object.assign(window, { __KIT_UI_HOST_THEME__: 'quiet' })
  })
  await page.emulateMedia({ colorScheme: 'dark' })
  await kata.launch(page)

  await expect(page.locator('html')).toHaveAttribute('data-kit-theme', 'quiet')
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(12, 13, 16)')
  await expect(page.locator('.kata-sidebar')).toHaveCSS('background-color', 'rgb(12, 13, 16)')
  await expect(page.locator('.list-column')).toHaveCSS('background-color', 'rgb(20, 21, 26)')
  await expect(page.locator('.kata-nav button.active')).toHaveCSS(
    'background-color',
    'rgb(29, 31, 40)',
  )
})

test('standalone dark mode uses shared colors', async ({ page, kata }) => {
  await page.emulateMedia({ colorScheme: 'dark' })
  await kata.launch(page)

  await expect(page.locator('html')).not.toHaveAttribute('data-kit-theme')
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(12, 13, 16)')
  await expect(page.locator('.list-column')).toHaveCSS('background-color', 'rgb(20, 21, 26)')
  await expect(page.locator('.kata-nav button.active')).toHaveCSS(
    'background-color',
    'rgb(29, 31, 40)',
  )
})

test('light mode keeps the selected row filled', async ({ page, kata }) => {
  await page.emulateMedia({ colorScheme: 'light' })
  await kata.launch(page)

  await expect(page.locator('.kata-nav button.active')).not.toHaveCSS(
    'background-color',
    'rgba(0, 0, 0, 0)',
  )
})
