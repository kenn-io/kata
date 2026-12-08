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

test('standalone and quiet dark modes use distinct palettes', async ({ page, kata }) => {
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
    // --bg-primary and --bg-surface, respectively.
    const background = theme === 'quiet' ? 'rgb(21, 22, 24)' : 'rgb(12, 13, 16)'
    const surface = theme === 'quiet' ? 'rgb(28, 29, 32)' : 'rgb(20, 21, 26)'
    await expect(page.locator('body')).toHaveCSS('background-color', background)
    await expect(page.locator('.kata-sidebar')).toHaveCSS('background-color', background)
    await expect(page.locator('.list-column')).toHaveCSS('background-color', surface)
    // Quiet falls back to --bg-inset; standalone uses --selected-list-bg.
    const selectedBackground = theme === 'quiet' ? 'rgb(15, 16, 18)' : 'rgb(29, 31, 40)'
    const selected = page.locator('.kata-nav button.active')
    await expect(selected).toHaveCSS('background-color', selectedBackground)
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

test('host KitHostTheme overrides app tokens while high contrast and touch sizing still win', async ({
  page,
  kata,
}) => {
  await page.addInitScript(() => {
    let listener: ((value: unknown) => void) | undefined
    const initialTheme = {
      name: 'harbor',
      tokens: {
        light: {
          '--bg-primary': '#e9eef2',
          '--text-primary': '#1e2b38',
          '--font-sans': 'Georgia, serif',
          '--font-mono': '"Courier New", monospace',
          '--letter-spacing-label': '0.08em',
          '--line-height-prose': '1.8',
        },
        dark: {
          '--bg-primary': '#1a2128',
          '--text-primary': '#e4ecf4',
          '--font-sans': 'Georgia, serif',
          '--font-mono': '"Courier New", monospace',
          '--letter-spacing-label': '0.06em',
          '--line-height-prose': '1.75',
        },
      },
    }
    Object.assign(window, {
      __KIT_UI_HOST_THEME_CHOICE__: {
        subscribe(run: (value: unknown) => void) {
          listener = run
          run(initialTheme)
          return () => {
            if (listener === run) listener = undefined
          }
        },
      },
      __testSetHostThemeChoice__: (value: unknown) => {
        listener?.(value)
      },
    })
  })

  await page.emulateMedia({ colorScheme: 'light' })
  await kata.launch(page)

  const root = page.locator('html')
  await expect(root).toHaveAttribute('data-kit-theme', 'harbor')
  await expect(root).not.toHaveClass(/\bdark\b/)
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(233, 238, 242)')
  await expect(page.locator('body')).toHaveCSS('color', 'rgb(30, 43, 56)')
  await expect(page.locator('body')).toHaveCSS('font-family', /Georgia/)

  const lightTokens = await root.evaluate((el) => {
    const style = getComputedStyle(el)
    return {
      fontMono: style.getPropertyValue('--font-mono').trim(),
      letterSpacing: style.getPropertyValue('--letter-spacing-label').trim(),
      lineHeight: style.getPropertyValue('--line-height-prose').trim(),
      headerHeight: style.getPropertyValue('--layout-header-h').trim(),
    }
  })
  expect(lightTokens.fontMono).toContain('Courier New')
  expect(lightTokens.letterSpacing).toBe('0.08em')
  expect(lightTokens.lineHeight).toBe('1.8')
  expect(lightTokens.headerHeight).toBe('48px')

  // Switching to dark mode applies the host's dark tokens cleanly.
  await page.emulateMedia({ colorScheme: 'dark' })
  await expect(root).toHaveClass(/\bdark\b/)
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(26, 33, 40)')
  await expect(page.locator('body')).toHaveCSS('color', 'rgb(228, 236, 244)')
  await expect
    .poll(() =>
      root.evaluate((el) => getComputedStyle(el).getPropertyValue('--letter-spacing-label').trim()),
    )
    .toBe('0.06em')

  // High contrast stays unlayered and beats host tokens in both dark and light modes.
  await root.evaluate((el) => el.classList.add('high-contrast'))
  await expect(page.locator('body')).toHaveCSS('color', 'rgb(255, 255, 255)')

  await page.emulateMedia({ colorScheme: 'light' })
  await expect(root).not.toHaveClass(/\bdark\b/)
  await root.evaluate((el) => el.classList.add('high-contrast'))
  await expect(page.locator('body')).toHaveCSS('color', 'rgb(0, 0, 0)')
  await root.evaluate((el) => el.classList.remove('high-contrast'))

  // Touch typography scale remains intact under layered app/host tokens.
  await expect(page.locator('body')).toHaveCSS('font-size', '13px')
  await root.evaluate((el) => el.classList.add('kit-type-touch'))
  await expect(page.locator('body')).toHaveCSS('font-size', '16px')
  await root.evaluate((el) => el.classList.remove('kit-type-touch'))

  // Live host switching to built-in workspace themes from themes.css works,
  // and clearing returns to Kata's kit.app retuned standalone defaults.
  for (const [name, expectedBg] of [
    ['slate', 'rgb(232, 238, 238)'],
    ['manila', 'rgb(235, 230, 218)'],
    ['evergreen', 'rgb(231, 223, 198)'],
  ] as const) {
    await page.evaluate((next) => {
      ;(
        window as unknown as { __testSetHostThemeChoice__: (v: unknown) => void }
      ).__testSetHostThemeChoice__(next)
    }, name)
    await expect(root).toHaveAttribute('data-kit-theme', name)
    await expect(page.locator('body')).toHaveCSS('background-color', expectedBg)
  }

  await page.evaluate(() => {
    ;(
      window as unknown as { __testSetHostThemeChoice__: (v: unknown) => void }
    ).__testSetHostThemeChoice__(null)
  })
  await expect(root).not.toHaveAttribute('data-kit-theme')
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(240, 240, 238)')
  await expect(page.locator('body')).toHaveCSS('font-family', /-apple-system|BlinkMacSystemFont/)
})
