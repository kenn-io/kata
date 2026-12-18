import { expect, test } from './fixtures'

test('the Cron page lists jobs, runs and workflows from a browser session', async ({
  page,
  kata,
}) => {
  await kata.seedCron()
  await kata.launch(page, '/kata?view=cron')

  const failed = page.getByRole('row', { name: /Nightly check/ })
  await expect(failed).toContainText('failed')
  await expect(failed).toContainText('example-project')
  await expect(page.getByRole('row', { name: /Weekly digest/ })).toContainText('Never ran')

  // A job opens its runs and the address keeps the filter.
  await page.getByRole('button', { name: 'Nightly check' }).click()
  await expect(page).toHaveURL(/cron_tab=runs&cron_job=/)
  await expect(page.getByRole('row', { name: /check_failed/ })).toBeVisible()
  await page.getByRole('button', { name: 'Nightly check' }).click()
  const drawer = page.getByRole('dialog', { name: 'Run detail' })
  await expect(drawer).toContainText('The example check exited with status 2.')
  await expect(drawer).toContainText('example-runner')
  await page.keyboard.press('Escape')

  await page.reload()
  await expect(page.getByRole('radio', { name: 'Runs' })).toHaveAttribute('aria-checked', 'true')

  await page.getByRole('radio', { name: 'Workflows' }).click()
  const workflow = page.getByRole('row', { name: /Release checks/ })
  await expect(workflow).toContainText('example-project')
  await expect(workflow).toContainText('2')
})

test('the Cron entry in the sidebar opens the page', async ({ page, kata }) => {
  await kata.launch(page)
  await page
    .getByRole('navigation', { name: 'System views' })
    .getByRole('button', { name: 'Cron' })
    .click()
  await expect(page).toHaveURL(/view=cron/)
  await expect(page.getByRole('heading', { name: 'Cron' })).toBeVisible()
  await expect(page.getByText('No cron jobs in readable projects')).toBeVisible()
})
