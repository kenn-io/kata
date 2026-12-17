import { expect, test } from './fixtures'

test('a polled open list serves Delegated and Inbox without a request until focus', async ({
  page,
  kata,
}) => {
  await kata.launch(page)
  await page.getByRole('button', { name: 'Switch Kata daemon: example-local' }).click()
  await page.getByRole('menuitemradio', { name: /example-remote/ }).click()
  await expect(page.getByText('Remote daemon task', { exact: true })).toBeVisible()
  const inbox = page.getByRole('button', { name: /^Inbox\b/ })
  const initial = page.waitForResponse((response) => response.url().includes('/ui/snapshot?'))
  await inbox.click()
  await initial
  await expect(page.getByRole('heading', { name: 'Inbox', exact: true })).toBeVisible()

  const views: (string | null)[] = []
  page.on('request', (request) => {
    const url = new URL(request.url())
    if (url.pathname.endsWith('/ui/snapshot')) views.push(url.searchParams.get('view'))
  })
  await page.getByRole('button', { name: /^Delegated\b/ }).click()
  await expect(page.getByRole('heading', { name: 'Delegated', exact: true })).toBeVisible()
  await inbox.click()
  await expect(page.getByRole('heading', { name: 'Inbox', exact: true })).toBeVisible()
  expect(views).toEqual([])
  await page.evaluate(() => window.dispatchEvent(new Event('focus')))
  await expect.poll(() => views).toEqual(['all-open'])

  await page.getByRole('button', { name: /^Delegated\b/ }).click()
  await expect(page.getByRole('heading', { name: 'Delegated', exact: true })).toBeVisible()
  views.length = 0
  const refresh = page.waitForRequest((request) => {
    const url = new URL(request.url())
    return url.pathname.endsWith('/ui/snapshot') && url.searchParams.get('view') === 'all-open'
  })
  await page.getByRole('button', { name: /^example-remote-project \d+$/ }).click()
  await refresh
  await expect(page.getByRole('heading', { name: 'example-remote-project' })).toBeVisible()
})

test.describe('calendar and teammate rows', () => {
  test.use({ timezoneId: 'America/Los_Angeles' })

  test('Today agrees with a direct link across local midnight and Delegated keeps server filters', async ({
    page,
    kata,
  }) => {
    const credentials = await kata.launch(page)
    await kata.seedIssue(page, credentials, {
      title: 'Previous browser day',
      metadata: { teammate: 'reviewer-7', scheduled_on: '2026-08-01T00:30:00Z' },
    })
    await kata.seedIssue(page, credentials, {
      title: 'Next browser day',
      metadata: { scheduled_on: '2026-08-01T07:30:00Z' },
    })
    await page.clock.setFixedTime(new Date('2026-08-01T06:59:00Z'))
    const views: (string | null)[] = []
    page.on('request', (request) => {
      const url = new URL(request.url())
      if (url.pathname.endsWith('/ui/snapshot')) views.push(url.searchParams.get('view'))
    })
    const rows = page.locator('button.row')
    await page.goto(kata.origin + '/kata?view=today')
    await expect(rows).toHaveText([/Previous browser day/])
    await page.getByRole('button', { name: /^Inbox\b/ }).click()
    await expect(page.getByRole('heading', { name: 'Inbox', exact: true })).toBeVisible()
    expect(views[0]).toBe('today')
    expect(views.at(-1)).toBe('all-open')
    views.length = 0
    await page.goBack()
    await expect(page.getByRole('heading', { name: 'Today', exact: true })).toBeVisible()
    expect(views).toEqual([])
    await expect(rows).toHaveText([/Previous browser day/])
    await page.clock.setFixedTime(new Date('2026-08-01T07:01:00Z'))
    const refresh = page.waitForRequest((request) => {
      const url = new URL(request.url())
      return url.pathname.endsWith('/ui/snapshot') && url.searchParams.get('view') === 'all-open'
    })
    await page.evaluate(() => window.dispatchEvent(new Event('focus')))
    await refresh
    await expect(rows).toHaveCount(2)
    await expect(rows.filter({ hasText: 'Previous browser day' })).toBeVisible()
    await expect(rows.filter({ hasText: 'Next browser day' })).toBeVisible()
    await page.getByRole('button', { name: /^Delegated\b/ }).click()
    await expect(page.getByRole('heading', { name: 'Delegated', exact: true })).toBeVisible()
    await expect(rows).toHaveText([/Previous browser day/])
    await page.goto(kata.origin + '/kata?view=delegated&status=all')
    await expect(rows).toHaveText([/Previous browser day/])
    expect(views.at(-1)).toBe('delegated')
  })
})
