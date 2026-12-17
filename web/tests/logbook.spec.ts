import { expect, test } from './fixtures'

test('Logbook keeps the selection and reaches older history past 1,000 closes', async ({
  page,
  kata,
}) => {
  kata.seedLogbook()
  await kata.launch(page, `/kata?view=logbook&scope=${kata.projectUID}`)
  const more = page.getByRole('button', { name: 'Show more', exact: true })
  await expect(page.getByText('100 of 1001 closed tasks')).toBeVisible()
  const newest = page.getByRole('button', { name: /Completed 1001/ })
  await newest.click()
  await expect(page.getByRole('heading', { name: 'Completed 1001' })).toBeVisible()
  await more.click()
  await expect(page.getByText('200 of 1001 closed tasks')).toBeVisible()
  await expect(page.getByRole('heading', { name: 'Completed 1001' })).toBeVisible()
  await page.goBack()
  await expect(page.getByText('100 of 1001 closed tasks')).toBeVisible()

  for (let count = 200; count <= 1000; count += 100) {
    await more.click()
    await expect(page.getByText(`${count} of 1001 closed tasks`)).toBeVisible()
  }
  const unlimited = page.waitForResponse((response) => {
    const url = new URL(response.url())
    return (
      url.pathname.endsWith('/snapshot') &&
      url.searchParams.get('view') === 'logbook' &&
      !url.searchParams.has('closed_limit')
    )
  })
  await page.getByRole('button', { name: 'Load all' }).click()
  const response = await unlimited
  expect(new URL(response.url()).searchParams.get('project_uid')).toBe(kata.projectUID)
  const snapshot = (await response.json()) as { collection: unknown[] }
  expect(snapshot.collection).toHaveLength(1001)
  await expect(page.getByText('1001 of 1001 closed tasks')).toBeVisible()
  await newest.press('End')
  await expect(page.getByRole('button', { name: /Completed 0001/ })).toBeInViewport()
})

test('Logbook counts closed rows in mixed results and breaks ties at the page boundary', async ({
  page,
  kata,
}) => {
  kata.seedLogbook()
  const credentials = await kata.launch(page)
  await kata.seedIssue(page, credentials, { title: 'Open example' })
  await page.goto(`${kata.origin}/kata?view=logbook&scope=${kata.projectUID}&status=all`)
  await expect(page.getByText('100 of 1001 closed tasks')).toBeVisible()
  const rows = page.locator('button.row')
  await rows.first().press('End')
  await expect(page.getByRole('button', { name: /Completed 0902/ })).toHaveCount(1)
  await expect(page.getByRole('button', { name: /Completed 0901/ })).toHaveCount(0)
  await expect(page.getByRole('button', { name: /Open example/ })).toHaveCount(1)
})

test('failed pages do not advance selection requests and off-page children become reachable', async ({
  page,
  kata,
}) => {
  kata.seedLogbook()
  await kata.launch(page, `/kata?view=logbook&scope=${kata.projectUID}`)
  await expect(page.getByText('100 of 1001 closed tasks')).toBeVisible()
  let failed = false
  await page.route('**/api/v1/ui/snapshot?*', async (route) => {
    if (!failed && new URL(route.request().url()).searchParams.get('closed_limit') === '200') {
      failed = true
      await route.fulfill({ status: 500, body: '{}' })
    } else await route.continue()
  })
  await page.locator('button.row').first().press('End')
  const parent = page.getByRole('button', { name: /Completed 0902/ })
  await expect(parent).toBeVisible()
  await expect(page.getByRole('button', { name: /Completed 0901/ })).toHaveCount(0)
  await page.getByRole('button', { name: 'Show more', exact: true }).click()
  await expect.poll(() => failed).toBe(true)
  const selectionRequest = page.waitForRequest((request) => {
    const url = new URL(request.url())
    return url.pathname.endsWith('/snapshot') && url.searchParams.has('selected_issue_uid')
  })
  await parent.press('Home')
  expect(new URL((await selectionRequest).url()).searchParams.get('closed_limit')).toBe('100')
  await expect(page.getByRole('heading', { name: 'Completed 1001' })).toBeVisible()
  await parent.scrollIntoViewIfNeeded()
  await page.getByRole('button', { name: 'Show more', exact: true }).click()
  await expect(page.getByText('200 of 1001 closed tasks')).toBeVisible()
  await expect(page.getByRole('heading', { name: 'Completed 1001' })).toBeVisible()
  await expect(parent).toBeInViewport()
  await parent.locator('.cell-title').click()
  await parent.press('ArrowRight')
  await expect(page.getByRole('button', { name: /Completed 0901/ })).toBeVisible()
  const search = page.getByRole('searchbox', { name: 'Search tasks' })
  await search.fill('Completed')
  await expect(page.getByText('100 of 1001 closed tasks')).toBeVisible()
  await search.clear()
  await expect(page.getByText('100 of 1001 closed tasks')).toBeVisible()
  await page.getByRole('button', { name: /^example-inbox / }).click()
  await expect(page.getByRole('heading', { name: 'example-inbox', exact: true })).toBeVisible()
  await page.goBack()
  await expect(page.getByText('100 of 1001 closed tasks')).toBeVisible()
})

test('a refresh during a pending page asks for the requested page', async ({ page, kata }) => {
  kata.seedLogbook()
  await kata.launch(page, `/kata?view=logbook&scope=${kata.projectUID}`)
  await expect(page.getByText('100 of 1001 closed tasks')).toBeVisible()
  const limits: (string | null)[] = []
  let release!: () => void
  const held = new Promise<void>((resolve) => (release = resolve))
  await page.route('**/api/v1/ui/snapshot?*', async (route) => {
    limits.push(new URL(route.request().url()).searchParams.get('closed_limit'))
    if (limits.length === 1) await held
    await route.continue().catch(() => {})
  })
  try {
    await page.getByRole('button', { name: 'Show more', exact: true }).click()
    await expect.poll(() => limits.length).toBe(1)
    await page.evaluate(() => window.dispatchEvent(new Event('focus')))
    await expect.poll(() => limits.length).toBe(2)
  } finally {
    release()
  }
  expect(limits).toEqual(['200', '200'])
  await expect(page.getByText('200 of 1001 closed tasks')).toBeVisible()
})
