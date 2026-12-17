import { expect, test } from './fixtures'

test('Logbook keeps the selection and reaches older history past 1,000 closes', async ({
  page,
  kata,
}) => {
  kata.seedLogbook()
  await kata.launch(page, '/kata?view=logbook')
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
  await page.getByRole('button', { name: 'Load all' }).click()
  await expect(page.getByText('1000 of 1001 closed tasks')).toBeHidden()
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
