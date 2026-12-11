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

// The space from the frame's top edge to the tops of the message's letters
// matches the space from Retry's bottom edge to the frame's bottom edge.
async function folderErrorInset(page: Page) {
  return page.locator('.repo-read-error').evaluate((box) => {
    const frame = box.parentElement!.getBoundingClientRect()
    const message = box.querySelector('[role="alert"]')!
    const text = document.createRange()
    text.selectNodeContents(message)
    const context = document.createElement('canvas').getContext('2d')!
    context.font = getComputedStyle(message).font
    const metrics = context.measureText(message.textContent)
    const letterTop =
      text.getBoundingClientRect().top +
      metrics.fontBoundingBoxAscent -
      metrics.actualBoundingBoxAscent
    const retry = box.querySelector('button')!.getBoundingClientRect()
    return { above: letterTop - frame.top, below: frame.bottom - retry.bottom }
  })
}

test('the folder error keeps even space above the message and below Retry', async ({
  page,
  kata,
}) => {
  await openFolderError(page, kata)
  const inset = await folderErrorInset(page)
  expect(Math.abs(inset.above - inset.below)).toBeLessThanOrEqual(1)
})

test.describe('on a phone', () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true })

  test('the folder Retry is easy to tap and the error stays balanced', async ({ page, kata }) => {
    const dialog = await openFolderError(page, kata)
    const retry = await dialog.getByRole('button', { name: 'Retry' }).boundingBox()
    expect(retry!.height).toBeGreaterThanOrEqual(44)
    const inset = await folderErrorInset(page)
    expect(Math.abs(inset.above - inset.below)).toBeLessThanOrEqual(1)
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
