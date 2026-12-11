import { expect, test } from './fixtures'

test.use({ colorScheme: 'dark', reducedMotion: 'reduce' })

test('read-only notices remain visible', async ({ page, kata }) => {
  let inventoryReads = 0
  page.on('request', (request) => {
    if (new URL(request.url()).pathname === '/api/v1/tokens') inventoryReads++
  })
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Review example release' })
  await page.goto(`${kata.origin}/kata?view=all-open`)
  await expect(page.getByRole('button', { name: /Review example release/ })).toBeVisible()
  const summary = page.getByRole('status', { name: 'Active connection' })

  await kata.restartReadonly()
  try {
    await page.goto(`${kata.origin}/kata?issue=${issue.uid}`)
    await expect(summary).toContainText('Credential: Read-only')
    await page.setViewportSize({ width: 1440, height: 900 })
    await expect(summary).not.toContainText('example-local-token')
    for (const width of [1440, 390]) {
      await page.setViewportSize({ width, height: 900 })
      const layout = await summary.evaluate((element) => {
        const rect = element.getBoundingClientRect()
        const header = document
          .querySelector(
            window.innerWidth <= 760 ? '.mobile-navigation-trigger' : '.sidebar-header',
          )!
          .getBoundingClientRect()
        return {
          top: rect.top,
          bottom: rect.bottom,
          headerTop: header.top,
          left: rect.left,
          right: rect.right,
          viewport: window.innerWidth,
        }
      })
      expect(layout.top).toBe(0)
      expect(layout.bottom).toBeLessThanOrEqual(layout.headerTop)
      expect(layout.left).toBeGreaterThanOrEqual(0)
      expect(layout.right).toBeLessThanOrEqual(layout.viewport)
    }
  } finally {
    await kata.restart()
  }
  expect(inventoryReads).toBe(0)
})

test.describe('on a phone', () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true })

  test('the banner Retry button is easy to see and tap', async ({ page, kata }) => {
    await kata.launch(page)
    await page.route('**/api/v1/**', (route) => route.abort())
    await page.evaluate(() => window.dispatchEvent(new Event('focus')))
    const summary = page.getByRole('status', { name: 'Active connection' })
    const retry = summary.getByRole('button', { name: 'Retry' })
    await expect(retry).toBeVisible()

    const layout = await summary.evaluate((banner) => {
      const button = banner.querySelector('button')!
      const text = document.createRange()
      text.selectNodeContents(banner.querySelector('span')!)
      const rgb = (color: string): number[] => {
        const canvas = document.createElement('canvas').getContext('2d')!
        canvas.fillStyle = color
        canvas.fillRect(0, 0, 1, 1)
        return [...canvas.getImageData(0, 0, 1, 1).data.slice(0, 3)]
      }
      const luminance = (color: string): number => {
        const [r, g, b] = rgb(color).map((channel) => {
          const value = channel / 255
          return value <= 0.03928 ? value / 12.92 : ((value + 0.055) / 1.055) ** 2.4
        })
        return 0.2126 * r! + 0.7152 * g! + 0.0722 * b!
      }
      const bannerBox = banner.getBoundingClientRect()
      const buttonBox = button.getBoundingClientRect()
      const bannerFill = getComputedStyle(banner).backgroundColor
      const buttonFill = getComputedStyle(button).backgroundColor
      const [light, dark] = [luminance(bannerFill), luminance(buttonFill)].sort((a, b) => b - a)
      return {
        height: buttonBox.height,
        textTop: text.getBoundingClientRect().top - bannerBox.top,
        buttonBottom: bannerBox.bottom - buttonBox.bottom,
        contrast: (light! + 0.05) / (dark! + 0.05),
      }
    })
    expect(layout.height).toBeGreaterThanOrEqual(44)
    expect(layout.buttonBottom).toBeGreaterThanOrEqual(layout.textTop)
    expect(layout.contrast).toBeGreaterThanOrEqual(3)
  })
})
