import type { Request } from '@playwright/test'

import { isRecord } from '../src/test/fetch'
import { expect, test } from './fixtures'

test.use({ trace: 'off' })

const telemetryPath = '/api/v1/ui/telemetry'

function telemetryEvent(request: Request): unknown {
  const body: unknown = request.postDataJSON()
  return isRecord(body) ? body.event : undefined
}

test('the web UI reports app_opened once per UTC day to the serving daemon', async ({
  page,
  kata,
}) => {
  const requests: Request[] = []
  page.on('request', (request) => {
    if (
      request.method() === 'POST' &&
      new URL(request.url()).pathname === telemetryPath &&
      telemetryEvent(request) === 'app_opened'
    ) {
      requests.push(request)
    }
  })
  const isTelemetry = (response: { url(): string; request(): Request }) =>
    new URL(response.url()).pathname === telemetryPath &&
    response.request().method() === 'POST' &&
    telemetryEvent(response.request()) === 'app_opened'
  await page.clock.install({ time: Date.now() })

  const firstResponse = page.waitForResponse(isTelemetry)
  await kata.launch(page)
  const first = await firstResponse
  expect(first.status()).toBe(202)
  expect(await first.json()).toEqual({ status: 'disabled' })
  expect(first.request().postDataJSON()).toEqual({
    event: 'app_opened',
    properties: { surface: 'web' },
  })
  expect(new URL(first.url()).origin).toBe(kata.origin)

  const reloadedSnapshot = page.waitForResponse((response) =>
    new URL(response.url()).pathname.endsWith('/api/v1/ui/snapshot'),
  )
  await page.reload()
  await reloadedSnapshot
  await expect(page.getByRole('region', { name: 'Kata workspace' })).toBeVisible()
  expect(requests).toHaveLength(1)

  const now = new Date(await page.evaluate(() => Date.now()))
  const nextMidnight = Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate() + 1)
  await page.clock.setSystemTime(nextMidnight + 60_000)
  const secondResponse = page.waitForResponse(isTelemetry)
  await page.evaluate(() => window.dispatchEvent(new Event('focus')))
  const second = await secondResponse
  expect(second.status()).toBe(202)
  expect(second.request().postDataJSON()).toEqual({
    event: 'app_opened',
    properties: { surface: 'web' },
  })
  expect(requests).toHaveLength(2)
})
