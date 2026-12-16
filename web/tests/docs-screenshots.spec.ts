import { mkdir, writeFile } from 'node:fs/promises'
import { join } from 'node:path'

import { expect, test } from './fixtures'

const outputRoot = process.env.KATA_DOCS_SCREENSHOT_DIR

const FIXED_NOW_ISO = '2026-08-08T12:00:00.000Z'
const FIXED_NOW_DATE = new Date(FIXED_NOW_ISO)
const FIXED_SESSION_EXPIRY_ISO = '2026-08-09T12:00:00.000Z'
const FIXED_NEXT_OCCURRENCE = '2026-08-10'
const FIXED_REMOTE_DAEMON_URL = 'http://example-remote.localhost:7777'
const FIXED_COMMENT_TIME_ISO = '2026-08-08T11:59:59.000Z'
const COMMENT_HANDLE_RE = /^c:[0-9a-hjkmnp-tv-z]+$/i
const RAW_ULID_RE = /01[0-9A-HJKMNP-TV-Z]{24}/
const LOOPBACK_PORT_RE = /127\.0\.0\.1:\d+/

interface StableIssueState {
  shortID: string
  qualifiedID: string
  createdAt: string
  updatedAt: string
  closedAt?: string
}

test.skip(!outputRoot, 'documentation screenshots run only through the screenshot generator')

test.use({
  trace: 'off',
  colorScheme: 'dark',
  reducedMotion: 'reduce',
  locale: 'en-US',
  timezoneId: 'UTC',
  viewport: { width: 1440, height: 960 },
  deviceScaleFactor: 1,
  launchOptions: {
    ignoreDefaultArgs: ['--enable-unsafe-swiftshader'],
    args: [
      '--use-gl=disabled',
      '--disable-gpu',
      '--disable-gpu-compositing',
      '--disable-gpu-rasterization',
      '--disable-partial-raster',
      '--disable-checker-imaging',
      '--disable-accelerated-2d-canvas',
      '--disable-software-rasterizer',
      '--disable-skia-runtime-opts',
      '--disable-zero-copy',
      '--num-raster-threads=1',
      '--force-color-profile=srgb',
    ],
  },
})

test('captures stable Web UI documentation states from synthetic issues', async ({
  page,
  kata,
}) => {
  test.setTimeout(60_000)
  if (!outputRoot) throw new Error('KATA_DOCS_SCREENSHOT_DIR is required')
  const outputDir = join(outputRoot, 'web-ui')
  await mkdir(outputDir, { recursive: true })

  const issuesByUID = new Map<string, StableIssueState>()
  const commentHandlesByUID = new Map<string, string>()

  const registerIssue = (
    uid: string,
    shortID: string,
    createdAt: string,
    updatedAt = createdAt,
    closedAt?: string,
  ): void => {
    issuesByUID.set(uid, {
      shortID,
      qualifiedID: `example-project#${shortID}`,
      createdAt,
      updatedAt,
      ...(closedAt ? { closedAt } : {}),
    })
  }

  const stableCommentHandle = (uid: string | undefined): string => {
    const key = uid || `comment-${commentHandlesByUID.size + 1}`
    let handle = commentHandlesByUID.get(key)
    if (!handle) {
      handle = `c:note${String(commentHandlesByUID.size + 1).padStart(2, '0')}`
      commentHandlesByUID.set(key, handle)
    }
    return handle
  }

  const normalizeAPIValue = (value: unknown, urlPath: string): unknown => {
    if (Array.isArray(value)) return value.map((item) => normalizeAPIValue(item, urlPath))
    if (!value || typeof value !== 'object') return value

    const record = value as Record<string, unknown>
    const out: Record<string, unknown> = {}
    for (const [key, entry] of Object.entries(record)) {
      out[key] = normalizeAPIValue(entry, urlPath)
    }

    let timestampsHandled = false

    if (typeof out.uid === 'string') {
      const stable = issuesByUID.get(out.uid)
      if (stable) {
        if ('short_id' in out) out.short_id = stable.shortID
        if ('qualified_id' in out) out.qualified_id = stable.qualifiedID
        if ('created_at' in out) out.created_at = stable.createdAt
        if ('updated_at' in out) out.updated_at = stable.updatedAt
        if ('closed_at' in out && typeof out.closed_at === 'string') {
          out.closed_at = stable.closedAt ?? stable.updatedAt
        }
        timestampsHandled = true
      }
    }
    if (typeof out.issue_uid === 'string') {
      const stable = issuesByUID.get(out.issue_uid)
      if (stable && 'issue_short_id' in out) out.issue_short_id = stable.shortID
    }
    if (typeof out.related_issue_uid === 'string') {
      const stable = issuesByUID.get(out.related_issue_uid)
      if (stable && 'related_issue_short_id' in out) out.related_issue_short_id = stable.shortID
    }
    if (typeof out.from_issue_uid === 'string') {
      const stable = issuesByUID.get(out.from_issue_uid)
      if (stable && 'from_qualified_id' in out) out.from_qualified_id = stable.qualifiedID
    }
    if (typeof out.to_issue_uid === 'string') {
      const stable = issuesByUID.get(out.to_issue_uid)
      if (stable && 'to_qualified_id' in out) out.to_qualified_id = stable.qualifiedID
    }

    if (typeof out.handle === 'string' && COMMENT_HANDLE_RE.test(out.handle)) {
      out.handle = stableCommentHandle(typeof out.uid === 'string' ? out.uid : undefined)
      if ('created_at' in out) out.created_at = FIXED_COMMENT_TIME_ISO
      if ('updated_at' in out && typeof out.updated_at === 'string') {
        out.updated_at = FIXED_COMMENT_TIME_ISO
      }
      timestampsHandled = true
    }

    if (out.id === 'example-remote' && typeof out.url === 'string') {
      out.url = FIXED_REMOTE_DAEMON_URL
    }

    if ('rrule' in out) {
      if ('next_occurrence_key' in out) out.next_occurrence_key = FIXED_NEXT_OCCURRENCE
      if ('created_at' in out) out.created_at = FIXED_NOW_ISO
      if ('updated_at' in out) out.updated_at = FIXED_NOW_ISO
      timestampsHandled = true
    }

    if (urlPath.includes('/api/v1/ui/session') && typeof out.expires_at === 'string') {
      out.expires_at = FIXED_SESSION_EXPIRY_ISO
    }

    if (!timestampsHandled) {
      for (const field of ['created_at', 'updated_at', 'fetched_at', 'closed_at'] as const) {
        if (typeof out[field] === 'string' && out[field] !== '') {
          out[field] = FIXED_NOW_ISO
        }
      }
    }

    return out
  }

  // Freeze browser Date reads to a fixed constant and normalize API responses
  // before Svelte lays out or renders any element.
  await page.clock.setFixedTime(FIXED_NOW_DATE)
  await page.route('**/api/v1/**', async (route) => {
    const url = new URL(route.request().url())
    const accept = route.request().headers().accept ?? ''
    if (url.pathname.endsWith('/api/v1/events/stream') || accept.includes('text/event-stream')) {
      await route.continue()
      return
    }
    const response = await route.fetch()
    const contentType = response.headers()['content-type'] ?? ''
    if (!contentType.includes('json')) {
      await route.fulfill({ response })
      return
    }
    const body = (await response.json()) as unknown
    await route.fulfill({ response, json: normalizeAPIValue(body, url.pathname) })
  })

  const credentials = await kata.launch(page)
  const parent = await kata.seedIssue(page, credentials, {
    title: 'Prepare example release',
    body: [
      '## Release checklist',
      '',
      'Coordinate the **example** rollout across the CLI and browser application.',
      '',
      '- Confirm the synthetic build',
      '- Review the public guide',
    ].join('\n'),
    owner: 'user-a',
    labels: ['release', 'planning'],
    priority: 1,
    metadata: { checklist: [] },
  })
  const child = await kata.seedIssue(page, credentials, {
    title: 'Document browser workflows',
    owner: 'user-b',
    labels: ['docs'],
    priority: 2,
    links: [{ type: 'parent', to_ref: parent.uid }],
  })
  const blocker = await kata.seedIssue(page, credentials, {
    title: 'Verify example packages',
    labels: ['release'],
    links: [{ type: 'blocks', to_ref: parent.uid }],
  })
  const related = await kata.seedIssue(page, credentials, {
    title: 'Coordinate example announcement',
    labels: ['communication'],
    links: [{ type: 'related', to_ref: parent.uid }],
  })

  registerIssue(parent.uid, 'prep', '2026-08-08T11:59:50.000Z')
  registerIssue(child.uid, 'docs', '2026-08-08T11:59:51.000Z')
  registerIssue(blocker.uid, 'pkgs', '2026-08-08T11:59:52.000Z')
  registerIssue(related.uid, 'news', '2026-08-08T11:59:53.000Z')

  const recurrence = await kata.request(
    page,
    credentials,
    'POST',
    `/api/v1/projects/${kata.projectID}/recurrences`,
    {
      actor: 'user-a',
      rrule: 'FREQ=WEEKLY;COUNT=4',
      dtstart: '2026-08-03',
      timezone: 'America/Chicago',
      template: {
        title: 'Weekly example review',
        body: 'Review the neutral example release.',
        labels: ['routine'],
        metadata: {},
      },
    },
  )
  expect(recurrence.status()).toBe(201)

  await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}`)
  await expect(page.getByRole('button', { name: /Prepare example release/ })).toBeVisible()
  await expect(page.getByRole('button', { name: /1 repeating task/i })).toBeVisible()
  await page.getByRole('button', { name: /Prepare example release/ }).press('ArrowRight')
  await expect(page.getByRole('button', { name: /Document browser workflows/ })).toBeVisible()
  await expect(page.getByRole('button', { name: /^example-project \d+$/ })).toBeVisible()
  await capture(page, join(outputDir, 'workspace.png'))

  await page.goto(`${kata.origin}/kata?issue=${parent.uid}`)
  await page.getByRole('button', { name: 'Display' }).click()
  await page.getByRole('radio', { name: 'Beside list' }).click()
  await page.keyboard.press('Escape')
  await expect(page.getByRole('separator', { name: 'Resize Kata panes' })).toBeVisible()
  await page.evaluate(() => {
    document.documentElement.style.zoom = '0.875'
  })
  issuesByUID.get(parent.uid)!.updatedAt = '2026-08-08T11:59:56.000Z'
  await page.getByRole('button', { name: 'Add comment' }).click()
  await page
    .getByRole('textbox', { name: 'Comment' })
    .fill('The synthetic release is ready for documentation review.')
  await page.getByRole('button', { name: 'Add comment' }).click()
  await expect(
    page.getByText('The synthetic release is ready for documentation review.'),
  ).toBeVisible()
  await expect(page.getByText('c:note01')).toBeVisible()
  await page.getByRole('button', { name: 'Add item' }).click()
  await page.getByRole('textbox', { name: 'New checklist item' }).fill('Verify example build')
  await page.getByRole('textbox', { name: 'New checklist item' }).press('Enter')
  await expect(page.getByRole('checkbox', { name: 'Verify example build' })).toBeVisible()
  await expect(page.getByRole('region', { name: 'Description' })).toContainText('Release checklist')
  await expect(page.getByRole('region', { name: 'Links' })).toContainText(
    /Document browser workflows|Verify example packages|Coordinate example announcement/,
  )
  await expect(page.getByLabel('Properties')).toContainText('Repeats')
  await expect(page.getByText(/Created Aug 8 by/)).toBeVisible()
  await capture(page, join(outputDir, 'issue-detail.png'))

  const unlink = await kata.request(
    page,
    credentials,
    'PATCH',
    `/api/v1/projects/${kata.projectID}/issues/${parent.uid}`,
    { actor: 'user-a', links_delta: { remove_related: [related.uid] } },
  )
  expect(unlink.ok()).toBe(true)

  await page.evaluate(() => {
    document.documentElement.style.zoom = ''
  })
  await page.getByRole('button', { name: 'Display' }).click()
  await page.getByRole('radio', { name: 'Beside list' }).click()
  await page.keyboard.press('Escape')
  await page.goto(`${kata.origin}/kata?issue=${parent.uid}&graph=1`)
  const graph = page.getByRole('region', { name: 'Reachable task graph' })
  await expect(graph).toBeVisible()
  await expect(graph.getByRole('button', { name: /Prepare example release/ })).toBeVisible()
  await expect(graph.getByRole('button', { name: /Document browser workflows/ })).toBeVisible()
  await expect(graph.getByRole('button', { name: /Verify example packages/ })).toBeVisible()
  await page.waitForFunction(
    () =>
      (
        window as Window & {
          __kata_graph_debug?: { snapshot: () => { latestGraph?: { layoutReady?: boolean } } }
        }
      ).__kata_graph_debug?.snapshot().latestGraph?.layoutReady === true,
  )
  await capture(page, join(outputDir, 'relationships.png'))

  await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}`)
  await expect(page.getByRole('button', { name: /1 repeating task/i })).toBeVisible()
  await page.getByRole('button', { name: 'Switch Kata daemon: example-local' }).click()
  await expect(page.getByRole('menuitemradio', { name: /example-local/ })).toBeVisible()
  await expect(page.getByRole('menuitemradio', { name: /example-remote/ })).toBeVisible()
  await expect(page.getByRole('menuitemradio', { name: /example-remote/ })).not.toContainText(
    /unreachable|needs auth|update required/i,
  )
  await capture(page, join(outputDir, 'daemon-switcher.png'))

  const attention = await kata.seedIssue(page, credentials, {
    title: 'Confirm staging rollout window',
    owner: 'user-b',
    labels: ['release'],
    priority: 1,
    metadata: {
      'work.attention': 'needs-human',
      'work.attention_msg': 'Choose a maintenance window before tagging.',
    },
  })
  const completed = await kata.seedIssue(page, credentials, {
    title: 'Publish release checklist',
    owner: 'user-a',
    labels: ['docs'],
    priority: 2,
  })
  const closed = await kata.request(
    page,
    credentials,
    'POST',
    `/api/v1/projects/${kata.projectID}/issues/${completed.uid}/actions/close`,
    {
      actor: 'user-a',
      reason: 'done',
      message: 'Published the release checklist and verified links.',
      evidence: [{ type: 'test', command: 'make docs-check' }],
    },
  )
  expect(closed.ok()).toBe(true)

  registerIssue(attention.uid, 'attn', '2026-08-08T11:59:57.000Z')
  registerIssue(
    completed.uid,
    'done',
    '2026-08-08T11:59:58.000Z',
    '2026-08-08T11:59:58.000Z',
    '2026-08-08T11:59:58.000Z',
  )

  await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}&layout=board`)
  await expect(page.getByRole('heading', { name: /^Open\b/ })).toBeVisible()
  await expect(page.getByRole('heading', { name: /^In progress\b/ })).toBeVisible()
  await expect(page.getByRole('heading', { name: /^Needs attention\b/ })).toBeVisible()
  await expect(page.getByRole('heading', { name: /^Closed\b/ })).toBeVisible()
  await expect(
    page.getByRole('button', { name: 'Confirm staging rollout window', exact: true }),
  ).toBeVisible()
  await expect(
    page.getByRole('button', { name: 'Publish release checklist', exact: true }),
  ).toBeVisible()
  await capture(page, join(outputDir, 'board.png'))
})

async function capture(page: import('@playwright/test').Page, path: string): Promise<void> {
  await page.mouse.move(1439, 959)
  const visibleText = await page.evaluate(async () => {
    await document.fonts.ready
    window.scrollTo(0, 0)
    return document.body.innerText
  })
  expect(visibleText, `${path} leaked a raw ULID`).not.toMatch(RAW_ULID_RE)
  expect(visibleText, `${path} leaked an ephemeral loopback port`).not.toMatch(LOOPBACK_PORT_RE)
  let previous: Buffer | undefined
  for (let attempt = 0; attempt < 6; attempt += 1) {
    await page.evaluate(
      () =>
        new Promise<void>((resolve) =>
          requestAnimationFrame(() => requestAnimationFrame(() => resolve())),
        ),
    )
    const current = await page.screenshot({ animations: 'disabled', caret: 'hide' })
    if (previous?.equals(current)) {
      await writeFile(path, current)
      return
    }
    previous = current
  }
  throw new Error(`documentation screenshot did not reach a stable frame: ${path}`)
}
