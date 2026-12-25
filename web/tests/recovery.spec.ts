import type { Page } from '@playwright/test'

import { expect, storedCredentials, test } from './fixtures'

test.use({ trace: 'off' })

test('SSE disruption surfaces reconnecting state and resumes authority', async ({ page, kata }) => {
  await page.route('**/api/v1/events/stream*', (route) => route.abort('connectionrefused'))
  const credentials = await kata.launch(page)
  await expect(page.getByRole('status', { name: 'Kata daemon status' })).toBeVisible()
  const reconnectingHeader = await page.locator('.sidebar-header').boundingBox()
  const reconnectingLayout = await page.locator('.kata-layout').boundingBox()
  await page.unroute('**/api/v1/events/stream*')
  await kata.seedIssue(page, credentials, { title: 'Recovered stream example' })
  await page.reload()
  await expect(page.getByRole('button', { name: /Recovered stream example/ })).toBeVisible()
  await expect(page.getByRole('status', { name: 'Kata daemon status' })).toHaveCount(0)
  const connectedHeader = await page.locator('.sidebar-header').boundingBox()
  const connectedLayout = await page.locator('.kata-layout').boundingBox()
  expect(connectedHeader?.height).toBe(reconnectingHeader?.height)
  expect(connectedHeader?.y).toBe(0)
  expect(connectedLayout!.y).toBeLessThan(reconnectingLayout!.y)
})

// Playwright reports every tab as visible, so the test reports the change itself.
async function setTabHidden(page: Page, hidden: boolean): Promise<void> {
  await page.evaluate((hidden) => {
    Object.defineProperty(document, 'hidden', { configurable: true, get: () => hidden })
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => (hidden ? 'hidden' : 'visible'),
    })
    document.dispatchEvent(new Event('visibilitychange'))
  }, hidden)
}

test('hidden tabs leave connections free for the tab in use', async ({ page, context, kata }) => {
  // A browser allows six HTTP/1.1 connections to one address.
  const hiddenTabs = [page]
  while (hiddenTabs.length < 6) hiddenTabs.push(await context.newPage())
  for (const tab of hiddenTabs) {
    const streaming = tab.waitForResponse((response) =>
      response.url().includes('/api/v1/events/stream'),
    )
    await kata.launch(tab)
    await streaming
    await setTabHidden(tab, true)
  }

  const current = await context.newPage()
  await kata.launch(current)
  await current.getByRole('button', { name: 'New task' }).first().click()
  const dialog = current.getByRole('dialog', { name: 'New task' })
  await dialog.getByRole('textbox', { name: 'Quick capture' }).fill('Seventh tab task')
  await dialog.getByRole('button', { name: 'Add', exact: true }).click()
  await expect(current.getByRole('button', { name: /Seventh tab task/ })).toBeVisible()

  await setTabHidden(page, false)
  await page.getByRole('button', { name: /Seventh tab task/ }).click()
  await expect(page.getByRole('button', { name: 'Edit title' })).toBeVisible()
})

test('a 412 refresh preserves the current checklist draft for explicit retry', async ({
  page,
  kata,
}) => {
  await page.route('**/api/v1/events/stream*', (route) => route.abort('connectionrefused'))
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Conflict example task' })
  await page.goto(`${kata.origin}/kata?issue=${issue.uid}`)
  await page.getByRole('button', { name: 'Add item' }).click()
  await page.getByRole('textbox', { name: 'New checklist item' }).fill('Local conflict draft')

  const external = await kata.request(
    page,
    credentials,
    'POST',
    `/api/v1/projects/${kata.projectID}/issues/${issue.short_id}/metadata`,
    { actor: 'user-a', patch: { external_marker: 'server conflict' } },
    { 'If-Match': `"rev-${issue.revision}"` },
  )
  expect(external.ok()).toBe(true)
  await page.getByRole('textbox', { name: 'New checklist item' }).press('Enter')
  await expect(page.getByRole('alert')).toContainText(/changed|conflict/i)
  await expect(page.getByRole('textbox', { name: 'New checklist item' })).toHaveValue(
    'Local conflict draft',
  )
})

test('daemon restart keeps an old draft visible but unsubmittable', async ({ page, kata }) => {
  await kata.launch(page)
  const credentials = await storedCredentials(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Restart draft example' })
  await page.goto(`${kata.origin}/kata?issue=${issue.uid}`)
  await page.getByRole('button', { name: 'Add comment' }).click()
  await page.getByRole('textbox', { name: 'Comment' }).fill('Draft survives process restart')
  // The controls can stay enabled throughout a reload. Wait for a snapshot
  // fetched with the new session before checking the old draft.
  const renewedSnapshot = page.waitForResponse(async (response) => {
    if (!response.url().includes('/api/v1/ui/snapshot') || !response.ok()) return false
    const session = response.request().headers()['x-kata-web-session']
    return session !== credentials.session && session === (await storedCredentials(page)).session
  })
  await kata.restart()
  await renewedSnapshot
  await expect(page.getByRole('button', { name: 'New task' })).toBeEnabled()
  await expect(page.getByRole('textbox', { name: 'Comment' })).toBeEnabled()
  await expect(page.getByRole('textbox', { name: 'Comment' })).toHaveValue(
    'Draft survives process restart',
  )
  await expect(page.getByRole('button', { name: 'Add comment' })).toBeDisabled()
})

test('read-only polling authority fences mutations without opening SSE', async ({ page, kata }) => {
  let streamRequests = 0
  page.on('request', (request) => {
    if (request.url().includes('/api/v1/events/stream')) streamRequests += 1
  })
  await page.route('**/api/v1/ui/snapshot?*', async (route) => {
    const response = await route.fetch()
    const snapshot = (await response.json()) as {
      capabilities: { writable: boolean; updates: string }
    }
    snapshot.capabilities = { writable: false, updates: 'poll' }
    await route.fulfill({ response, json: snapshot })
  })

  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Read-only example task' })
  await page.goto(`${kata.origin}/kata?issue=${issue.uid}`)
  await expect(page.getByRole('status', { name: 'Active connection' })).toContainText(
    'Credential: Read-only',
  )
  await expect(page.getByRole('button', { name: 'Edit title' })).toBeDisabled()
  await page.getByRole('button', { name: 'Show history' }).click()
  await expect(page.getByRole('region', { name: 'History' })).toContainText('created')
  await page.getByRole('button', { name: 'Graph', exact: true }).click()
  await expect(page.getByRole('region', { name: 'Reachable task graph' })).toBeVisible()
  expect(streamRequests).toBe(0)
})

test('read-only loopback listeners open directly without login ceremony', async ({
  page,
  kata,
}) => {
  await kata.restartReadonly()
  try {
    await page.goto(`${kata.origin}/kata?view=all-open`)

    await expect(page.getByRole('status', { name: 'Active connection' })).toContainText(
      'Credential: Read-only',
    )
    const newTask = page.getByRole('button', { name: 'New task' })
    await expect(newTask).toBeDisabled()
    await expect(newTask).toHaveAccessibleDescription('This credential is read-only.')
  } finally {
    await kata.restart()
  }
})

test('structured 409 refusals preserve the draft and expose code and detail', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Domain refusal example' })
  await page.goto(`${kata.origin}/kata?issue=${issue.uid}`)
  await page.getByRole('button', { name: 'Add item' }).click()
  await page.getByRole('textbox', { name: 'New checklist item' }).fill('Preserved refusal draft')
  await page.route('**/api/v1/projects/*/issues/*/metadata', async (route) => {
    await route.fulfill({
      status: 409,
      contentType: 'application/json',
      body: JSON.stringify({
        error: { code: 'example_refusal', detail: 'The example transition is unavailable.' },
      }),
    })
  })
  await page.getByRole('textbox', { name: 'New checklist item' }).press('Enter')
  await expect(page.getByRole('alert')).toContainText(
    'example_refusal: The example transition is unavailable.',
  )
  await expect(page.getByRole('textbox', { name: 'New checklist item' })).toHaveValue(
    'Preserved refusal draft',
  )
})

test('uncertain writes refresh authority before preserving an editable draft', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Uncertain example task' })
  await page.goto(`${kata.origin}/kata?issue=${issue.uid}`)
  await page.route('**/api/v1/projects/*/issues/*', async (route) => {
    if (route.request().method() === 'PATCH') await route.abort('connectionreset')
    else await route.continue()
  })
  await page.getByRole('button', { name: 'Edit title' }).click()
  await page.getByRole('textbox', { name: 'Edit title' }).fill('Uncertain local draft')
  await page.getByRole('textbox', { name: 'Edit title' }).press('Enter')
  await expect(page.getByRole('alert')).toContainText(/result is uncertain/i)
  await expect(page.getByRole('textbox', { name: 'Edit title' })).toHaveValue(
    'Uncertain local draft',
  )
})

test('parked drafts survive reload and save against the refreshed revision', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page, '/kata?view=all-open')
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Draft task',
    body: 'Original description',
  })
  await page.reload()
  await page.getByRole('button', { name: /Draft task/ }).focus()
  await page.getByRole('button', { name: /Draft task/ }).press('Enter')
  await page.getByRole('button', { name: 'Edit description' }).click()
  await page.getByRole('textbox', { name: 'Edit description' }).fill('My description draft')
  await page.getByRole('button', { name: 'Add comment' }).click()
  await page.getByRole('textbox', { name: 'Comment' }).fill('My comment draft')

  const external = await kata.request(
    page,
    credentials,
    'PATCH',
    `/api/v1/projects/${kata.projectID}/issues/${issue.short_id}`,
    { actor: 'user-a', body: 'Someone else edited this' },
    { 'If-Match': `"rev-${issue.revision}"` },
  )
  expect(external.ok()).toBe(true)
  await page.reload()
  await page.getByRole('button', { name: /Draft task/ }).focus()
  await page.getByRole('button', { name: /Draft task/ }).press('Enter')
  await expect(page.getByRole('textbox', { name: 'Edit description' })).toHaveValue(
    'My description draft',
  )
  await expect(page.getByRole('textbox', { name: 'Comment' })).toHaveValue('My comment draft')
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(page.getByRole('region', { name: 'Description' })).toContainText(
    'My description draft',
  )
  await page.getByRole('button', { name: 'Add comment' }).click()
  await expect(page.getByText('My comment draft', { exact: true })).toBeVisible()
})
