import { spawnSync } from 'node:child_process'
import type { Page } from '@playwright/test'

import { isRecord } from '../src/test/fetch'
import { expect, test, type BrowserCredentials, type KataFixture } from './fixtures'

async function enableSync(page: Page, kata: KataFixture, actor: string): Promise<void> {
  const login = await page.request.post(`${kata.origin}/api/v1/ui/session/login`, {
    headers: { Origin: kata.origin },
    data: { token: 'example-local-token', return_path: '/kata' },
  })
  expect(login.ok()).toBe(true)
  const owner = (await login.json()) as BrowserCredentials
  const enabled = await kata.request(
    page,
    owner,
    'POST',
    `/api/v1/projects/${kata.projectID}/federation/enable`,
    { actor },
  )
  expect(enabled.ok()).toBe(true)
  kata.recordSyncDiagnosticError()
}

test.describe('shared sync command geometry', () => {
  test.use({ deviceScaleFactor: 2, hasTouch: true, colorScheme: 'dark' })
  test('fits a shared sync command to its text', async ({
    page,
    diagnosticKata: kata,
  }, testInfo) => {
    await page.setViewportSize({ width: 1920, height: 900 })
    await kata.prepareSyncDiagnostic('demo')
    await kata.launch(page, `/kata?scope=${kata.projectUID}`)
    await enableSync(page, kata, 'example-owner')
    await page.reload()
    await page.getByRole('button', { name: 'Sync failed' }).click()
    const panel = page.getByRole('dialog', { name: 'Project sync' })
    const command = panel.getByRole('button', { name: /^Copy command:/ })
    await expect(command).toBeVisible()
    const box = await command.boundingBox()
    const container = await panel.locator('.sync-attention').boundingBox()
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
    await panel.screenshot({ path: testInfo.outputPath('sync-desktop.png') })
    await page.setViewportSize({ width: 390, height: 844 })
    const mobileBox = await command.boundingBox()
    const mobileContainer = await panel.locator('.sync-attention').boundingBox()
    await panel.screenshot({ path: testInfo.outputPath('sync-mobile.png') })
    expect(box).not.toBeNull()
    expect(container).not.toBeNull()
    expect(box!.width).toBeLessThan(container!.width - 20)
    expect(Math.abs(excess)).toBeLessThan(2)
    expect(mobileBox).not.toBeNull()
    expect(mobileContainer).not.toBeNull()
    expect(mobileBox!.width).toBeLessThanOrEqual(mobileContainer!.width)
    expect(mobileBox!.height).toBeGreaterThan(box!.height)
  })
})

test('keeps the sync panel aligned when the task count grows', async ({
  page,
  diagnosticKata: kata,
}) => {
  await kata.prepareSyncDiagnostic()
  const credentials = await kata.launch(page, `/kata?scope=${kata.projectUID}`)
  await enableSync(page, kata, 'example-owner')
  for (let i = 0; i < 9; i++) await kata.seedIssue(page, credentials, { title: `Task ${i}` })
  await page.reload()
  const chip = page.getByRole('button', { name: 'Sync failed' })
  const panel = page.getByRole('dialog', { name: 'Project sync' })
  await expect(page.getByText('9 tasks', { exact: true })).toBeVisible()
  await chip.click()
  const before = await chip.boundingBox()
  await kata.seedIssue(page, credentials, { title: 'Task 9' })
  await expect(page.getByText('10 tasks', { exact: true })).toBeVisible()
  await expect
    .poll(async () => {
      const button = await chip.boundingBox()
      const dialog = await panel.boundingBox()
      return button && dialog ? Math.abs(button.x - dialog.x) : Infinity
    })
    .toBeLessThan(1)
  expect((await chip.boundingBox())?.x).not.toBe(before?.x)
})

test('project readers see sync diagnostics with bounded embedding summaries at narrow widths', async ({
  page,
  diagnosticKata: kata,
}, testInfo) => {
  await kata.prepareSyncDiagnostic()
  const statusPath = `/api/v1/projects/${kata.projectID}/federation/status`
  const initialStatus = page.waitForResponse(
    (response) => new URL(response.url()).pathname === statusPath,
  )
  const local = await kata.launch(page, `/kata?scope=${kata.projectUID}`)
  const chip = page.getByRole('button', { name: 'Sync failed' })
  const region = page.getByRole('dialog', { name: 'Project sync' })
  const localStatus = await initialStatus
  expect(localStatus.ok()).toBe(true)
  expect(((await localStatus.json()) as { statuses: unknown[] }).statuses).toEqual([])
  expect((await kata.request(page, local, 'GET', statusPath)).ok()).toBe(true)
  await page.evaluate(
    () =>
      new Promise<void>((resolve) =>
        requestAnimationFrame(() => requestAnimationFrame(() => resolve())),
      ),
  )
  await expect(
    page.getByRole('button', {
      name: /^(No changes to send|Sync failed|Sync disabled|Sync status unavailable|\d+ to sync)$/,
    }),
  ).toHaveCount(0)
  expect((await kata.request(page, local, 'GET', '/api/v1/federation/status')).status()).toBe(403)
  expect(
    (
      await kata.request(
        page,
        local,
        'POST',
        `/api/v1/projects/${kata.projectID}/federation/enable`,
        { actor: 'example-member' },
      )
    ).status(),
  ).toBe(403)
  await enableSync(page, kata, 'example-owner')
  const statusRead = page.waitForResponse(
    (response) => new URL(response.url()).pathname === statusPath,
  )
  await page.reload()
  const browserBody = await (await statusRead).text()
  expect(browserBody).not.toContain('example sync failure')
  expect(browserBody).not.toContain('example held-back batch failure')
  await chip.click()
  await expect(region.getByText('Sync failed', { exact: true })).toBeVisible()
  await expect(region.getByText('unconfigured')).toBeVisible()

  // This response fixture covers browser rendering; native artifact reuse,
  // paid-call counts and PG authorization are proved in their backend suites.
  await page.route(`**${statusPath}*`, async (route) => {
    const response = await route.fetch()
    const data: unknown = await response.json()
    const statuses = isRecord(data) ? data.statuses : undefined
    const status: unknown = Array.isArray(statuses) ? statuses[0] : undefined
    if (!isRecord(status)) throw new Error('federation status response has no project status')
    status.embedding = {
      state: 'limited',
      artifact_limit: 32,
      limited: true,
      producer: {
        producer_instance_uid: '01J00000000000000000000003',
        recipe: { model: 'example-model', dimensions: 2 },
      },
      artifacts: [{ state: 'generated' }, { state: 'reused' }, { state: 'stored_unindexed' }],
    }
    await route.fulfill({ response, json: data })
  })
  await region.getByRole('button', { name: 'Refresh' }).click()
  await expect(
    region.getByText('Embeddings', { exact: true }).locator('xpath=following-sibling::dd[1]'),
  ).toHaveText('limited')
  await expect(region.getByText('1 generated · 1 reused · 1 without index')).toBeVisible()
  await page
    .context()
    .grantPermissions(['clipboard-read', 'clipboard-write'], { origin: kata.origin })
  for (const [shell, label] of [
    ['bash', 'Bash/Zsh'],
    ['pwsh', 'PowerShell'],
  ] as const) {
    await test.step(`Run the ${label} diagnostic`, async (step) => {
      if (shell === 'pwsh') {
        const probe = spawnSync('pwsh', ['-NoProfile', '-NonInteractive', '-Command', 'exit 0'])
        step.skip(
          probe.error !== undefined && 'code' in probe.error && probe.error.code === 'ENOENT',
          'PowerShell is not installed',
        )
        if (probe.error) throw probe.error
        expect(probe.status).toBe(0)
      }
      await region.getByRole('radio', { name: label, exact: true }).click()
      const copy = region.getByRole('button', { name: new RegExp(`^Copy ${label} command:`) })
      const expected = await copy.locator('code').innerText()
      await copy.click()
      await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe(expected)
      const command = await page.evaluate(() => navigator.clipboard.readText())
      const diagnostic = kata.runSyncDiagnostic(shell, command)
      expect(diagnostic).toContain('example sync failure')
      expect(diagnostic).toContain('example held-back batch failure')
      if (shell === 'pwsh') {
        expect(kata.runSyncDiagnostic(shell, command, true)).toContain('example sync failure')
      }
    })
  }
  for (const width of [1280, 390]) {
    await page.setViewportSize({ width, height: 1000 })
    await expect(region.getByText('1 generated · 1 reused · 1 without index')).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(
      width,
    )
    await page.screenshot({
      path: testInfo.outputPath(`project-sync-${width}.png`),
      fullPage: true,
    })
  }
  // The embedding fixture ends here, so the last read comes from the daemon.
  await page.unrouteAll({ behavior: 'wait' })
  kata.clearSyncDiagnosticError()
  const clearedRead = page.waitForResponse(
    (response) => new URL(response.url()).pathname === statusPath,
  )
  await region.getByRole('button', { name: 'Refresh' }).click()
  // The attention block also disappears while the read is pending, so wait for
  // the read and the status it renders.
  expect((await clearedRead).ok()).toBe(true)
  await expect(region.getByText('Sync disabled', { exact: true })).toBeVisible()
  await expect(region.getByRole('button', { name: /Copy .* command/ })).toHaveCount(0)
})
