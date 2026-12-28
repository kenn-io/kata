import { expect, test } from './fixtures'

test('opening a task reuses the current list', async ({ page, kata }) => {
  const credentials = await kata.launch(page)
  await kata.seedIssue(page, credentials, { title: 'Another task' })
  const task = await kata.seedIssue(page, credentials, { title: 'Selected task' })
  const response = page.waitForResponse(
    (r) => new URL(r.url()).searchParams.get('selected_issue_uid') === task.uid,
  )
  await page.getByRole('button', { name: /Selected task/ }).click()
  const body: unknown = await (await response).json()
  expect(body).toMatchObject({
    collection: [],
    collection_links: [],
    selected: { issue: { uid: task.uid } },
  })
  await expect(page.getByRole('button', { name: /Another task/ })).toBeVisible()
  await expect(page.getByRole('heading', { name: 'Selected task', exact: true })).toBeVisible()
})
