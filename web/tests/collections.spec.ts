import { expect, test } from './fixtures'

test.use({ trace: 'off' })

test('views, projects, filters, columns, hierarchy, and keyboard stay first-class', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const parent = await kata.seedIssue(page, credentials, {
    title: 'Example parent task',
    owner: 'user-a',
    labels: ['planning'],
    priority: 1,
  })
  const child = await kata.seedIssue(page, credentials, {
    title: 'Example child task',
    owner: 'user-b',
    labels: ['delivery'],
    links: [{ type: 'parent', to_ref: parent.uid }],
  })

  await expect(page.getByRole('button', { name: /Example parent task/ })).toBeVisible()
  await expect(page.getByRole('button', { name: /Example child task/ })).toHaveCount(0)
  await page.getByRole('button', { name: /Example parent task/ }).press('ArrowRight')
  await expect(page.getByRole('button', { name: /Example child task/ })).toBeVisible()

  await page.getByRole('button', { name: 'Display' }).click()
  await expect(page.getByText('Columns, shown when space allows')).toBeVisible()
  await expect(page.getByRole('checkbox', { name: 'Owner' })).toBeChecked()
  await page.keyboard.press('Escape')

  const parentRow = page.getByRole('button', { name: /Example parent task/ })
  await parentRow.focus()
  let releaseSnapshot = () => {}
  const heldSnapshot = new Promise<void>((resolve) => {
    releaseSnapshot = resolve
  })
  let reportSnapshot = () => {}
  const snapshotRequested = new Promise<void>((resolve) => {
    reportSnapshot = resolve
  })
  await page.route('**/api/v1/ui/snapshot?*', async (request) => {
    if (new URL(request.request().url()).searchParams.get('selected_issue_uid') !== child.uid) {
      await request.continue()
      return
    }
    const response = await request.fetch()
    reportSnapshot()
    await heldSnapshot
    await request.fulfill({ response }).catch(() => {})
  })
  try {
    await parentRow.press('ArrowDown')
    await expect(page.getByRole('button', { name: /Example child task/ })).toBeFocused()
    await snapshotRequested

    const search = page.getByRole('searchbox', { name: 'Search tasks' })
    await search.focus()
    const original = await search.elementHandle()
    await page.keyboard.type('child')
    releaseSnapshot()
    await expect(
      page.getByRole('heading', { name: 'Example child task', exact: true }),
    ).toBeVisible()
    await expect(search).toBeFocused()
    expect(await search.evaluate((element, first) => element === first, original)).toBe(true)
    await page.keyboard.type(' task')
    await expect(search).toHaveValue('child task')
    await expect.poll(() => new URL(page.url()).searchParams.get('issue')).toBe(child.uid)
    await expect.poll(() => new URL(page.url()).searchParams.get('text')).toBe('child task')
    await expect(page.getByRole('button', { name: /Example child task/ })).toBeVisible()

    for (const view of ['Inbox', 'Delegated', 'Scheduled']) {
      await page.getByRole('button', { name: new RegExp(`^${view}( \\d+)?$`) }).click()
      await expect(page.locator('[aria-label="Issues"]')).toBeVisible()
    }
    await expect(page).toHaveURL(/view=scheduled/)
    await expect(page.getByRole('button', { name: 'Upcoming' })).toHaveCount(0)
    await page.getByRole('button', { name: /^example-project \d+$/ }).click()
    await expect(page).toHaveURL(`${kata.origin}/kata?scope=${kata.projectUID}`)
  } finally {
    // Failed assertions must also release the response before fixture cleanup waits for it.
    releaseSnapshot()
  }
})

test('keeps a resized width and copies a short task ID from the hovered row', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const overdue = await kata.seedIssue(page, credentials, {
    title: 'Overdue example task',
    metadata: { deadline_on: '2025-01-10' },
  })
  await page.goto(`${kata.origin}/kata?view=all-open`)

  const handle = page.getByRole('separator', { name: 'Resize Due column' })
  await handle.focus()
  const currentWidth = Math.round((await page.locator('.column-heading-due').boundingBox())!.width)
  const expectedWidth = String(currentWidth + 8)
  await page.keyboard.press('ArrowRight')

  await page.context().grantPermissions(['clipboard-read', 'clipboard-write'], {
    origin: kata.origin,
  })
  const row = page.getByRole('button', { name: /Overdue example task/ })
  await row.hover()
  const copy = page.getByRole('button', { name: `Copy task ID ${overdue.short_id}` })
  await expect(copy).toBeVisible()
  await expect(copy).toHaveCSS('opacity', '1')
  await copy.click()
  await expect
    .poll(() => page.evaluate(() => navigator.clipboard.readText()))
    .toBe(overdue.short_id)

  await page.reload()
  await expect(handle).toHaveAttribute('aria-valuenow', expectedWidth)
})

test('sorts Scheduled date groups by deadline and keeps the order on reload', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const late = await kata.seedIssue(page, credentials, {
    title: 'A later deadline',
    metadata: { scheduled_on: '2090-01-01', deadline_on: '2090-02-20' },
  })
  const early = await kata.seedIssue(page, credentials, {
    title: 'Z earlier deadline',
    metadata: { scheduled_on: '2090-01-01', deadline_on: '2090-02-10' },
  })
  const lateNext = await kata.seedIssue(page, credentials, {
    title: 'A later next deadline',
    metadata: { scheduled_on: '2090-01-02', deadline_on: '2090-02-21' },
  })
  const earlyNext = await kata.seedIssue(page, credentials, {
    title: 'Z earlier next deadline',
    metadata: { scheduled_on: '2090-01-02', deadline_on: '2090-02-11' },
  })
  await page.goto(`${kata.origin}/kata?view=scheduled`)
  const rows = page.locator('.issue-row').filter({
    hasText: /A later deadline|Z earlier deadline|A later next deadline|Z earlier next deadline/,
  })
  await expect
    .poll(() => rows.evaluateAll((items) => items.map((item) => item.getAttribute('data-uid'))))
    .toEqual([late.uid, early.uid, lateNext.uid, earlyNext.uid])
  await page.getByRole('button', { name: 'Sort by Date' }).click()
  await expect
    .poll(() => rows.evaluateAll((items) => items.map((item) => item.getAttribute('data-uid'))))
    .toEqual([early.uid, late.uid, earlyNext.uid, lateNext.uid])
  await expect(page.locator('.group').filter({ has: rows })).toHaveCount(2)
  await page.reload()
  await expect(
    page.getByRole('button', { name: 'Sort by Date, currently ascending' }),
  ).toHaveAttribute('aria-pressed', 'true')
  await expect
    .poll(() => rows.evaluateAll((items) => items.map((item) => item.getAttribute('data-uid'))))
    .toEqual([early.uid, late.uid, earlyNext.uid, lateNext.uid])
})

test('project creation and quick capture use the designated inbox project', async ({
  page,
  kata,
}) => {
  await kata.launch(page)

  await page.getByRole('button', { name: 'New project' }).click()
  await page.getByRole('textbox', { name: 'New project name' }).fill('example-workspace')
  await page.getByRole('textbox', { name: 'New project name' }).press('Enter')
  await expect(page.getByRole('button', { name: /^example-workspace\b/ })).toBeVisible()

  await page.getByRole('button', { name: 'New task' }).click()
  await page.getByRole('textbox', { name: 'Quick capture' }).fill('Captured example task')
  await page.getByRole('textbox', { name: 'Quick capture' }).press('Enter')
  await expect(page.getByRole('button', { name: /Captured example task/ })).toBeVisible()
})

test('keeps focus, scroll, and newest rows while the rest load', async ({ page, kata }) => {
  const credentials = await kata.launch(page)
  await page.goto('about:blank')
  await page.setViewportSize({ width: 1280, height: 360 })
  for (let i = 0; i < 9; i++) {
    await kata.seedIssue(page, credentials, { title: `Task ${i}` })
  }
  const parent = await kata.seedIssue(page, credentials, { title: 'Newest parent' })
  await kata.seedIssue(page, credentials, {
    title: 'Newest child',
    links: [{ type: 'parent', to_ref: parent.uid }],
  })

  const held = Promise.withResolvers<void>()
  await page.route('**/api/v1/ui/snapshot?*', async (route) => {
    if (!new URL(route.request().url()).searchParams.has('limit')) await held.promise
    await route.continue()
  })
  const rows = page.locator('.issue-row')
  const firstRows = () =>
    rows.evaluateAll((items) => items.slice(0, 10).map((item) => item.getAttribute('data-uid')))
  const body = page.locator('.table-body')
  const parentRow = page.getByRole('button', { name: /Newest parent/ })
  try {
    await page.goto(`${kata.origin}/kata?view=all-open`)
    await expect(parentRow).toBeVisible()
    await expect(parentRow).not.toHaveAttribute('aria-expanded')
    const before = await firstRows()
    expect(before).toHaveLength(10)
    await rows.nth(5).focus()
    const scroll = await body.evaluate((element) => {
      element.scrollTop = 80
      return element.scrollTop
    })
    expect(scroll).toBeGreaterThan(0)
    held.resolve()
    await expect(parentRow).toHaveAttribute('aria-expanded', 'false')
    await expect(rows.nth(5)).toBeFocused()
    expect(await body.evaluate((element) => element.scrollTop)).toBe(scroll)
    expect(await firstRows()).toEqual(before)
    await parentRow.press('ArrowRight')
    await expect(page.getByRole('button', { name: /Newest child/ })).toBeVisible()
  } finally {
    held.resolve()
  }
})
