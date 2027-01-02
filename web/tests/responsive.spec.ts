import type { Locator, Page } from '@playwright/test'
import { isRecord } from '../src/test/fetch'
import { commandWidthExcess } from './copy-command'
import { expect, test } from './fixtures'

test.use({ trace: 'off' })

test('a long server name leaves New task reachable', async ({ page, kata }) => {
  const name = 'example-local-server-with-a-very-long-configured-name'
  await page.route('**/api/v1/**', async (route) => {
    const headers = { ...route.request().headers() }
    if (headers['x-kata-web-daemon'] === name) headers['x-kata-web-daemon'] = 'example-local'
    if (new URL(route.request().url()).pathname === '/api/v1/ui/daemons') {
      const response = await route.fetch({ headers })
      const roster: unknown = await response.json()
      const daemons: unknown[] =
        isRecord(roster) && Array.isArray(roster.daemons) ? roster.daemons : []
      for (const daemon of daemons)
        if (isRecord(daemon) && daemon.id === 'example-local') daemon.id = name
      await route.fulfill({ response, json: roster })
    } else await route.continue({ headers })
  })
  await kata.launch(page)
  for (const width of [1440, 390]) {
    await page.setViewportSize({ width, height: 800 })
    if (width === 390) await page.getByRole('button', { name: 'Open navigation' }).click()
    const sidebar = page.locator('.sidebar-header:visible')
    const task = sidebar.getByRole('button', { name: 'New task' })
    const bounds = (await sidebar.boundingBox())!
    const button = (await task.boundingBox())!
    expect(button.x + button.width).toBeLessThanOrEqual(bounds.x + bounds.width)
  }
})

test('system views stay beside the list until the mobile layout', async ({ page, kata }) => {
  await page.setViewportSize({ width: 853, height: 684 })
  await kata.launch(page)

  const layout = await page.locator('.kata-layout').evaluate((element) => {
    const sidebar = element.querySelector('.kata-sidebar')?.getBoundingClientRect()
    const main = element.querySelector('.kata-main')?.getBoundingClientRect()
    if (!sidebar || !main) throw new Error('Kata layout panes are missing')
    return {
      sameRow: Math.round(sidebar.top) === Math.round(main.top),
      sidebarBeforeMain: Math.round(sidebar.right) <= Math.round(main.left),
    }
  })

  expect(layout).toEqual({ sameRow: true, sidebarBeforeMain: true })
})

test('mobile bar opens task capture without opening navigation', async ({ page, kata }) => {
  await page.setViewportSize({ width: 390, height: 800 })
  await kata.launch(page)

  await page.locator('.mobile-navigation-trigger').getByRole('button', { name: 'New task' }).click()
  await expect(page.getByRole('dialog', { name: 'New task' })).toBeVisible()
  await expect(page.getByRole('dialog', { name: 'Navigation' })).toHaveCount(0)
})

test('mobile navigation stays out of the task flow until opened', async ({ page, kata }) => {
  await page.setViewportSize({ width: 600, height: 684 })
  await kata.launch(page)

  const layout = await page.locator('.kata-feature').evaluate((element) => {
    const header = element.querySelector('.mobile-navigation-trigger')?.getBoundingClientRect()
    const main = element.querySelector('.kata-main')?.getBoundingClientRect()
    if (!header || !main) throw new Error('Kata header or main pane is missing')
    return {
      headerBottom: Math.round(header.bottom),
      mainTop: Math.round(main.top),
    }
  })

  expect(layout.mainTop).toBe(layout.headerBottom)

  await page.getByRole('button', { name: 'Open navigation' }).click()
  const navigation = page.getByRole('dialog', { name: 'Navigation' })
  await expect(navigation).toBeVisible()
  await expect(navigation.locator('[data-testid="daemon-chip"]')).toHaveCount(1)
  await navigation.getByRole('button', { name: 'Scheduled' }).click()
  await expect(navigation).toBeHidden()
  await expect(page).toHaveURL(/view=scheduled/)
})

test('a direct Today link still opens without a sidebar row', async ({ page, kata }) => {
  await page.setViewportSize({ width: 1000, height: 684 })
  await kata.launch(page, '/kata?view=today')

  await expect(page).toHaveURL(/view=today/)
  await expect(page).toHaveTitle(/^Today/)
  const navigation = page.getByRole('region', { name: 'Kata navigation' })
  await expect(navigation.getByRole('button', { name: /^Today\b/ })).toHaveCount(0)
  const rows = navigation.getByRole('navigation', { name: 'System views' }).getByRole('button')
  const labels = await rows.locator('.nav-label').allTextContents()
  expect(labels.slice(0, 3)).toEqual(['Inbox', 'Needs attention', 'Scheduled'])
  const inbox = (await rows.nth(0).boundingBox())!
  const attention = (await rows.nth(1).boundingBox())!
  const scheduled = (await rows.nth(2).boundingBox())!
  expect(scheduled.y - attention.y - attention.height).toBe(attention.y - inbox.y - inbox.height)

  await page.setViewportSize({ width: 390, height: 800 })
  await page.getByRole('button', { name: 'Open navigation' }).click()
  const drawer = page.getByRole('dialog', { name: 'Navigation' })
  await expect(drawer).toBeVisible()
  await expect(drawer.getByRole('button', { name: /^Today\b/ })).toHaveCount(0)
})

test('resizing an open drawer restores desktop navigation and its project state', async ({
  page,
  kata,
}) => {
  await page.setViewportSize({ width: 1000, height: 684 })
  await kata.launch(page)
  const projects = page.getByRole('button', { name: /Projects/ })
  await projects.click()
  await expect(projects).toHaveAttribute('aria-expanded', 'false')

  await page.setViewportSize({ width: 600, height: 684 })
  await page.getByRole('button', { name: 'Open navigation' }).click()
  await expect(page.getByRole('dialog', { name: 'Navigation' })).toBeVisible()
  await page.setViewportSize({ width: 1000, height: 684 })

  await expect(page.getByRole('dialog', { name: 'Navigation' })).toBeHidden()
  await expect(page.getByRole('button', { name: 'Scheduled' })).toBeVisible()
  await expect(projects).toHaveAttribute('aria-expanded', 'false')
})

test('Settings pills, heading, and section share one left edge and the column stays put', async ({
  page,
  kata,
}) => {
  await kata.launch(page, '/kata?view=settings&section=appearance')
  for (const width of [1280, 800]) {
    await page.setViewportSize({ width, height: 800 })
    const categories = page.locator('.kit-settings__nav')
    const heading = page.getByRole('heading', { name: 'Settings', level: 2 })
    await expect(heading).toBeVisible()
    const content = page.locator('.settings-content')
    const columns: { x: number; width: number }[] = []
    for (const name of ['General', 'Search by meaning']) {
      await categories.getByRole('button', { name }).click()
      await expect(categories.getByRole('button', { name })).toHaveAttribute('aria-current', 'true')
      const column = (await content.boundingBox())!
      columns.push({ x: column.x, width: column.width })
      // The heading, the first pill, and the section start at the same edge.
      const pills = (await categories.boundingBox())!
      const first = (await categories.getByRole('button').first().boundingBox())!
      const head = (await heading.boundingBox())!
      const headingInset = await heading.evaluate((el) =>
        parseFloat(getComputedStyle(el).paddingLeft),
      )
      expect(first.x).toBeCloseTo(pills.x + 4, 0)
      expect(pills.x).toBeCloseTo(column.x, 0)
      expect(head.x + headingInset).toBeCloseTo(column.x, 0)
      // Kata's own sidebar is the only left column: the pills sit above the section.
      const sidebar = (await page.locator('.kit-settings__sidebar').boundingBox())!
      expect(sidebar.width).toBeGreaterThan(sidebar.height)
      expect(sidebar.y + sidebar.height).toBeLessThanOrEqual(column.y)
      expect(head.y + head.height).toBeLessThanOrEqual(sidebar.y + 1)
    }
    // The column neither moves nor resizes between categories.
    const [one, two] = columns
    expect(two?.x).toBeCloseTo(one!.x, 0)
    expect(two?.width).toBeCloseTo(one!.width, 0)
  }
})

const right = (box: { x: number; width: number } | null) => box!.x + box!.width

test.describe('on a phone', () => {
  test.use({ viewport: { width: 390, height: 800 }, isMobile: true, hasTouch: true })

  test('Today shows the full scheduled date including the year', async ({ page, kata }) => {
    const credentials = await kata.launch(page)
    await kata.seedIssue(page, credentials, {
      title: 'Review release notes',
      metadata: { scheduled_on: '2020-11-28' },
    })
    await page.goto(kata.origin + '/kata?view=today')

    const date = page.locator('.cell-date').filter({ hasText: "Scheduled Nov 28 '20" })
    // How far the date spills past its cell's width or the margin inside its row.
    const overflow = () =>
      date.evaluate((el) => {
        const range = document.createRange()
        range.selectNodeContents(el)
        const text = range.getBoundingClientRect()
        const row = el.closest('.row')!.getBoundingClientRect()
        return Math.max(
          el.scrollWidth - el.clientWidth,
          row.top + 3 - text.top,
          text.bottom - (row.bottom - 3),
        )
      })
    // The number of lines "Nov 28 '20" takes.
    const dayLines = () =>
      date.evaluate((el) => {
        const walker = document.createTreeWalker(el, NodeFilter.SHOW_TEXT)
        while (walker.nextNode()) {
          const start = walker.currentNode.textContent!.indexOf('Nov')
          if (start < 0) continue
          const range = document.createRange()
          range.setStart(walker.currentNode, start)
          range.setEnd(walker.currentNode, start + "Nov 28 '20".length)
          return range.getClientRects().length
        }
        return 0
      })
    // Upright, then turned sideways.
    for (const viewport of [
      { width: 390, height: 800 },
      { width: 844, height: 390 },
    ]) {
      await page.setViewportSize(viewport)
      await expect(date).toBeVisible()
      await page.evaluate(() => document.fonts.ready)
      expect(await overflow()).toBeLessThanOrEqual(0)
      expect(await dayLines()).toBe(1)
    }
  })

  test('the whole status circle taps Complete on a dated row', async ({ page, kata }) => {
    const credentials = await kata.launch(page)
    await kata.seedIssue(page, credentials, {
      title: 'Review release notes',
      metadata: { scheduled_on: '2020-11-28' },
    })
    await page.goto(kata.origin + '/kata?view=today')

    const mark = page.locator('.status-mark')
    await expect(mark).toBeVisible()
    await page.evaluate(() => document.fonts.ready)
    const tapped = await mark.evaluate((el) => {
      const circle = el.getBoundingClientRect()
      const x = circle.left + circle.width / 2
      return document.elementFromPoint(x, circle.bottom - 1.5)?.className
    })
    expect(tapped).toContain('status-action')
  })

  for (const layout of ['list', 'board']) {
    test(`a long refusal leaves Dismiss and Complete reachable in the ${layout}`, async ({
      page,
      kata,
    }) => {
      const credentials = await kata.launch(page)
      const parent = await kata.seedIssue(page, credentials, { title: 'Publish release notes' })
      for (let i = 1; i <= 10; i++) {
        await kata.seedIssue(page, credentials, {
          title: `Check section ${i} for missing links and update the examples to match the latest release before publishing the guide`,
          links: [{ type: 'parent', to_ref: parent.uid }],
        })
      }
      const board = layout === 'board' ? '&layout=board' : ''
      await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}&issue=${parent.uid}${board}`)
      const complete = page.getByRole('button', { name: 'Complete…' })
      await complete.tap()
      const dialog = page.getByRole('dialog', { name: 'Complete task' })
      await dialog.getByRole('button', { name: 'Complete' }).tap()
      await expect(dialog).toContainText('10 open children')
      await dialog.getByRole('button', { name: 'Cancel' }).tap()

      const dismiss = page.getByRole('button', { name: 'Dismiss' })
      await expect(dismiss).toBeInViewport()
      await expect(complete).toBeInViewport()
      await complete.click({ trial: true })
      const message = page.getByText(/10 open children/)
      const scrolled = await message.evaluate((node) => {
        node.scrollTop = node.scrollHeight
        return node.scrollTop
      })
      expect(scrolled).toBeGreaterThan(0)
      await dismiss.tap()
      await expect(message).toHaveCount(0)
    })
  }

  test('Settings pills wrap and remain reachable by keyboard', async ({ page, kata }) => {
    await kata.launch(page)
    await kata.loginOwner(page, '/kata?view=settings&section=attachments')
    const row = page.locator('.kit-settings__sidebar')
    const buttons = page.locator('.kit-settings__nav').getByRole('button')
    await expect(buttons.filter({ hasText: 'Attachments' })).toHaveAttribute('aria-current', 'true')
    const count = await buttons.count()
    expect(count).toBeGreaterThan(3)
    const strip = (await row.boundingBox())!
    const firstTop = (await buttons.first().boundingBox())!.y
    expect((await buttons.last().boundingBox())!.y).toBeGreaterThan(firstTop)
    expect(await row.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
    for (let i = 0; i < count; i++) {
      const box = (await buttons.nth(i).boundingBox())!
      expect(box.x).toBeGreaterThanOrEqual(strip.x)
      expect(box.x + box.width).toBeLessThanOrEqual(strip.x + strip.width + 1)
    }
    // The panel supplies the section's inset without an extra gutter.
    const panel = (await page.locator('.kit-settings__panel').boundingBox())!
    const content = (await page.locator('.settings-content').boundingBox())!
    const gutter = await page
      .locator('.kit-settings__panel')
      .evaluate((el) => parseFloat(getComputedStyle(el).paddingLeft))
    expect(content.x - panel.x).toBeCloseTo(gutter, 0)

    await buttons.first().focus()
    for (let i = 1; i < count; i++) {
      await page.keyboard.press('Tab')
      await expect(buttons.nth(i)).toBeFocused()
    }
    await page.keyboard.press('Enter')
    await expect(page).toHaveURL(/section=access/)
    await expect(buttons.last()).toHaveAttribute('aria-current', 'true')
  })

  test('a tap over a hidden row control opens the task', async ({ page, kata }) => {
    const credentials = await kata.launch(page)
    const title = 'A task title long enough to reach the end of its column'
    const issue = await kata.seedIssue(page, credentials, { title })
    // Two controls show only on hover: the copy-ID badge over the end of the
    // title, and on a tablet-width list the graph button over the end of the row.
    // Each inset lands the tap on that control.
    for (const { width, target, inset } of [
      { width: 390, target: 'title', inset: 19 },
      { width: 810, target: 'row', inset: 7 },
    ]) {
      await page.setViewportSize({ width, height: 800 })
      await page.goto(`${kata.origin}/kata?view=all-open`)
      const row = page.getByRole('button', { name: new RegExp(title) })
      const box = (await (target === 'title' ? row.getByText(title) : row).boundingBox())!
      // A focused row, as after an earlier tap, must not reveal them either.
      await row.focus()
      await page.touchscreen.tap(box.x + box.width - inset, box.y + box.height / 2)
      await expect.poll(() => new URL(page.url()).searchParams.get('issue')).toBe(issue.uid)
      await expect(page.getByRole('heading', { name: title, exact: true })).toBeVisible()
      expect(new URL(page.url()).searchParams.has('graph')).toBe(false)
    }
  })

  test('hidden row controls remain reachable by keyboard', async ({ page, kata }) => {
    const credentials = await kata.launch(page)
    const issue = await kata.seedIssue(page, credentials, { title: 'Keyboard reachable task' })
    await page.setViewportSize({ width: 810, height: 800 })
    await page.goto(`${kata.origin}/kata?view=all-open`)
    await page.getByRole('button', { name: /Keyboard reachable task/ }).focus()
    await page.keyboard.press('Tab')
    await expect(page.getByRole('button', { name: `Copy task ID ${issue.short_id}` })).toBeFocused()
    await page.keyboard.press('Tab')
    await expect(page.getByRole('button', { name: 'Open reachable graph' })).toBeFocused()
  })

  test('task titles and priorities fit the list', async ({ page, kata }) => {
    const credentials = await kata.launch(page)
    await kata.seedIssue(page, credentials, {
      title: 'Add retries to the task worker when the queue is full',
      priority: 1,
      metadata: { deadline_on: '2026-11-25' },
    })
    const row = page.getByRole('button', { name: /Add retries to the task worker/ })
    const body = page.locator('.table-body')
    const expectPriorityOnScreen = async () => {
      await expect(row).toBeVisible()
      expect(right(await row.locator('.pri-pill').boundingBox())).toBeLessThanOrEqual(
        right(await body.boundingBox()),
      )
      expect(await body.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(0)
    }

    for (const view of ['all-open', 'scheduled']) {
      await page.goto(`${kata.origin}/kata?view=${view}`)
      await expectPriorityOnScreen()
      const heading = right(await page.locator('.column-heading-priority .col').boundingBox())
      expect(
        Math.abs(heading - right(await row.locator('.cell-priority').boundingBox())),
      ).toBeLessThan(1)
      if (view === 'all-open') {
        const title = (await row.locator('.title-text').boundingBox())!
        expect(title.width).toBeGreaterThanOrEqual(130)
        // The Title heading stays over the titles while the sort name has room.
        const label = page.locator('.column-heading-title .col span')
        expect(Math.abs((await label.boundingBox())!.x - title.x)).toBeLessThan(8)
      }
    }

    // Desktop column choices and the Owner sort don't take the title's room.
    await page.evaluate(() => {
      const columns = ['id', 'project', 'priority', 'due', 'owner']
      localStorage.setItem('kata:issue-columns/v2', JSON.stringify(columns))
      localStorage.setItem('kata:column-widths/v1', '{"due":300,"priority":200}')
      localStorage.setItem('kata:issue-sort/v1', '{"key":"owner","direction":"asc"}')
    })
    await page.goto(`${kata.origin}/kata?view=all-open`)
    await expectPriorityOnScreen()
    await expect(row.locator('.cell-id')).toBeHidden()
    // The Owner column is hidden here, so the sort is named beside Title.
    await expect(page.locator('.sort-hint')).toBeVisible()
    await expect(page.locator('.sort-hint')).toContainText('Sorted by Owner, A to Z')
    expect((await row.locator('.title-text').boundingBox())!.width).toBeGreaterThanOrEqual(130)
    await page.evaluate(() => localStorage.clear())

    await page.setViewportSize({ width: 320, height: 800 })
    for (const view of ['all-open', 'scheduled']) {
      await page.goto(`${kata.origin}/kata?view=${view}`)
      await expectPriorityOnScreen()
    }

    const hint = page.locator('.sort-hint')
    const next = page.locator('.column-heading-title ~ .column-heading').filter({ visible: true })
    for (const [key, sorted] of [
      ['owner', 'Sorted by Owner, A to Z'],
      ['id', 'Sorted by ID, ascending'],
    ]) {
      await page.evaluate(
        (value) => localStorage.setItem('kata:issue-sort/v1', value),
        JSON.stringify({ key, direction: 'asc' }),
      )
      await page.reload()
      await expect(hint).toBeVisible()
      await expect(hint).toContainText(sorted!)
      expect(right(await hint.boundingBox())).toBeLessThanOrEqual(
        (await next.first().boundingBox())!.x,
      )
    }

    // A list wide enough for the ID column lets its heading name the sort.
    await page.setViewportSize({ width: 500, height: 800 })
    await page.evaluate(() => localStorage.setItem('kata:issue-columns/v2', '["id","priority"]'))
    await page.reload()
    await expect(page.locator('.column-heading-id')).toBeVisible()
    await expect(hint).toBeHidden()
  })

  test('a deeply nested title stays visible with the ID column on', async ({ page, kata }) => {
    const credentials = await kata.launch(page)
    const titles = ['Plan the release', 'Draft the notes', 'List the changes', 'Check the links']
    let parent: string | undefined
    for (const title of titles) {
      const issue = await kata.seedIssue(page, credentials, {
        title,
        priority: 1,
        // Only the root is dated, so Scheduled lists the rest as its subtasks.
        metadata: parent ? {} : { deadline_on: '2026-11-25' },
        links: parent ? [{ type: 'parent', to_ref: parent }] : [],
      })
      parent = issue.uid
    }
    await page.evaluate(() =>
      localStorage.setItem('kata:issue-columns/v2', '["id","project","priority","due"]'),
    )
    const deepest = page.getByRole('button', { name: /Check the links/ })
    for (const width of [390, 320]) {
      await page.setViewportSize({ width, height: 800 })
      await page.goto(`${kata.origin}/kata?view=scheduled`)
      for (const title of titles.slice(0, -1)) {
        await page.getByRole('button', { name: new RegExp(title) }).press('ArrowRight')
      }
      await expect(deepest).toBeVisible()
      expect(
        (await deepest.locator('.title-text').boundingBox())?.width ?? 0,
      ).toBeGreaterThanOrEqual(20)
      // The status circle's click target indents with the circle.
      const frame = page.locator('.row-frame').filter({ has: deepest })
      expect((await frame.locator('.status-action').boundingBox())!.x).toBe(
        (await frame.locator('.status-mark').boundingBox())!.x,
      )
    }
  })

  test("No subtasks lines up with the parent's status circle", async ({ page, kata }) => {
    const credentials = await kata.launch(page)
    const root = await kata.seedIssue(page, credentials, {
      title: 'Plan the release',
      metadata: { deadline_on: '2026-11-25' },
    })
    const parent = await kata.seedIssue(page, credentials, {
      title: 'Draft the notes',
      links: [{ type: 'parent', to_ref: root.uid }],
    })
    const done = await kata.seedIssue(page, credentials, {
      title: 'List the changes',
      links: [{ type: 'parent', to_ref: parent.uid }],
    })
    await page.goto(`${kata.origin}/kata?view=scheduled`)
    for (const title of ['Plan the release', 'Draft the notes']) {
      await page.getByRole('button', { name: new RegExp(title) }).press('ArrowRight')
    }
    await expect(page.getByRole('button', { name: /List the changes/ })).toBeVisible()
    // Closing the only subtask leaves its expanded parent with nothing to list.
    const closed = await kata.request(
      page,
      credentials,
      'POST',
      `/api/v1/projects/${done.project_id}/issues/${done.uid}/actions/close`,
      {
        actor: 'user-a',
        reason: 'done',
        message: 'Finished and checked in the test workspace.',
        evidence: [{ type: 'test', command: 'make test' }],
      },
    )
    expect(closed.ok()).toBe(true)

    const hint = page.locator('.children-status')
    await expect(hint).toHaveText('No subtasks.')
    const circle = page
      .locator('.row-frame')
      .filter({ hasText: 'Draft the notes' })
      .locator('.status-mark')
    for (const width of [390, 1000]) {
      await page.setViewportSize({ width, height: 800 })
      const text = await hint.evaluate(
        (el) => el.getBoundingClientRect().x + parseFloat(getComputedStyle(el).paddingLeft),
      )
      expect(text).toBeCloseTo((await circle.boundingBox())!.x, 0)
    }
  })
})

test('Settings pills all fit the row at 600px', async ({ page, kata }) => {
  await page.setViewportSize({ width: 600, height: 800 })
  await kata.launch(page)
  await kata.loginOwner(page, '/kata?view=settings&section=appearance')
  const row = page.locator('.kit-settings__sidebar')
  const buttons = page.locator('.kit-settings__nav').getByRole('button')
  const strip = (await row.boundingBox())!
  const count = await buttons.count()
  expect(count).toBeGreaterThan(3)
  for (let i = 0; i < count; i++) {
    const box = (await buttons.nth(i).boundingBox())!
    expect(box.x).toBeGreaterThanOrEqual(strip.x)
    expect(box.x + box.width).toBeLessThanOrEqual(strip.x + strip.width + 1)
  }
})

test('General changes the sidebar color', async ({ page, kata }) => {
  await page.emulateMedia({ colorScheme: 'dark' })
  await kata.launch(page)

  const sidebarColor = () =>
    page.locator('.kata-sidebar').evaluate((element) => getComputedStyle(element).backgroundColor)
  const darkColor = await sidebarColor()
  await page.getByRole('button', { name: 'Settings' }).click()
  await page.locator('.kit-settings__nav').getByRole('button', { name: 'General' }).click()
  await page.getByRole('radio', { name: 'Light', exact: true }).click()
  await expect.poll(sidebarColor).not.toBe(darkColor)
})

test('task filters stay inside a narrow list pane without overlapping', async ({ page, kata }) => {
  await page.setViewportSize({ width: 1440, height: 800 })
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Narrow pane example' })
  await page.goto(`${kata.origin}/kata?view=all-open&issue=${issue.uid}`)
  await page.getByRole('button', { name: 'Display' }).click()
  await page.getByRole('radio', { name: 'Beside list' }).click()
  await page.keyboard.press('Escape')
  await page.setViewportSize({ width: 900, height: 800 })

  const layout = await page.locator('.kata-search-panel').evaluate((panel) => {
    const panelBounds = panel.getBoundingClientRect()
    const toolbar = panel.querySelector('.kata-search-toolbar')
    const listHeader = document.querySelector('.issue-list .table-header')
    if (!toolbar || !listHeader) throw new Error('Task filters or list header are missing')
    const toolbarBounds = toolbar.getBoundingClientRect()
    const listHeaderBounds = listHeader.getBoundingClientRect()
    const controls = Array.from(toolbar.querySelectorAll('input, button'), (element) => {
      const rect = element.getBoundingClientRect()
      return { left: rect.left, right: rect.right, top: rect.top, bottom: rect.bottom }
    })
    const overlaps = controls.some((control, index) =>
      controls
        .slice(index + 1)
        .some(
          (other) =>
            control.left < other.right &&
            control.right > other.left &&
            control.top < other.bottom &&
            control.bottom > other.top,
        ),
    )
    return {
      panelContainsToolbar: panelBounds.bottom >= toolbarBounds.bottom,
      panelBeforeList: panelBounds.bottom <= listHeaderBounds.top,
      controlsContained: controls.every(
        (control) =>
          control.left >= panelBounds.left &&
          control.right <= panelBounds.right &&
          control.top >= panelBounds.top &&
          control.bottom <= panelBounds.bottom,
      ),
      overlaps,
    }
  })

  expect(layout).toEqual({
    panelContainsToolbar: true,
    panelBeforeList: true,
    controlsContained: true,
    overlaps: false,
  })
})

test('the title fills space as columns and the list pane resize', async ({ page, kata }) => {
  await page.setViewportSize({ width: 1440, height: 800 })
  const credentials = await kata.launch(page)
  await kata.seedIssue(page, credentials, { title: 'Narrow saved column example' })
  await page.goto(`${kata.origin}/kata?view=all-open`)
  const heading = page.locator('.column-heading-title')
  const wideWidth = (await heading.boundingBox())!.width
  const handle = page.getByRole('separator', { name: 'Resize Due column' })
  await handle.focus()
  await page.keyboard.press('ArrowRight')
  await expect.poll(async () => (await heading.boundingBox())!.width).toBeLessThan(wideWidth)
  await page.getByRole('button', { name: /Narrow saved column example/ }).click()
  await page.getByRole('button', { name: 'Display' }).click()
  await page.getByRole('radio', { name: 'Beside list' }).click()
  await page.keyboard.press('Escape')
  await page.setViewportSize({ width: 900, height: 800 })

  await expect.poll(async () => (await heading.boundingBox())!.width).toBeLessThan(wideWidth)
  await expect(page.getByRole('button', { name: /Narrow saved column example/ })).toBeVisible()

  await page.evaluate(() =>
    localStorage.setItem('kata:column-widths/v1', JSON.stringify({ due: 480 })),
  )
  await page.reload()
  const dueHeading = page.locator('.column-heading-due')
  const displayedWidth = Math.round((await dueHeading.boundingBox())!.width)
  expect(displayedWidth).toBeLessThan(480)
  await handle.focus()
  await expect(handle).toHaveAttribute('aria-valuenow', String(displayedWidth))
  await page.keyboard.press('ArrowLeft')
  await expect(handle).toHaveAttribute('aria-valuenow', String(displayedWidth - 8))
  expect(Math.round((await dueHeading.boundingBox())!.width)).toBe(displayedWidth - 8)
})

test('keyboard resize reports the width the Date column has', async ({ page, kata }) => {
  const credentials = await kata.launch(page)
  await kata.seedIssue(page, credentials, {
    title: 'Review release notes',
    metadata: { scheduled_on: '2020-11-28' },
  })
  await page.goto(kata.origin + '/kata?view=today')
  const handle = page.getByRole('separator', { name: 'Resize Date column' })
  const heading = page.locator('.table-header > div').filter({ has: handle })

  await handle.focus()
  for (let i = 0; i < 12; i++) await handle.press('ArrowLeft')

  const width = Math.round((await heading.boundingBox())!.width)
  await expect(handle).toHaveAttribute('aria-valuenow', String(width))
  const saved = await page.evaluate(() => localStorage.getItem('kata:column-widths/v1'))
  expect(JSON.parse(saved!)).toMatchObject({ date: width })

  // The whole date stays readable in the narrowest column, also after a reload.
  const date = page.locator('.cell-date').filter({ hasText: 'Scheduled' })
  const clipped = () =>
    date.evaluate((el) => {
      const range = document.createRange()
      range.selectNodeContents(el)
      const text = range.getBoundingClientRect()
      const cell = el.getBoundingClientRect()
      const row = el.closest('.row')!.getBoundingClientRect()
      return Math.max(
        text.right - cell.right,
        cell.top - text.top,
        text.bottom - cell.bottom,
        cell.bottom - row.bottom,
      )
    })
  expect(await clipped()).toBeLessThanOrEqual(0.5)
  await page.reload()
  await expect(date).toBeVisible()
  await page.evaluate(() => document.fonts.ready)
  expect(Math.round((await heading.boundingBox())!.width)).toBe(width)
  expect(await clipped()).toBeLessThanOrEqual(0.5)
})

test('task rows stay 36px tall at desktop and mobile widths, including hover', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  await kata.seedIssue(page, credentials, { title: 'Compact example task' })
  await page.goto(`${kata.origin}/kata?view=all-open`)
  const row = page.getByRole('button', { name: /Compact example task/ })

  for (const width of [1440, 1024, 600]) {
    await page.setViewportSize({ width, height: 800 })
    await expect(row).toBeVisible()
    expect(await row.evaluate((element) => element.getBoundingClientRect().height)).toBe(36)
    await row.hover()
    expect(await row.evaluate((element) => element.getBoundingClientRect().height)).toBe(36)
  }
})

test('the task list and pane stay aligned beside an open task', async ({ page, kata }) => {
  await page.setViewportSize({ width: 1440, height: 800 })
  const credentials = await kata.launch(page)
  await kata.seedIssue(page, credentials, {
    title: 'Add retries to the task worker',
    priority: 1,
    metadata: { deadline_on: '2026-11-25' },
  })
  await kata.seedIssue(page, credentials, { title: 'Pin it' })
  await page.goto(`${kata.origin}/kata?view=all-open`)
  const row = page.getByRole('button', { name: /Add retries to the task worker/ })

  const search = (await page.locator('.kata-search-toolbar .kit-search-input').boundingBox())!
  const listTitle = (await page
    .getByRole('heading', { name: 'All open', exact: true })
    .boundingBox())!
  expect(Math.abs(search.x - listTitle.x)).toBeLessThan(1)
  for (const column of ['due', 'updated', 'priority']) {
    const header = (await page.locator(`.column-heading-${column} .col`).boundingBox())!
    const cell = (await row.locator(`.cell-${column}`).boundingBox())!
    expect(Math.abs(header.x + header.width - cell.x - cell.width)).toBeLessThan(1)
  }

  await row.click()
  await expect(row).toHaveClass(/selected/)
  const title = row.locator('.title-text')
  const project = row.locator('.cell-project')
  await expect(project.locator('.project-mark')).toBeVisible()
  expect(await title.evaluate((element) => element.scrollWidth <= element.clientWidth)).toBe(true)
  expect((await project.boundingBox())!.width).toBeLessThanOrEqual(16)
  const shortMark = page
    .getByRole('button', { name: /Pin it/ })
    .locator('.cell-project .project-mark')
  expect((await shortMark.boundingBox())!.x).toBe((await project.boundingBox())!.x)
  const titleBox = (await title.boundingBox())!
  const titleHeading = (await page.locator('.column-heading-title .col span').boundingBox())!
  expect(Math.abs(titleHeading.x - titleBox.x)).toBeLessThan(1)
  for (const column of ['due', 'priority']) {
    const header = (await page.locator(`.column-heading-${column} .col`).boundingBox())!
    const cell = (await row.locator(`.cell-${column}`).boundingBox())!
    expect(Math.abs(header.x + header.width - cell.x - cell.width)).toBeLessThan(1)
  }

  const toolbar = right(await page.locator('.kata-search-toolbar').boundingBox())
  const displayRight = right(await page.getByRole('button', { name: 'Display' }).boundingBox())
  expect(Math.abs(displayRight - toolbar)).toBeLessThan(1)
  const button = (await row.boundingBox())!
  const frame = (await page.locator('.row-frame').filter({ has: row }).boundingBox())!
  expect(Math.abs(button.x - frame.x)).toBeLessThan(1)
  expect(Math.abs(right(button) - right(frame))).toBeLessThan(1)
  const priority = right(await row.locator('.pri-pill').boundingBox())
  const heading = right(await page.locator('.column-heading-priority .col').boundingBox())
  expect(toolbar - priority).toBeGreaterThanOrEqual(8)
  expect(Math.abs(heading - right(await row.locator('.cell-priority').boundingBox()))).toBeLessThan(
    1,
  )
  const header = page.locator('.table-header')
  const headerRight = await header.evaluate((element) => {
    const bounds = element.getBoundingClientRect()
    const divider = getComputedStyle(element, '::after')
    const inset = Number.parseFloat(divider.right)
    return divider.content === 'none' || !Number.isFinite(inset)
      ? bounds.right
      : bounds.right - inset
  })
  expect(Math.abs(headerRight - right(frame))).toBeLessThan(1)
})

test('a narrow list names the Updated sort its hidden column applies', async ({ page, kata }) => {
  await page.setViewportSize({ width: 1440, height: 800 })
  const credentials = await kata.launch(page)
  await kata.seedIssue(page, credentials, { title: 'Sort hint example', priority: 2 })
  await page.goto(`${kata.origin}/kata?view=all-open`)
  const header = page.locator('.table-header')
  const updated = header.getByText('Updated', { exact: true }).filter({ visible: true })
  // At full width the Updated column shows the sort itself.
  await expect(updated).toHaveCount(1)
  await expect(header.getByRole('button', { name: /^Sort by Updated, currently/ })).toBeVisible()

  await page.getByRole('button', { name: /Sort hint example/ }).click()
  await expect(header.getByRole('button', { name: /^Sort by Updated/ })).toBeHidden()
  await expect(updated).toHaveCount(1)
  const hint = (await updated.boundingBox())!
  const title = (await header.locator('.column-heading-title').boundingBox())!
  const titleLabel = (await header.locator('.column-heading-title .col-title span').boundingBox())!
  const sortGap = hint.x - (titleLabel.x + titleLabel.width)
  expect(sortGap).toBeGreaterThan(4)
  expect(sortGap).toBeLessThan(24)
  expect(hint.x + hint.width).toBeLessThanOrEqual(title.x + title.width)

  await header.getByRole('button', { name: 'Sort by Due' }).click()
  await expect(updated).toHaveCount(0)
  await expect(header.getByRole('button', { name: /^Sort by Due, currently/ })).toBeVisible()
})

test('the task count sits beside the list title', async ({ page, kata }) => {
  await page.setViewportSize({ width: 1440, height: 800 })
  const credentials = await kata.launch(page)
  await kata.seedIssue(page, credentials, { title: 'Counted example task' })
  await page.goto(`${kata.origin}/kata?view=all-open`)

  const list = page.getByRole('region', { name: 'Issues' })
  const title = (await list.getByRole('heading', { name: 'All open' }).boundingBox())!
  const count = (await list.locator('.count').boundingBox())!

  expect(count.y).toBeLessThan(title.y + title.height)
  expect(count.y + count.height).toBeGreaterThan(title.y)
  expect(count.x).toBeGreaterThan(title.x + title.width)
  expect(count.x - (title.x + title.width)).toBeLessThan(40)
})

async function dragSidebar(page: Page, delta: number) {
  const handle = page.getByRole('separator', { name: 'Resize sidebar' })
  const grip = (await handle.boundingBox())!
  await page.mouse.move(grip.x + grip.width / 2, grip.y + grip.height / 2)
  await page.mouse.down()
  await page.mouse.move(grip.x + grip.width / 2 + delta, grip.y + grip.height / 2, { steps: 5 })
  return handle
}

test('the navigation sidebar resizes and collapses, and keeps both across reloads', async ({
  page,
  kata,
}) => {
  await page.setViewportSize({ width: 1440, height: 800 })
  const credentials = await kata.launch(page)
  await kata.seedIssue(page, credentials, { title: 'Divider example task' })
  await page.goto(`${kata.origin}/kata?view=all-open`)
  const sidebar = page.locator('.kata-sidebar')
  const header = page.locator('.table-header')
  await expect(header).toBeVisible()
  const startWidth = (await sidebar.boundingBox())!.width

  const handle = await dragSidebar(page, 120)
  // The lit divider spills 1px into the list, which the column header must not cover.
  const seam = (await handle.boundingBox())!
  const row = (await header.boundingBox())!
  const onTop = await page.evaluate(
    ([x, y]) => document.elementFromPoint(x!, y!)?.getAttribute('aria-label'),
    [seam.x + 1.5, row.y + row.height / 2],
  )
  expect(onTop).toBe('Resize sidebar')
  await page.mouse.up()
  await expect.poll(async () => (await sidebar.boundingBox())!.width).toBe(startWidth + 120)

  await page.getByRole('button', { name: 'Collapse sidebar' }).click()
  await expect(sidebar).toBeHidden()
  await page.reload()
  await expect(page.getByRole('button', { name: 'Expand sidebar' })).toBeVisible()
  await expect(sidebar).toBeHidden()

  await page.getByRole('button', { name: 'Expand sidebar' }).click()
  await expect(page.getByRole('button', { name: 'Scheduled' })).toBeVisible()
  await expect.poll(async () => (await sidebar.boundingBox())!.width).toBe(startWidth + 120)
})

test('the navigation and detail handles are one pixel with no extra border beside them', async ({
  page,
  kata,
}) => {
  await page.setViewportSize({ width: 1440, height: 800 })
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Divider example' })
  await page.goto(`${kata.origin}/kata?issue=${issue.uid}`)

  const sidebar = page.locator('.kata-sidebar')
  const navHandle = page.getByRole('separator', { name: 'Resize sidebar' })
  await expect(navHandle).toBeVisible()
  const nav = (await navHandle.boundingBox())!
  expect(nav.width).toBe(1)
  const sidebarBox = (await sidebar.boundingBox())!
  expect(nav.x).toBe(sidebarBox.x + sidebarBox.width)

  const sash = page.locator('.kata-sash')
  const panesHandle = sash.getByRole('separator', { name: 'Resize Kata panes' })
  const detail = page.locator('.detail-column')
  const expectSeam = async (axis: 'x' | 'y') => {
    const size = axis === 'x' ? 'width' : 'height'
    const handle = (await panesHandle.boundingBox())!
    const pane = (await detail.boundingBox())!
    expect(handle[size]).toBe(1)
    expect(pane[axis]).toBe(handle[axis] + 1)
    expect(await detail.evaluate((el) => getComputedStyle(el).borderLeftWidth)).toBe('0px')
  }

  await expect(sash).toHaveAttribute('data-orientation', 'horizontal')
  await expectSeam('x')

  await page.getByRole('button', { name: 'Display' }).click()
  await page.getByRole('radio', { name: 'Below list' }).click()
  await page.keyboard.press('Escape')
  await expect(sash).toHaveAttribute('data-orientation', 'vertical')
  await expectSeam('y')
})

test('a token session on a new Inbox keeps the kata init command laid out', async ({
  page,
  kata,
}) => {
  await page.setViewportSize({ width: 1440, height: 520 })
  await kata.launch(page, '/kata?view=inbox')
  await kata.loginOwner(page, '/kata?view=inbox')
  const card = page.getByRole('region', { name: 'Link a Git repository' })
  const command = card.getByRole('button', { name: 'Copy kata init' })
  await expect(command).toBeVisible()
  expect(Math.abs(await commandWidthExcess(command))).toBeLessThan(2)
  const leadIn = card.getByText("Run it in the repository's folder.")
  const fontSize = (element: Element) => getComputedStyle(element).fontSize
  expect(await command.evaluate(fontSize)).toBe(await leadIn.evaluate(fontSize))
})

test('a new Inbox scrolls its setup panel to the docs links', async ({ page, kata }) => {
  await page.setViewportSize({ width: 1440, height: 520 })
  await kata.launch(page, '/kata?view=inbox')
  const docs = page.getByRole('navigation', { name: 'Kata documentation' })
  await expect(docs).toBeAttached()

  for (const size of [
    { width: 1440, height: 520 },
    { width: 400, height: 800 },
  ]) {
    await page.setViewportSize(size)
    const heading = page.getByText('Your Inbox is empty')
    await heading.evaluate((element) => element.scrollIntoView({ block: 'start' }))
    await expect(docs).not.toBeInViewport()
    await heading.hover()
    await page.mouse.wheel(0, 2000)
    await expect(docs.getByRole('link', { name: 'Quickstart' })).toBeInViewport({ ratio: 1 })
  }
})

test('the empty Inbox keeps its text and option icons aligned', async ({ page, kata }) => {
  const credentials = await kata.launch(page, '/kata?view=inbox')
  const heading = page.getByText('Your Inbox is empty')
  const description = page.getByText('Kata tracks tasks and handoffs')
  const options = page.locator('.first-run-option')
  await expect(options).toHaveCount(2)

  for (const { touch, ...size } of [
    { width: 1440, height: 800, touch: false },
    { width: 360, height: 800, touch: false },
    { width: 360, height: 800, touch: true },
  ]) {
    await page.setViewportSize(size)
    await page
      .locator(':root')
      .evaluate((root, on) => root.classList.toggle('kit-type-touch', on), touch)
    const headingLeft = await heading.evaluate((element) => {
      const range = document.createRange()
      range.selectNodeContents(element)
      return range.getBoundingClientRect().left
    })
    const lineLefts = await description.evaluate((element) => {
      const range = document.createRange()
      range.selectNodeContents(element)
      return [...range.getClientRects()].filter((rect) => rect.width > 0).map((rect) => rect.left)
    })
    for (const left of lineLefts) expect(Math.abs(left - headingLeft)).toBeLessThan(1)

    for (const offset of await iconOffsets(options)) expect(Math.abs(offset)).toBeLessThan(1)
  }

  // Once the workspace has a task, the empty Inbox keeps only the GitHub option.
  const issue = await kata.seedIssue(page, credentials, { title: 'Closed before the Inbox' })
  const closed = await kata.request(
    page,
    credentials,
    'POST',
    `/api/v1/projects/${issue.project_id}/issues/${issue.uid}/actions/close`,
    {
      actor: 'user-a',
      reason: 'done',
      message: 'Closed so the workspace has a task outside the Inbox.',
      evidence: [{ type: 'test', command: 'make test' }],
    },
  )
  expect(closed.ok()).toBe(true)
  await page.setViewportSize({ width: 360, height: 800 })
  await page.reload()
  await expect(heading).toBeHidden()
  await expect(options).toHaveCount(1)
  const github = options.locator('.first-run-option-copy')
  await expect(github).toHaveCSS('text-align', 'left')
  for (const offset of await iconOffsets(options)) expect(Math.abs(offset)).toBeLessThan(1)
})

// How far each option icon's center sits from the center of its title's first line.
function iconOffsets(options: Locator) {
  return options.evaluateAll((rows) =>
    rows.map((row) => {
      const icon = row.querySelector(':scope > svg')!
      const title = row.querySelector('.first-run-option-copy > div')!
      const range = document.createRange()
      range.selectNodeContents(title)
      const firstLine = range.getClientRects()[0]!
      const iconBox = icon.getBoundingClientRect()
      return iconBox.top + iconBox.height / 2 - (firstLine.top + firstLine.height / 2)
    }),
  )
}

test('resizing the sidebar keeps the theme chosen in another tab', async ({
  page,
  context,
  kata,
}) => {
  await page.emulateMedia({ colorScheme: 'light' })
  await kata.launch(page)
  const settings = await context.newPage()
  await settings.goto(page.url())
  await settings.getByRole('button', { name: 'Settings', exact: true }).click()
  await settings.getByRole('button', { name: 'General' }).click()
  await settings.getByRole('radio', { name: 'Dark' }).click()
  await expect(settings.locator('html')).toHaveClass(/\bdark\b/)

  await expect(page.locator('html')).toHaveClass(/\bdark\b/)
  const sidebar = page.locator('.kata-sidebar')
  const width = (await sidebar.boundingBox())!.width
  await dragSidebar(page, 90)
  await page.mouse.up()
  await expect(sidebar).toHaveCSS('width', `${width + 90}px`)

  await expect(settings.locator('.kata-sidebar')).toHaveCSS('width', `${width + 90}px`)
  await page.reload()
  await expect(sidebar).toHaveCSS('width', `${width + 90}px`)
  await expect(page.locator('html')).toHaveClass(/\bdark\b/)
})
