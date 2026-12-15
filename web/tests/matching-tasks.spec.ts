import { expect, test } from './fixtures'

test('New task lists matching tasks and adds a duplicate of a closed one anyway', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const seeded = await kata.seedIssue(page, credentials, { title: 'Buy milk' })
  const closed = await kata.request(
    page,
    credentials,
    'POST',
    `/api/v1/projects/${kata.projectID}/issues/${seeded.uid}/actions/close`,
    {
      actor: 'user-a',
      reason: 'done',
      message: 'Bought it.',
      evidence: [{ type: 'test', command: 'true' }],
    },
  )
  expect(closed.ok()).toBe(true)
  await page.goto(`${kata.origin}/kata`)
  await page.getByRole('button', { name: 'New task' }).first().click()
  const dialog = page.getByRole('dialog', { name: 'New task' })
  await dialog.getByRole('textbox', { name: 'Quick capture' }).fill('Buy milk')
  await dialog.getByRole('combobox', { name: /^Project:/ }).click()
  await page.getByRole('option', { name: 'example-project' }).click()
  await dialog.getByRole('button', { name: 'Add', exact: true }).click()
  await expect(dialog.getByRole('status')).toHaveText('Matches 1 existing task')
  await expect(
    dialog.getByRole('link', { name: new RegExp(`${seeded.short_id}\\s+Buy milk`) }),
  ).toBeVisible()
  await dialog.getByRole('button', { name: 'Add anyway' }).click()
  await expect(dialog).toBeHidden()
  await expect
    .poll(async () => {
      const snapshot = await kata.snapshot(page, credentials, 'view=all-open&status=all')
      const rows = (snapshot.collection ?? []) as { title: string }[]
      return rows.filter((row) => row.title === 'Buy milk').length
    })
    .toBe(2)
})

test('a matching task link opens that task on the selected daemon in a new tab', async ({
  page,
  kata,
}) => {
  await kata.launch(page)
  await page.getByRole('button', { name: 'Switch Kata daemon: example-local' }).click()
  await page.getByRole('menuitemradio', { name: /example-remote/ }).click()
  await expect(page.getByRole('button', { name: /Remote daemon task/ })).toBeVisible()
  await page.getByRole('button', { name: 'New task' }).first().click()
  const dialog = page.getByRole('dialog', { name: 'New task' })
  await dialog.getByRole('textbox', { name: 'Quick capture' }).fill('Remote daemon task')
  await dialog.getByRole('button', { name: 'Add', exact: true }).click()
  const link = dialog.getByRole('link', { name: /Remote daemon task/ })
  await expect(link).toBeVisible()
  const href = await link.getAttribute('href')
  expect(href).toContain('#daemon=example-remote')

  const tab = await page.context().newPage()
  await tab.goto(`${kata.origin}${href}`)
  await expect(tab.getByRole('heading', { name: 'Remote daemon task' })).toBeVisible()
})
