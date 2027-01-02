import { commandWidthExcess } from './copy-command'
import type { Page } from '@playwright/test'

import { expect, test } from './fixtures'

test.use({ trace: 'off' })

test('fits the large attachment command to its text', async ({ page, kata }) => {
  await page.setViewportSize({ width: 1920, height: 900 })
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Example file',
    metadata: {
      'attachment.01JB3Z6V2K8M4Q9T1X5W7Y0RNA': {
        name: 'example.pdf',
        media_type: 'application/pdf',
        size: 101 * 1024 * 1024,
        docbank_version: '6f1c2e8a-2222-4222-8222-222222222222',
      },
    },
  })
  await page.route('**/api/v1/ui/snapshot?*', async (route) => {
    const response = await route.fetch()
    if (response.status() !== 200) return route.fulfill({ response })
    const snapshot = (await response.json()) as { capabilities: Record<string, unknown> }
    snapshot.capabilities.attachments = true
    return route.fulfill({ response, json: snapshot })
  })
  await page.goto(`${kata.origin}/kata?issue=${issue.uid}`)
  const command = page.getByRole('button', { name: /^Copy download command for example.pdf:/ })
  await expect(command).toBeVisible()
  expect(Math.abs(await commandWidthExcess(command))).toBeLessThan(2)
})

test('detail editing and close reasons round-trip through live Kata authority', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Editable example task',
    body: 'Original description',
  })
  await page.goto(`${kata.origin}/kata?issue=${issue.uid}`)

  const title = page
    .getByRole('region', { name: 'Task detail' })
    .getByRole('heading', { name: 'Editable example task' })
  await title.getByRole('button', { name: 'Edit title' }).click()
  await page.getByRole('textbox', { name: 'Edit title' }).fill('Edited example task')
  await page.getByRole('textbox', { name: 'Edit title' }).press('Enter')
  await expect(page.getByRole('region', { name: 'Task detail' })).toContainText(
    'Edited example task',
  )

  await page.getByRole('button', { name: 'Edit description' }).click()
  await page.getByRole('textbox', { name: 'Edit description' }).fill('Updated description')
  await page.getByRole('button', { name: 'Save' }).click()
  await expect(page.getByRole('region', { name: 'Description' })).toContainText(
    'Updated description',
  )

  // A local session completes a task with nothing filled in.
  await page.getByRole('button', { name: 'Complete…' }).click()
  const dialog = page.getByRole('dialog', { name: 'Complete task' })
  await dialog.getByRole('button', { name: 'Complete' }).click()
  await expect(page.getByRole('button', { name: 'Reopen' })).toBeVisible()
  await page.getByRole('button', { name: 'Reopen' }).click()

  await page.getByRole('button', { name: 'Complete…' }).click()
  await dialog
    .getByLabel('Completion note')
    .fill('Completed the example workflow and confirmed the browser behavior works as intended.')
  await dialog.getByLabel('Evidence value').fill('go test ./internal/example')
  await dialog.getByRole('button', { name: 'Complete' }).click()
  await expect(page.getByRole('button', { name: 'Reopen' })).toBeVisible()

  await page.getByRole('button', { name: 'Reopen' }).click()
  await expect(page.getByRole('button', { name: 'Complete…' })).toBeVisible()
  await page.getByRole('button', { name: 'Complete…' }).click()
  const wontDo = page.getByRole('dialog', { name: 'Complete task' })
  await wontDo.getByRole('radio', { name: /Won't do/ }).click()
  await wontDo.getByRole('button', { name: 'Complete' }).click()
  await expect(page.getByRole('button', { name: 'Reopen' })).toBeVisible()

  // A refusal shows in the form, over the page.
  await page.getByRole('button', { name: 'Reopen' }).click()
  await page.getByRole('button', { name: 'Complete…' }).click()
  await dialog.getByLabel('Evidence type').selectOption('commit')
  await dialog.getByLabel('Evidence value').fill('fixed')
  await dialog.getByRole('button', { name: 'Complete' }).click()
  await expect(dialog.getByRole('alert')).toContainText('commit')
})

test('a duplicate close finds its target by title from the keyboard', async ({ page, kata }) => {
  const credentials = await kata.launch(page)
  const target = await kata.seedIssue(page, credentials, { title: 'Canonical example task' })
  const source = await kata.seedIssue(page, credentials, { title: 'Repeated example task' })
  await page.goto(`${kata.origin}/kata?issue=${source.uid}`)
  await page.getByRole('button', { name: 'Complete…' }).click()
  const dialog = page.getByRole('dialog', { name: 'Complete task' })
  await dialog.getByRole('radio', { name: /Duplicate/ }).click()

  const picker = dialog.getByRole('button', { name: /^Target issue/ })
  const search = dialog.getByRole('combobox', { name: 'Target issue' })
  const option = dialog.getByRole('option', { name: /Canonical example task/ })
  await picker.press('ArrowDown')
  await search.fill('Canonical')
  await expect(option).toBeVisible()
  await search.press('Enter')
  await expect(picker).toHaveAccessibleName(
    `Target issue: example-project#${target.short_id} Canonical example task`,
  )
  await dialog
    .getByLabel('Completion note')
    .fill('The canonical example task already tracks this work.')
  await dialog.getByRole('button', { name: 'Complete' }).click()
  await expect(page.getByRole('button', { name: 'Reopen' })).toBeVisible()

  await page.reload()
  await expect(page.getByRole('region', { name: 'Task detail' })).toContainText(
    `Duplicate of ${target.uid}`,
  )
})

test('comments, links, checklist, and history update without API fan-out', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const peer = await kata.seedIssue(page, credentials, { title: 'Related example task' })
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Collaboration example task',
    metadata: { checklist: [] },
  })
  await page.goto(`${kata.origin}/kata?issue=${issue.uid}`)

  await page.getByRole('button', { name: 'Add comment' }).click()
  await page.getByRole('textbox', { name: 'Comment' }).fill('A neutral collaboration note')
  await page.getByRole('button', { name: 'Add comment' }).click()
  await expect(page.getByText('A neutral collaboration note')).toBeVisible()

  await page.getByRole('button', { name: 'Add item' }).click()
  await page.getByRole('textbox', { name: 'New checklist item' }).fill('Verify example')
  await page.getByRole('textbox', { name: 'New checklist item' }).press('Enter')
  await expect(page.getByRole('checkbox', { name: 'Verify example' })).toBeVisible()

  await page.getByRole('region', { name: 'Links' }).getByRole('button', { name: 'Add' }).click()
  await page.getByRole('button', { name: 'Search tasks: Find task' }).click()
  await page.getByRole('combobox', { name: 'Search tasks' }).fill(peer.short_id)
  await page.getByRole('option', { name: /Related example task/ }).click()
  await expect(page.getByRole('region', { name: 'Links' })).toContainText(peer.short_id)
  await expect(page.getByRole('heading', { name: 'History' })).toBeVisible()
})

for (const [name, texts, removed] of [
  ['its item', ['First item', 'Second item'], 0],
  ['its item and a twin stays', ['First item', 'First item'], 0],
  ['an earlier item with the same ID', ['Zeroth item', 'First item', 'First item'], 0],
] as const) {
  test(`a rename ends when another tab removes ${name}`, async ({ page, context, kata }) => {
    const credentials = await kata.launch(page)
    const id = '01JB3Z6V2K8M4Q9T1X5W7Y0RNA'
    const issue = await kata.seedIssue(page, credentials, {
      title: 'Repeated checklist IDs',
      metadata: { checklist: texts.map((text, note) => ({ id, text, done: false, note })) },
    })
    const url = `${kata.origin}/kata?issue=${issue.uid}`
    await page.goto(url)
    const other = await context.newPage()
    await other.goto(url)

    await page.getByRole('button', { name: 'Rename First item' }).first().click()
    const field = page.getByRole('textbox', { name: 'Rename checklist item' })
    await field.fill('Draft text')
    const removeButtons = other.getByRole('button', { name: /^Remove .* item$/ })
    await removeButtons.nth(removed).click()
    await expect(removeButtons).toHaveCount(texts.length - 1)

    await expect(field).toHaveCount(0)
    await page.keyboard.press('Enter')
    for (const tab of [page, other]) {
      await tab.reload()
      await expect(tab.getByRole('checkbox', { name: / item$/ })).toHaveCount(texts.length - 1)
      await expect(tab.getByText('Draft text')).toHaveCount(0)
    }
  })
}

test.describe('on a phone', () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true })

  test("gives a file's failure the row's full width and keeps its command on one line", async ({
    page,
    kata,
  }) => {
    const credentials = await kata.launch(page)
    const issue = await kata.seedIssue(page, credentials, {
      title: 'Example file',
      metadata: { [`attachment.${fileA}`]: fileEntry('diagram.png') },
    })
    await failAttachments(
      page,
      'docbank_hub_not_configured',
      "run `kata docbank setup` on the project's root hub",
    )
    await page.goto(`${kata.origin}/kata?issue=${issue.uid}`)
    await page.getByRole('button', { name: 'Preview diagram.png' }).click()
    const failure = page.getByRole('alert').filter({ hasText: "The project's hub" })
    await expect(failure).toBeVisible()
    const row = (await page.locator(`[id="kata-attachment-${fileA}"]`).boundingBox())!
    const box = (await failure.boundingBox())!
    expect(box.width).toBeGreaterThan(row.width - 2)
    const command = page.locator('code', { hasText: 'kata docbank setup' })
    // Wherever the sentence wraps, it wraps around the command.
    for (const width of [320, 375, 430]) {
      await page.setViewportSize({ width, height: 844 })
      expect(await command.evaluate((node) => node.getClientRects().length), `at ${width}px`).toBe(
        1,
      )
    }
  })
})

test("sets a file's failure apart from the next file", async ({ page, kata }) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Example files',
    metadata: {
      [`attachment.${fileA}`]: fileEntry('diagram.png'),
      [`attachment.${fileB}`]: fileEntry('release-notes.png'),
    },
  })
  await failAttachments(
    page,
    'docbank_hub_not_configured',
    "run `kata docbank setup` on the project's root hub",
  )
  await page.goto(`${kata.origin}/kata?issue=${issue.uid}`)
  const files = page.locator('[id^="kata-attachment-"]')
  const [file, next] = [files.first(), files.nth(1)]
  await file.getByRole('button', { name: /^Preview/ }).click()
  const failure = (await file
    .locator(':scope > *', { hasText: /hub isn't connected/ })
    .boundingBox())!
  const name = (await file.locator('.file-name').boundingBox())!
  const row = (await file.boundingBox())!
  const below = (await next.boundingBox())!
  expect(below.y - (row.y + row.height)).toBeGreaterThan(failure.y - (name.y + name.height))
})

const fileA = '01JB3Z6V2K8M4Q9T1X5W7Y0RNA'
const fileB = '01JB3Z6V2K8M4Q9T1X5W7Y0RNB'

function fileEntry(name: string) {
  return {
    name,
    media_type: 'image/png',
    size: 146,
    docbank_version: '6f1c2e8a-2222-4222-8222-222222222222',
  }
}

// Turns attachments on and fails every file read with the given error.
async function failAttachments(page: Page, code: string, hint: string): Promise<void> {
  await page.route('**/api/v1/ui/snapshot?*', async (route) => {
    const response = await route.fetch()
    if (response.status() !== 200) return route.fulfill({ response })
    const snapshot = (await response.json()) as { capabilities: Record<string, unknown> }
    snapshot.capabilities.attachments = true
    return route.fulfill({ response, json: snapshot })
  })
  await page.route('**/attachments/*/content', (route) =>
    route.fulfill({ status: 503, json: { error: { code, hint } } }),
  )
}
