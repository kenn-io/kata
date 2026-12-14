import { readFile } from 'node:fs/promises'
import { join } from 'node:path'
import { expect, test } from '@playwright/test'

test('repository dialog browses folders and retains typed paths during refresh', async ({
  page,
}, testInfo) => {
  const runtime = JSON.parse(
    await readFile(join(process.cwd(), '..', '.kata-web-dev', 'active.json'), 'utf8'),
  ) as { publicOrigin: string }
  let releaseRefresh: (() => void) | undefined
  let holdRefresh = false
  await page.route('**/api/v1/ui/folders*', async (route) => {
    const path = new URL(route.request().url()).searchParams.get('path') ?? '/example'
    if (holdRefresh) {
      holdRefresh = false
      await new Promise<void>((resolve) => (releaseRefresh = resolve))
    }
    await route.fulfill({
      json: {
        path,
        parent: path === '/example' ? '/' : '/example',
        folders: path === '/example' ? [{ name: 'repo', path: '/example/repo' }] : [],
      },
    })
  })
  await page.goto(`${runtime.publicOrigin}/kata?view=all-open`)
  await page.getByRole('button', { name: 'Add repository', exact: true }).first().click()
  const dialog = page.getByRole('dialog', { name: 'Add repository' })
  const path = dialog.getByRole('textbox', { name: 'Folder path' })
  await expect(path).toHaveValue('/example')
  await expect(dialog.getByRole('button', { name: 'Link', exact: true })).toBeDisabled()
  await dialog.getByRole('button', { name: 'repo', exact: true }).click()
  await expect(path).toHaveValue('/example/repo')
  await expect(dialog.getByText('No folders here.')).toBeVisible()
  await dialog.getByRole('button', { name: 'Up', exact: true }).click()
  await expect(path).toHaveValue('/example')
  holdRefresh = true
  await dialog.getByRole('button', { name: 'Refresh', exact: true }).click()
  await expect.poll(() => releaseRefresh !== undefined).toBe(true)
  await path.fill('/example/typed-repo')
  releaseRefresh!()
  await expect(dialog.locator('fieldset')).toHaveAttribute('aria-busy', 'false')
  await expect(path).toHaveValue('/example/typed-repo')
  for (const width of [1280, 390]) {
    await page.setViewportSize({ width, height: 900 })
    await expect(dialog.getByRole('button', { name: 'repo', exact: true })).toBeVisible()
    const box = await dialog.boundingBox()
    expect(box).not.toBeNull()
    expect(box!.x).toBeGreaterThanOrEqual(0)
    expect(box!.x + box!.width).toBeLessThanOrEqual(width)
    await page.screenshot({ path: testInfo.outputPath(`repository-${width}.png`) })
  }
  await dialog.getByRole('button', { name: 'Cancel', exact: true }).click()
  await expect(dialog).toHaveCount(0)
})
