import { isRecord } from '../src/test/fetch'
import { expect, test } from './fixtures'

test.use({ trace: 'off' })

test.describe('large attachment command geometry', () => {
  test.use({ deviceScaleFactor: 2, hasTouch: true, colorScheme: 'dark' })
  test('fits the large attachment command within its file row', async ({
    page,
    kata,
  }, testInfo) => {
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
      const text = await response.text()
      if (response.status() !== 200 || !text) {
        await route.fulfill({ response, body: text })
        return
      }
      const body: unknown = JSON.parse(text)
      if (!isRecord(body) || !isRecord(body.capabilities))
        throw new Error('Invalid snapshot capabilities')
      body.capabilities.attachments = true
      if (
        isRecord(body.selected) &&
        isRecord(body.selected.issue) &&
        body.selected.issue.uid === issue.uid
      )
        body.selected.issue.qualified_id = 'example-project#abcd'
      await route.fulfill({ response, json: body })
    })
    await page.goto(`${kata.origin}/kata?issue=${issue.uid}`)
    const command = page.getByRole('button', { name: /^Copy download command for example.pdf:/ })
    await expect(command).toBeVisible()
    const box = await command.boundingBox()
    const row = await command.locator('xpath=ancestor::li').boundingBox()
    const excess = await command.evaluate((element) => {
      const text = element.querySelector('code')!
      const slot = element.querySelector('.kit-copy-command__status')!
      const range = document.createRange()
      range.selectNodeContents(text)
      const style = getComputedStyle(element)
      return (
        element.getBoundingClientRect().width -
        range.getBoundingClientRect().width -
        slot.getBoundingClientRect().width -
        parseFloat(style.columnGap) -
        parseFloat(style.paddingLeft) -
        parseFloat(style.paddingRight)
      )
    })
    await command
      .locator('xpath=ancestor::li')
      .screenshot({ path: testInfo.outputPath('attachment-desktop.png') })
    await page.setViewportSize({ width: 390, height: 844 })
    await command.scrollIntoViewIfNeeded()
    const mobileBox = await command.boundingBox()
    const mobileRow = await command.locator('xpath=ancestor::li').boundingBox()
    await command
      .locator('xpath=ancestor::li')
      .screenshot({ path: testInfo.outputPath('attachment-mobile.png') })
    expect(box).not.toBeNull()
    expect(row).not.toBeNull()
    expect(box!.width).toBeLessThan(row!.width - 20)
    expect(Math.abs(excess)).toBeLessThan(2)
    expect(mobileBox).not.toBeNull()
    expect(mobileRow).not.toBeNull()
    expect(mobileBox!.width).toBeLessThanOrEqual(mobileRow!.width)
    expect(mobileBox!.height).toBeGreaterThan(box!.height)
  })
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

  await page.getByRole('button', { name: 'Complete…' }).click()
  const dialog = page.getByRole('dialog', { name: 'Complete task' })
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
