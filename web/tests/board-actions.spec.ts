import AxeBuilder from '@axe-core/playwright'
import type { Page } from '@playwright/test'

import { expect, test, type BrowserCredentials, type KataFixture } from './fixtures'

test.use({ trace: 'off' })

interface IssueState {
  uid: string
  status: string
  owner?: string
  labels?: string[]
  metadata: Record<string, unknown>
}

// What the daemon recorded, read back through a fresh snapshot of every issue.
async function issueState(
  page: Page,
  kata: KataFixture,
  credentials: BrowserCredentials,
  uid: string,
): Promise<IssueState> {
  const snapshot = await kata.snapshot(page, credentials, 'view=all-open&status=all')
  const issue = (snapshot.collection as IssueState[]).find((candidate) => candidate.uid === uid)
  expect(issue).toBeDefined()
  return issue!
}

function column(page: Page, name: string) {
  return page.getByRole('region', { name: new RegExp(`^${name},`) })
}

async function openBoard(page: Page, kata: KataFixture): Promise<void> {
  await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}&layout=board`)
  await expect(column(page, 'Open')).toBeVisible()
}

test('keeps board parents and columns collapsed across tabs', async ({ page, context, kata }) => {
  const credentials = await kata.launch(page)
  const parent = await kata.seedIssue(page, credentials, { title: 'Open task' })
  await kata.seedIssue(page, credentials, {
    title: 'Subtask',
    links: [{ type: 'parent', to_ref: parent.short_id }],
  })
  await openBoard(page, kata)
  const other = await context.newPage()
  await openBoard(other, kata)

  await page.getByRole('button', { name: 'Collapse Closed' }).click()
  await expect(other.getByRole('button', { name: 'Expand Closed' })).toBeVisible()
  await page.getByRole('button', { name: 'Hide subtasks of Open task' }).click()
  await expect(other.getByRole('button', { name: 'Show 1 subtask of Open task' })).toBeVisible()
  await other.getByRole('button', { name: 'Collapse In progress' }).click()
  await expect(page.getByRole('button', { name: 'Expand In progress' })).toBeVisible()
  await page.reload()
  await expect(page.getByRole('button', { name: 'Show 1 subtask of Open task' })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Expand Closed' })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Expand In progress' })).toBeVisible()
})

test('claims an Open card from the keyboard, and the daemon records the owner', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Claim me from the board' })
  await openBoard(page, kata)

  await column(page, 'Open').getByRole('button', { name: issue.title, exact: true }).focus()
  await page.keyboard.press('Alt+ArrowRight')

  await expect(
    column(page, 'In progress').getByRole('button', { name: issue.title, exact: true }),
  ).toBeVisible()
  await expect
    .poll(async () => (await issueState(page, kata, credentials, issue.uid)).owner)
    .toBeTruthy()
})

test('Mark handled on a task page clears the signals and leaves the task in place', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Confirm the rollout window',
    owner: 'agent-a',
    labels: ['needs-review'],
    metadata: { 'work.attention': 'needs-human' },
  })
  await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}&issue=${issue.uid}`)
  const note = page.getByRole('note').filter({ hasText: 'Needs attention' })

  await note.getByRole('button', { name: 'Mark handled' }).click()

  await expect(note).toHaveCount(0)
  await expect
    .poll(async () => (await issueState(page, kata, credentials, issue.uid)).labels ?? [])
    .not.toContain('needs-review')
  const state = await issueState(page, kata, credentials, issue.uid)
  expect(state.status).toBe('open')
  expect(state.owner).toBe('agent-a')
  expect(state.metadata).toMatchObject({ 'work.attention': 'ok' })
})

test('moving a card out of Needs attention records that a person handled it', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Pick a release date',
    owner: 'agent-a',
    metadata: { 'work.attention': 'needs-human', 'work.attention_msg': 'Pick one of two dates' },
  })
  await openBoard(page, kata)

  const waiting = column(page, 'Needs attention')
    .getByRole('listitem')
    .filter({ hasText: issue.title })
  await expect(waiting.getByText('Needs you')).toBeVisible()
  // The badge names the reason, so the visible line is the agent's message alone.
  await expect(waiting.locator('.card-reason')).toHaveText('Pick one of two dates')
  await waiting.getByRole('button', { name: issue.title, exact: true }).focus()
  await page.keyboard.press('Alt+ArrowLeft')

  await expect(
    column(page, 'In progress').getByRole('button', { name: issue.title, exact: true }),
  ).toBeVisible()
  await expect
    .poll(async () => (await issueState(page, kata, credentials, issue.uid)).metadata)
    .toMatchObject({ 'work.attention': 'ok' })
  expect((await issueState(page, kata, credentials, issue.uid)).metadata).not.toHaveProperty(
    'work.attention_msg',
  )
})

test('Ask… sends the owner a kata notify request and leaves the card where it is', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Ship the parser',
    owner: 'agent-b',
  })
  await openBoard(page, kata)

  await page.getByRole('button', { name: `Actions for ${issue.title}` }).click()
  await page.getByRole('menuitem', { name: 'Ask agent-b…' }).click()
  const dialog = page.getByRole('dialog', { name: 'Ask agent-b' })
  await dialog.getByRole('textbox', { name: 'Message' }).fill('Is this ready for review?')
  await dialog.getByRole('button', { name: 'Send request' }).click()

  await expect(page.getByText(`Asked agent-b about ${issue.title}.`)).toBeVisible()
  await expect(
    column(page, 'In progress').getByRole('button', { name: issue.title, exact: true }),
  ).toBeVisible()
  // kata notify stores the request under notify.<unpadded base64url recipient>.
  const key = `notify.${Buffer.from('agent-b').toString('base64url')}`
  await expect
    .poll(async () => (await issueState(page, kata, credentials, issue.uid)).metadata[key])
    .toMatchObject({ message: 'Is this ready for review?' })
})

test('Closed closes a card with no note or evidence in a local session', async ({ page, kata }) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Write the board docs' })
  await openBoard(page, kata)

  await page.getByRole('button', { name: `Actions for ${issue.title}` }).click()
  await page.getByRole('menuitem', { name: 'Move to Closed' }).click()
  const dialog = page.getByRole('dialog', { name: 'Complete task' })
  const complete = dialog.getByRole('button', { name: 'Complete' })
  await expect(complete).toBeEnabled()
  await complete.click()

  await expect(
    column(page, 'Closed').getByRole('button', { name: issue.title, exact: true }),
  ).toBeVisible()
  await expect
    .poll(async () => (await issueState(page, kata, credentials, issue.uid)).status)
    .toBe('closed')
})

test('the board close form finds a duplicate target', async ({ page, kata }) => {
  const credentials = await kata.launch(page)
  const target = await kata.seedIssue(page, credentials, { title: 'Canonical board task' })
  const source = await kata.seedIssue(page, credentials, { title: 'Repeated board task' })
  await openBoard(page, kata)

  await page.getByRole('button', { name: `Actions for ${source.title}` }).click()
  await page.getByRole('menuitem', { name: 'Move to Closed' }).click()
  const dialog = page.getByRole('dialog', { name: 'Complete task' })
  await dialog.getByRole('radio', { name: /Duplicate/ }).click()
  await dialog.getByRole('button', { name: /^Target issue/ }).click()
  await dialog
    .getByRole('combobox', { name: 'Target issue' })
    .fill(`example-project#${target.short_id}`)
  await dialog.getByRole('option', { name: /Canonical board task/ }).click()
  await dialog.getByLabel('Completion note').fill('The canonical board task tracks this work.')
  await dialog.getByRole('button', { name: 'Complete' }).click()

  await expect
    .poll(async () => (await issueState(page, kata, credentials, source.uid)).status)
    .toBe('closed')
})

for (const colorScheme of ['light', 'dark'] as const) {
  test(`the board has no accessibility violations in ${colorScheme} mode`, async ({
    page,
    kata,
  }) => {
    await page.emulateMedia({ colorScheme })
    const credentials = await kata.launch(page)
    await kata.seedIssue(page, credentials, { title: 'Unclaimed task', labels: ['bug'] })
    await kata.seedIssue(page, credentials, { title: 'Claimed task', owner: 'agent-a' })
    await kata.seedIssue(page, credentials, {
      title: 'Stuck task',
      metadata: { 'work.attention': 'stuck', 'work.attention_msg': 'Missing a credential' },
    })
    await openBoard(page, kata)
    await expect(column(page, 'Needs attention').getByText('Stuck task')).toBeVisible()

    const results = await new AxeBuilder({ page }).analyze()
    expect(results.violations).toEqual([])
  })
}

test('the card actions menu, and Ask… in it, can be reached from the keyboard', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Keyboard reachable card' })
  await openBoard(page, kata)

  await column(page, 'Open').getByRole('button', { name: issue.title, exact: true }).focus()
  await page.keyboard.press('Tab')
  await expect(page.getByRole('button', { name: `Actions for ${issue.title}` })).toBeFocused()
  await page.keyboard.press('Enter')
  await expect(page.getByRole('menuitem', { name: 'Ask user-a…' })).toBeVisible()
})

test('moving a Closed card with an old signal reopens it and clears the signal', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Reopen the importer',
    labels: ['needs-review'],
    metadata: { 'work.attention': 'needs-human', 'work.attention_msg': 'Left from before' },
  })
  const closed = await kata.request(
    page,
    credentials,
    'POST',
    `/api/v1/projects/${issue.project_id}/issues/${issue.uid}/actions/close`,
    {
      actor: 'user-a',
      reason: 'done',
      message: 'Closed before the signal was cleared, to set up the reopen.',
      evidence: [{ type: 'test', command: 'make test' }],
    },
  )
  expect(closed.ok()).toBe(true)
  await openBoard(page, kata)

  await column(page, 'Closed').getByRole('button', { name: issue.title, exact: true }).focus()
  await page.keyboard.press('Alt+ArrowLeft')

  await expect(
    column(page, 'In progress').getByRole('button', { name: issue.title, exact: true }),
  ).toBeVisible()
  await expect
    .poll(async () => (await issueState(page, kata, credentials, issue.uid)).owner)
    .toBeTruthy()
  const state = await issueState(page, kata, credentials, issue.uid)
  expect(state.status).toBe('open')
  expect(state.metadata).toMatchObject({ 'work.attention': 'ok' })
  expect(state.metadata).not.toHaveProperty('work.attention_msg')
  // Every step ran with If-Match on the revision the step before returned.
  expect(state.labels).toBeDefined()
  expect(state.labels).not.toContain('needs-review')
})

test('a move that takes two kata actions finishes both', async ({ page, kata }) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Nobody has claimed this stuck task',
    metadata: { 'work.attention': 'needs-human' },
  })
  await openBoard(page, kata)

  // Clearing attention and claiming are two writes; the live stream reports
  // the first while the second is about to start.
  await column(page, 'Needs attention')
    .getByRole('button', { name: issue.title, exact: true })
    .focus()
  await page.keyboard.press('Alt+ArrowLeft')

  await expect
    .poll(async () => (await issueState(page, kata, credentials, issue.uid)).owner)
    .toBeTruthy()
  expect((await issueState(page, kata, credentials, issue.uid)).metadata).toMatchObject({
    'work.attention': 'ok',
  })
})

test('a card shows its whole attention message, however long', async ({ page, kata }) => {
  const credentials = await kata.launch(page)
  const message =
    'The migration needs a decision: keep the legacy column for one more release so ' +
    'older clients keep working, or drop it now and ask everyone to upgrade first. ' +
    'Both are tested; the rollback plan is in the linked comment.'
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Decide on the legacy column',
    metadata: { 'work.attention': 'needs-human', 'work.attention_msg': message },
  })
  await openBoard(page, kata)

  // Moving the card out clears this message, so none of it may be cut off.
  const reason = column(page, 'Needs attention')
    .getByRole('listitem')
    .filter({ hasText: issue.title })
    .locator('.card-reason')
  await expect(reason).toBeVisible()
  await expect(reason).toHaveText(message)
  const clipped = await reason.evaluate(
    (element) => element.scrollHeight > element.clientHeight + 1,
  )
  expect(clipped).toBe(false)
})

test('a compact card shows its attention reasons when hovered', async ({ page, kata }) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Pick the retry policy',
    metadata: { 'work.attention': 'needs-human', 'work.attention_msg': 'Linear or exponential?' },
  })
  await page.evaluate(() =>
    localStorage.setItem('kata.preferences.v1', JSON.stringify({ boardCompact: true })),
  )
  await openBoard(page, kata)

  const card = column(page, 'Needs attention').getByRole('listitem').filter({
    hasText: issue.title,
  })
  // A tooltip shows only on the element the pointer actually reaches.
  const box = (await card.getByText('Needs you').boundingBox())!
  const tooltip = await page.evaluate(
    ({ x, y }) => document.elementFromPoint(x, y)?.closest('[title]')?.getAttribute('title'),
    { x: box.x + box.width / 2, y: box.y + box.height / 2 },
  )
  expect(tooltip).toBe('Needs a human: Linear or exponential?')
})

test('opening a compact card shows everything it needs attention for', async ({ page, kata }) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Choose the cache size',
    metadata: { 'work.attention': 'needs-human', 'work.attention_msg': '256 MB or 1 GB?' },
  })
  await page.evaluate(() =>
    localStorage.setItem('kata.preferences.v1', JSON.stringify({ boardCompact: true })),
  )
  await openBoard(page, kata)

  // A tap on a touch screen opens the card; the drawer must show what moving it clears.
  await column(page, 'Needs attention')
    .getByRole('button', { name: issue.title, exact: true })
    .click()
  const note = page.getByRole('note').filter({ hasText: 'Needs attention' })
  await expect(note).toBeVisible()
  await expect(note.getByText('Needs a human: 256 MB or 1 GB?')).toBeVisible()
})

test('Ask… leaves a request the recipient has not cleared, and says why', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Ship the importer',
    owner: 'agent-b',
  })
  const first = await kata.request(
    page,
    credentials,
    'POST',
    `/api/v1/projects/${issue.project_id}/issues/${issue.uid}/notifications`,
    { actor: 'user-c', to: 'agent-b', message: 'Please review the schema first.' },
  )
  expect(first.ok()).toBe(true)
  await openBoard(page, kata)

  await page.getByRole('button', { name: `Actions for ${issue.title}` }).click()
  await page.getByRole('menuitem', { name: 'Ask agent-b…' }).click()
  const dialog = page.getByRole('dialog', { name: 'Ask agent-b' })
  await dialog.getByRole('textbox', { name: 'Message' }).fill('Is this ready?')
  await dialog.getByRole('button', { name: 'Send request' }).click()

  await expect(dialog.getByRole('alert')).toContainText('notification_held')
  const key = `notify.${Buffer.from('agent-b').toString('base64url')}`
  expect((await issueState(page, kata, credentials, issue.uid)).metadata[key]).toMatchObject({
    message: 'Please review the schema first.',
  })
})
