import { randomUUID } from 'node:crypto'

import type { Page } from '@playwright/test'

import { expect, test, type BrowserCredentials, type KataFixture } from './fixtures'

test.use({ trace: 'off', video: 'off', screenshot: 'off' })

// Representative open task counts covering empty, small, and multi-batch
// projects (first batch renders 150 rows).
const projectSizes = [0, 1, 5, 160]

const daemons = [
  { daemon: 'example-local', roundTripMilliseconds: 0 },
  // The daemon switcher proxies every request to a daemon on another host and
  // polls it for changes instead of streaming them.
  { daemon: 'example-remote', roundTripMilliseconds: 100 },
] as const

for (const { daemon, roundTripMilliseconds } of daemons) {
  test(`switching projects on ${daemon} shows the whole list and reveals rows on End`, async ({
    page,
    kata,
  }) => {
    test.setTimeout(120_000)
    const credentials = await kata.launch(page, '/kata?view=inbox')
    const names = await seedProjects(page, kata, credentials, daemon)
    if (daemon !== 'example-local') {
      await page.getByRole('button', { name: 'Switch Kata daemon: example-local' }).click()
      await page.getByRole('menuitemradio', { name: new RegExp(daemon) }).click()
    } else {
      await page.reload()
    }
    await expect(page.locator('.project-select-button', { hasText: names.at(-1)! })).toBeVisible()
    if (roundTripMilliseconds > 0) {
      const session = await page.context().newCDPSession(page)
      await session.send('Network.enable')
      await session.send('Network.emulateNetworkConditions', {
        offline: false,
        latency: roundTripMilliseconds,
        downloadThroughput: -1,
        uploadThroughput: -1,
      })
    }

    for (const round of ['first', 'repeat']) {
      for (const name of names) {
        await switchTo(page, name, round)
      }
    }

    // Reaching the end must still reveal and focus tasks beyond the first batches.
    const rows = page.locator('button.row[data-uid]')
    await rows.first().focus()
    await page.keyboard.press('End')
    await expect.poll(() => rows.count()).toBeGreaterThan(150)
    await expect(rows.last()).toBeFocused()
    await expect(rows.last()).toBeInViewport()
  })
}

// Clicks the project in the sidebar and waits until the list shows that
// project's tasks, its header count equals the sidebar count, and no snapshot
// load is pending.
async function switchTo(page: Page, name: string, round: string): Promise<void> {
  await page.evaluate(
    async ({ name, round, timeout }) => {
      const button = [...document.querySelectorAll<HTMLElement>('.project-select-button')].find(
        (candidate) => candidate.querySelector('.project-name')?.textContent?.trim() === name,
      )
      if (!button) throw new Error(`no sidebar entry for ${name} (${round})`)
      const expected = button.querySelector('.project-count')?.textContent?.trim() ?? ''
      const shown = (): boolean => {
        const header = document.querySelector('h2')
        if (header?.textContent?.trim() !== name) return false
        const count = header.parentElement?.querySelector('.count')?.textContent?.trim()
        if (count !== `${expected} ${expected === '1' ? 'task' : 'tasks'}`) return false
        if (
          [...document.querySelectorAll('.kit-sr-only')].some((node) =>
            node.textContent?.includes('Loading snapshot'),
          )
        ) {
          return false
        }
        const rows = [...document.querySelectorAll<HTMLElement>('button.row[data-uid]')]
        if (expected !== '0' && rows.length === 0) return false
        return rows.every((row) =>
          row.querySelector('.kit-sr-only')?.textContent?.trim().startsWith(`ID ${name}#`),
        )
      }
      return new Promise<void>((resolve, reject) => {
        const deadline = Date.now() + timeout
        button.click()
        const check = (): void => {
          if (shown()) {
            resolve()
          } else if (Date.now() > deadline) {
            reject(new Error(`${name} (${round}) did not render within ${timeout} ms`))
          } else {
            requestAnimationFrame(check)
          }
        }
        requestAnimationFrame(check)
      })
    },
    { name, round, timeout: 10_000 },
  )
}

async function seedProjects(
  page: Page,
  kata: KataFixture,
  credentials: BrowserCredentials,
  daemon: string,
): Promise<string[]> {
  // The browser gateway forwards requests for another configured daemon.
  const prefix = daemon === 'example-local' ? '' : '/api/v1/ui/proxy'
  const headers = daemon === 'example-local' ? {} : { 'X-Kata-Web-Daemon': daemon }
  const names: string[] = []
  for (const [index, size] of projectSizes.entries()) {
    const name = `example-area-${String(index + 1).padStart(2, '0')}`
    names.push(name)
    const created = await kata.request(
      page,
      credentials,
      'POST',
      `${prefix}/api/v1/projects`,
      { actor: 'user-a', name },
      headers,
    )
    expect(created.ok()).toBe(true)
    const { project } = (await created.json()) as { project: { id: number } }
    let parentUID: string | undefined
    const create = async (task: number): Promise<void> => {
      const response = await kata.request(
        page,
        credentials,
        'POST',
        `${prefix}/api/v1/projects/${project.id}/issues`,
        {
          actor: 'user-a',
          force_new: true,
          title: `Example task ${task} in ${name}`,
          body: `Synthetic body for task ${task}.`,
          owner: ['user-a', 'user-b', 'user-c'][task % 3],
          priority: task % 4,
          labels: task % 5 === 0 ? ['planning'] : task % 7 === 0 ? ['delivery', 'review'] : [],
          ...(parentUID && task % 8 === 0
            ? { links: [{ type: 'parent', to_ref: parentUID }] }
            : {}),
        },
        { ...headers, 'Idempotency-Key': randomUUID() },
      )
      if (!response.ok()) throw new Error(`issue seed failed with status ${response.status()}`)
      if (task === 0) parentUID = ((await response.json()) as { issue: { uid: string } }).issue.uid
    }
    if (size > 0) await create(0)
    for (let start = 1; start < size; start += 32) {
      await Promise.all(
        Array.from({ length: Math.min(32, size - start) }, (_, offset) => create(start + offset)),
      )
    }
  }
  return names
}
