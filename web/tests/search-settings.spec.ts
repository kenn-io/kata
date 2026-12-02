import { expect, test } from './fixtures'

test.use({ colorScheme: 'dark' })

const off = {
  provider: 'none',
  download_bytes: 290_000_000,
  ollama_available: false,
  can_change: true,
}

test('returns to Search Settings after a real server restart', async ({ page, automaticKata }) => {
  test.setTimeout(90_000)
  const errors: string[] = []
  page.on('pageerror', (error) => errors.push(error.message))
  const statusPath = '**/api/v1/embeddings/local'
  await page.route(statusPath, (route) =>
    route.fulfill({
      json: {
        ...off,
        can_change: false,
        can_restart: true,
        job: { state: 'restart', downloaded: 0, total: 0 },
      },
    }),
  )
  await page.route('**/api/v1/embeddings/local/restart', async (route) => {
    await page.unroute(statusPath)
    await automaticKata.restartInPlace()
    await route.fulfill({ status: 202 })
  })
  const original = await automaticKata.launch(page, '/kata?view=settings')
  const restart = page.getByRole('button', { name: 'Restart server…' })
  await expect(restart).toBeEnabled()
  page.once('dialog', (dialog) => dialog.accept())
  await restart.click()
  await expect(page.getByRole('heading', { name: 'Search by meaning' })).toBeVisible()
  await expect
    .poll(async () =>
      page.evaluate((previous) => {
        const value = sessionStorage.getItem('kata.web.session.v1')
        const session = value ? (JSON.parse(value) as { session: string }).session : ''
        return !!session && session !== previous
      }, original.session),
    )
    .toBe(true)
  await expect(page.getByRole('button', { name: 'New task' })).toBeEnabled()
  const title = await page.getByRole('heading', { name: 'Search by meaning' }).boundingBox()
  expect(title && title.width > 0 && title.height > 0).toBe(true)
  expect(errors).toEqual([])
  expect(page.url()).toBe(`${automaticKata.origin}/kata?view=settings`)
})

test('Settings keeps status colors, spacing, and title alignment consistent', async ({
  page,
  kata,
}) => {
  let current = off as Record<string, unknown>
  await page.route('**/api/v1/embeddings/local', (route) => route.fulfill({ json: current }))
  await kata.launch(page)
  const colors: Array<{ color: string; background: string }> = []
  const positions: number[] = []
  const gaps: number[] = []
  for (const patch of [
    {},
    {
      can_change: false,
      job: { state: 'downloading', downloaded: 120_000_000, total: 290_000_000 },
    },
    {
      provider: 'built_in',
      download_bytes: 0,
      can_change: false,
      indexing: { done: 1, total: 2, failed: false },
    },
    {
      provider: 'built_in',
      download_bytes: 0,
      can_change: false,
      indexing: { done: 0, total: 0, failed: false },
    },
    {
      job: {
        state: 'failed',
        downloaded: 0,
        total: 290_000_000,
        error: 'Not enough disk space. Free space and try again.',
      },
    },
    {
      provider: 'built_in',
      download_bytes: 0,
      can_change: false,
      indexing: { done: 1, total: 2, failed: true },
    },
    { provider: 'built_in', download_bytes: 0, can_change: false },
  ]) {
    current = { ...off, ...patch }
    await page.goto(`${kata.origin}/kata?view=settings`)
    const title = page.getByRole('heading', { name: 'Search by meaning' })
    await expect(title).toBeVisible()
    if (!patch.indexing || (patch.indexing.total > 0 && !patch.indexing.failed)) {
      const titleBox = (await title.boundingBox())!
      positions.push(titleBox.y)
      const secondary = page
        .locator('.kit-search-by-meaning__line, [role="progressbar"], .search-row .kit-notice')
        .first()
      if (await secondary.count()) {
        // The row names its status under the section title; details sit
        // the same distance below that name in every state.
        const nameBox = (await page.locator('.kit-search-by-meaning__name').boundingBox())!
        const secondaryBox = (await secondary.boundingBox())!
        gaps.push(secondaryBox.y - nameBox.y - nameBox.height)
      }
    }
    if (patch.indexing && !patch.indexing.failed) {
      const badge = page.getByText('Turning on', { exact: true })
      await expect(badge).toBeVisible()
      colors.push(
        await badge.evaluate((element) => {
          const style = getComputedStyle(element.closest('.kit-chip')!)
          return { color: style.color, background: style.backgroundColor }
        }),
      )
    }
    if (patch.job?.state === 'failed' || patch.indexing?.failed) {
      const alert = page.locator('.search-row .kit-notice')
      await expect(alert).toBeVisible()
      const colors = await alert.evaluate((element) => {
        const probe = document.createElement('span')
        probe.style.color = 'var(--text-muted)'
        element.append(probe)
        const muted = getComputedStyle(probe).color
        probe.remove()
        return { failure: getComputedStyle(element).color, muted }
      })
      expect(colors.failure).not.toBe(colors.muted)
      if (patch.indexing?.failed) {
        const progress = (await page.getByRole('progressbar').boundingBox())!
        const detail = (await page
          .getByText('Preparing 1 of 2 tasks · Keyword search works meanwhile', { exact: true })
          .boundingBox())!
        const error = (await alert.boundingBox())!
        expect(error.y - detail.y - detail.height).toBeGreaterThan(
          detail.y - progress.y - progress.height,
        )
      }
    }
  }
  expect(colors[1]).toEqual(colors[0])
  expect(Math.max(...positions) - Math.min(...positions)).toBeLessThanOrEqual(1)
  for (const gap of gaps) expect.soft(gap).toBeCloseTo(8, 0)
})

test('shows why search preparation failed', async ({ page, kata }) => {
  await page.route('**/api/v1/embeddings/local', (route) =>
    route.fulfill({
      json: {
        ...off,
        provider: 'built_in',
        can_change: false,
        indexing: {
          done: 1,
          total: 3,
          failed: true,
          cause: 'The embedding provider refused the connection.',
        },
      },
    }),
  )
  await kata.launch(page)
  await page.goto(`${kata.origin}/kata?view=settings`)
  const warning = (await page
    .getByText("Couldn't prepare some tasks. Kata keeps trying.")
    .boundingBox())!
  const disclosure = (await page.getByText('Show details').boundingBox())!
  expect(disclosure.y).toBeGreaterThanOrEqual(warning.y + warning.height)
  const warningBox = (await page.locator('.indexing-failure .kit-notice').boundingBox())!
  const summaryBox = (await page.locator('.kit-disclosure__summary').boundingBox())!
  expect(summaryBox.y - warningBox.y - warningBox.height).toBeGreaterThan(0)
  expect(summaryBox.y - warningBox.y - warningBox.height).toBeLessThanOrEqual(8)
  await page.getByText('Show details').click()
  const cause = page.getByText('The embedding provider refused the connection.')
  await expect(cause).toBeVisible()
  await expect(page.getByText('Hide details')).toBeVisible()
  const chevron = page.locator('.indexing-failure .kit-disclosure__chevron')
  await expect
    .poll(() => chevron.evaluate((element) => new DOMMatrix(getComputedStyle(element).transform).b))
    .toBeCloseTo(-1, 1)
  const expandedWarning = (await page
    .getByText("Couldn't prepare some tasks. Kata keeps trying.")
    .boundingBox())!
  const expandedDisclosure = (await page.getByText('Hide details').boundingBox())!
  const causeBox = (await cause.boundingBox())!
  expect(expandedDisclosure.y).toBeGreaterThanOrEqual(expandedWarning.y + expandedWarning.height)
  const warningEdge = (await page.locator('.indexing-failure .kit-notice').boundingBox())!
  const disclosureEdge = (await page.locator('.kit-disclosure__summary').boundingBox())!
  expect(Math.abs(disclosureEdge.x - warningEdge.x)).toBeLessThanOrEqual(1)
  const warningIcon = (await page.locator('.indexing-failure .kit-notice__icon svg').boundingBox())!
  const detailsIcon = (await page
    .locator('.indexing-failure .kit-disclosure__chevron svg')
    .boundingBox())!
  expect(Math.abs(detailsIcon.x - warningIcon.x)).toBeLessThanOrEqual(1)
  expect(Math.abs(expandedDisclosure.x - expandedWarning.x)).toBeLessThanOrEqual(1)
  expect(Math.abs(causeBox.x - expandedWarning.x)).toBeLessThanOrEqual(1)
  expect(causeBox.y - expandedDisclosure.y - expandedDisclosure.height).toBeGreaterThanOrEqual(0)
  expect(causeBox.y - expandedDisclosure.y - expandedDisclosure.height).toBeLessThan(12)
  await page.setViewportSize({ width: 375, height: 844 })
  const narrowWarning = (await page.locator('.indexing-failure .kit-notice').boundingBox())!
  const narrowDetails = (await page.getByText('Hide details').boundingBox())!
  const narrowCause = (await cause.boundingBox())!
  const section = (await page.locator('.indexing-failure').boundingBox())!
  expect(narrowWarning.width).toBeGreaterThan(section.width * 0.9)
  expect(narrowDetails.y).toBeGreaterThanOrEqual(narrowWarning.y + narrowWarning.height)
  const narrowDisclosure = (await page.locator('.kit-disclosure__summary').boundingBox())!
  expect(Math.abs(narrowDisclosure.x - narrowWarning.x)).toBeLessThanOrEqual(1)
  const narrowMessage = (await page
    .getByText("Couldn't prepare some tasks. Kata keeps trying.")
    .boundingBox())!
  expect(Math.abs(narrowDetails.x - narrowMessage.x)).toBeLessThanOrEqual(1)
  expect(Math.abs(narrowCause.x - narrowMessage.x)).toBeLessThanOrEqual(1)
  expect(narrowCause.x + narrowCause.width).toBeLessThanOrEqual(section.x + section.width + 1)
  await page.getByText('Hide details').click()
  await expect(page.getByText('Show details')).toBeVisible()
  await expect(cause).toBeHidden()
})
