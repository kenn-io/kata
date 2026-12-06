import type { Page } from '@playwright/test'

import { expect, test } from './fixtures'

async function resolvedColor(page: Page, value: string): Promise<string> {
  return page.locator('body').evaluate((body, value) => {
    const probe = document.createElement('span')
    probe.style.backgroundColor = value
    body.appendChild(probe)
    const color = getComputedStyle(probe).backgroundColor
    probe.remove()
    return color
  }, value)
}

test('standalone and quiet dark modes use shared colors', async ({ page, kata }) => {
  for (const theme of ['standalone', 'quiet'] as const) {
    if (theme === 'quiet') {
      await page.addInitScript(() => {
        Object.assign(window, { __KIT_UI_HOST_THEME__: 'quiet' })
      })
    }
    await page.emulateMedia({ colorScheme: 'dark' })
    await kata.launch(page)

    const root = page.locator('html')
    if (theme === 'quiet') await expect(root).toHaveAttribute('data-kit-theme', 'quiet')
    else await expect(root).not.toHaveAttribute('data-kit-theme')
    await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(12, 13, 16)')
    await expect(page.locator('.kata-sidebar')).toHaveCSS('background-color', 'rgb(12, 13, 16)')
    await expect(page.locator('.list-column')).toHaveCSS('background-color', 'rgb(20, 21, 26)')
    const selected = page.locator('.kata-nav button.active')
    await expect(selected).toHaveCSS(
      'background-color',
      await resolvedColor(page, 'var(--selected-list-bg)'),
    )
  }
})

test('light mode keeps the selected row filled', async ({ page, kata }) => {
  await page.emulateMedia({ colorScheme: 'light' })
  await kata.launch(page)

  const inset = await resolvedColor(page, 'var(--bg-inset)')
  await expect(page.locator('.kata-nav button.active')).toHaveCSS('background-color', inset)
})

test('selected and focused task IDs match the row fill', async ({ page, kata }) => {
  await page.emulateMedia({ colorScheme: 'dark' })
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Example task' })
  await page.goto(`${kata.origin}/kata?view=all-open&issue=${issue.uid}`)

  const row = page.locator('.row.selected')
  const frame = row.locator('..')
  const id = frame.locator('.id-hover')
  await row.hover({ position: { x: 60, y: 18 } })
  await expect(id).toHaveCSS(
    'background-color',
    await row.evaluate((element) => getComputedStyle(element).backgroundColor),
  )

  await page.keyboard.press('Tab')
  await row.focus()
  await expect(row).toBeFocused()
  expect(await row.evaluate((element) => element.matches(':focus-visible'))).toBe(true)
  const focusFill = await resolvedColor(
    page,
    'color-mix(in srgb, var(--accent-blue) 16%, var(--bg-surface))',
  )
  await expect(id).toHaveCSS('background-color', focusFill)
})
