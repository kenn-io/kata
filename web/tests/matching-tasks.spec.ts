import { expect, test } from './fixtures'

test('New task warns about matching tasks and adds a duplicate of a closed one on a second Add', async ({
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
    { actor: 'user-a', reason: 'done' },
  )
  expect(closed.ok()).toBe(true)
  await page.goto(`${kata.origin}/kata`)
  await page.getByRole('button', { name: 'New task' }).first().click()
  const dialog = page.getByRole('dialog', { name: 'New task' })
  await dialog.getByRole('textbox', { name: 'Quick capture' }).fill('Buy milk')
  await dialog.getByRole('combobox', { name: /^Project:/ }).click()
  await page.getByRole('option', { name: 'example-project' }).click()
  await dialog.getByRole('button', { name: 'Add', exact: true }).click()
  await expect(dialog.getByRole('status')).toContainText('Matches 1 existing task')
  await expect(dialog.getByRole('button', { name: 'Add anyway' })).toHaveCount(0)
  await expect(
    dialog.getByRole('link', { name: new RegExp(`${seeded.short_id}\\s+Buy milk`) }),
  ).toBeVisible()
  await dialog.getByRole('button', { name: 'Add', exact: true }).click()
  await expect(dialog).toBeHidden()
  await expect
    .poll(async () => {
      const snapshot = await kata.snapshot(page, credentials, 'view=all-open&status=all')
      const rows = (snapshot.collection ?? []) as { title: string }[]
      return rows.filter((row) => row.title === 'Buy milk').length
    })
    .toBe(2)
})

test('The Board lists matching tasks and adds a card for a closed one on a second Add', async ({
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
    { actor: 'user-a', reason: 'done' },
  )
  expect(closed.ok()).toBe(true)
  await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}&layout=board`)
  await page.getByRole('button', { name: 'Add card to Open' }).click()
  const draft = page.getByRole('textbox', { name: 'New card in Open' })
  await draft.fill('Buy milk')
  await page.getByRole('button', { name: 'Add', exact: true }).click()
  await expect(
    page.getByRole('status').filter({ hasText: 'Matches 1 existing task' }),
  ).toBeVisible()
  await expect(
    page.getByRole('link', { name: new RegExp(`${seeded.short_id}\\s+Buy milk`) }),
  ).toBeVisible()
  await expect(page.getByRole('alert')).toHaveCount(0)
  await page.getByRole('link', { name: new RegExp(`${seeded.short_id}\\s+Buy milk`) }).click()
  const drawer = page.getByRole('dialog', { name: 'Issue detail' })
  await expect(drawer).toBeVisible()
  await drawer.getByRole('button', { name: 'Close' }).click()
  await expect(drawer).toBeHidden()
  await expect(draft).toHaveValue('Buy milk')
  await expect(
    page.getByRole('status').filter({ hasText: 'Matches 1 existing task' }),
  ).toBeVisible()
  await page.getByRole('button', { name: 'Add', exact: true }).click()
  await expect(page.getByRole('link', { name: new RegExp(seeded.short_id) })).toHaveCount(0)
  await expect
    .poll(async () => {
      const snapshot = await kata.snapshot(page, credentials, 'view=all-open&status=all')
      const rows = (snapshot.collection ?? []) as { title: string; status: string }[]
      return rows
        .filter((row) => row.title === 'Buy milk')
        .map((row) => row.status)
        .sort()
    })
    .toEqual(['closed', 'open'])
})
