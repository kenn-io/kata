import { expect, test } from './fixtures'
import type { Page } from '@playwright/test'

test.use({ colorScheme: 'dark', reducedMotion: 'reduce' })

async function openFolderError(page: Page, kata: { launch(page: Page): Promise<unknown> }) {
  await page.route('**/api/v1/ui/folders*', (route) =>
    route.fulfill({ status: 500, json: { error: { message: "Can't read this folder." } } }),
  )
  await kata.launch(page)
  const openNavigation = page.getByRole('button', { name: 'Open navigation' })
  if (await openNavigation.isVisible()) await openNavigation.click()
  await page.getByRole('button', { name: 'Add repository' }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByRole('alert')).toHaveText("Can't read this folder.")
  return dialog
}

test.describe('on a phone', () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true })

  test('the folder Retry is easy to tap', async ({ page, kata }) => {
    const dialog = await openFolderError(page, kata)
    const retry = await dialog.getByRole('button', { name: 'Retry' }).boundingBox()
    expect(retry!.height).toBeGreaterThanOrEqual(44)
  })

  test('Check again is easy to tap when sign-in is unavailable', async ({ page }) => {
    await page.route('**/api/v1/ui/session/local', (route) => route.fulfill({ status: 404 }))
    await page.route('**/api/v1/ui/daemons*', (route) =>
      route.fulfill({ status: 401, headers: { 'X-Kata-Web-Authentication': 'unavailable' } }),
    )
    await page.goto('/kata')
    const check = page.getByRole('button', { name: 'Check again' })
    await expect(check).toBeVisible()
    expect((await check.boundingBox())!.height).toBeGreaterThanOrEqual(44)
  })
})
