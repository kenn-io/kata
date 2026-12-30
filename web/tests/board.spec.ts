import { expect, test } from './fixtures'

test.use({ trace: 'off' })

test('a card opened on a phone fills the screen with a finger-sized close button', async ({
  page,
  kata,
}) => {
  await page.setViewportSize({ width: 390, height: 844 })
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Phone-sized board card' })
  await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}&layout=board`)

  // The card's move menu needs a finger-sized target too.
  const move = page.getByRole('button', { name: `Actions for ${issue.title}` })
  await expect(move).toBeVisible()
  const moveBox = await move.boundingBox()
  expect(moveBox?.width).toBeGreaterThanOrEqual(44)
  expect(moveBox?.height).toBeGreaterThanOrEqual(44)

  await page.getByRole('button', { name: issue.title, exact: true }).click()
  const drawer = page.getByRole('dialog', { name: 'Issue detail' })
  await expect(drawer).toBeVisible()

  // Wait for the slide-in animation to finish before measuring.
  await expect
    .poll(async () => {
      const box = await drawer.boundingBox()
      return box && [box.x, box.y, box.width, box.height].map(Math.round)
    })
    .toEqual([0, 0, 390, 844])

  // 44×44 CSS pixels is the minimum comfortable touch target.
  const close = drawer.getByRole('button', { name: 'Close' })
  const closeBox = await close.boundingBox()
  expect(closeBox?.width).toBeGreaterThanOrEqual(44)
  expect(closeBox?.height).toBeGreaterThanOrEqual(44)

  // Full screen, the drawer's side-panel edge would also read as a stray line.
  expect(await drawer.evaluate((element) => getComputedStyle(element).borderLeftWidth)).toBe('0px')

  await close.click()
  await expect(drawer).toBeHidden()
})

test('Escape cancels a checklist rename before it closes the issue drawer', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Card with a checklist',
    metadata: {
      checklist: [{ id: '01J00000000000000000000001', text: 'Send report', done: false }],
    },
  })
  await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}&layout=board`)
  await page.getByRole('button', { name: issue.title, exact: true }).click()

  const drawer = page.getByRole('dialog', { name: 'Issue detail' })
  const renameButton = drawer.getByRole('button', { name: 'Rename Send report' })
  await renameButton.click()
  const rename = drawer.getByRole('textbox', { name: 'Rename checklist item' })
  await expect(rename).toBeFocused()
  await page.keyboard.type(' twice')

  await page.keyboard.press('Escape')
  await expect(rename).toBeHidden()
  await expect(drawer).toBeVisible()
  await expect(renameButton).toBeFocused()

  await page.keyboard.press('Escape')
  await expect(drawer).toBeHidden()
})

test('a keyboard-focused board card shows the focus ring', async ({ page, kata }) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Focusable board card' })
  await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}&layout=board`)

  const card = page.getByRole('button', { name: issue.title, exact: true })
  await expect(card).toBeVisible()
  await page.keyboard.press('Tab')
  await card.focus()
  await page.keyboard.press('ArrowDown')

  // An invalid outline value is dropped, leaving keyboard users no ring.
  await expect
    .poll(() => card.evaluate((element) => getComputedStyle(element).outlineStyle))
    .not.toBe('none')
})

test('the phone column strip keeps the column in view named on screen', async ({ page, kata }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  const credentials = await kata.launch(page)
  await kata.seedIssue(page, credentials, { title: 'Phone strip card' })
  await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}&layout=board`)
  const strip = page.getByRole('navigation', { name: 'Board columns' })
  await expect(strip.getByRole('button', { name: /^Open/ })).toHaveAttribute('aria-current', 'true')

  // Scroll the board, not the strip, all the way to Closed.
  await page.locator('.board-columns').evaluate((columns) => {
    columns.scrollTo({ left: columns.scrollWidth, behavior: 'instant' })
  })

  const done = strip.getByRole('button', { name: /^Closed/ })
  await expect(done).toHaveAttribute('aria-current', 'true')
  await expect
    .poll(() => done.evaluate((element) => element.getBoundingClientRect().right))
    .toBeLessThanOrEqual(390)
})

test.describe('on a touch screen', () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true })

  test("a parent's controls sit on its ID row and its title stays clear of them", async ({
    page,
    kata,
  }) => {
    const credentials = await kata.launch(page)
    const plain = await kata.seedIssue(page, credentials, { title: 'Plain card' })
    const parent = await kata.seedIssue(page, credentials, {
      title: 'Parent card with a title long enough to run under the arrow and the menu',
    })
    await kata.seedIssue(page, credentials, {
      title: 'Subtask card',
      links: [{ type: 'parent', to_ref: parent.short_id }],
    })
    await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}&layout=board`)
    const fold = page.getByRole('button', { name: `Hide subtasks of ${parent.title}` })
    await expect(fold).toBeVisible()

    // The header's two icon buttons match.
    const headerBox = async (name: string) => {
      const { y, width, height } = (await page.getByRole('button', { name }).boundingBox())!
      return { y, width, height }
    }
    expect(await headerBox('Collapse all tasks')).toEqual(await headerBox('Display'))

    // Distances from the card's top to the middle of its ID and of each control's icon.
    const rowCenters = (title: string) =>
      page
        .getByRole('listitem')
        .filter({ has: page.getByRole('button', { name: title, exact: true }) })
        .evaluate((card) => {
          const top = card.getBoundingClientRect().top
          return [...card.querySelectorAll('.card-id, .card-fold svg, .card-menu svg')].map(
            (element) => {
              const box = element.getBoundingClientRect()
              return box.top + box.height / 2 - top
            },
          )
        })
    const [idCenter] = await rowCenters(plain.title)
    for (const center of [
      ...(await rowCenters(plain.title)),
      ...(await rowCenters(parent.title)),
    ]) {
      expect(Math.abs(center - idCenter!)).toBeLessThanOrEqual(1.5)
    }

    const title = page.locator('.card.foldable .card-title')
    const textEnd = await title.evaluate((element) => {
      const range = document.createRange()
      range.selectNodeContents(element)
      const lines = [...range.getClientRects()]
      return { x: Math.max(...lines.map((line) => line.right)), y: lines[0]!.top + 4 }
    })
    const foldBox = (await fold.boundingBox())!
    expect(textEnd.x).toBeLessThanOrEqual(foldBox.x)
    await page.touchscreen.tap(textEnd.x - 4, textEnd.y)

    await expect(page.getByRole('dialog', { name: 'Issue detail' })).toBeVisible()
    await expect(page.locator('.card.foldable .card-fold')).toHaveAttribute('aria-expanded', 'true')
  })
})

test('Escape closes an open calendar before the issue drawer around it', async ({ page, kata }) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Card with a due date',
    metadata: { deadline_on: '2027-01-12' },
  })
  await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}&layout=board`)
  await page.getByRole('button', { name: issue.title, exact: true }).click()

  const drawer = page.getByRole('dialog', { name: 'Issue detail' })
  const edit = drawer.getByRole('button', { name: /^Edit due date:/ })
  await edit.click()
  const calendar = drawer.getByRole('dialog', { name: 'Due' })
  await expect(calendar).toBeVisible()

  await page.keyboard.press('Escape')
  await expect(calendar).toBeHidden()
  await expect(drawer).toBeVisible()
  await expect(edit).toBeVisible()

  await page.keyboard.press('Escape')
  await expect(drawer).toBeHidden()
})

test('a click that dismisses an empty date row still reaches a control below it', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Card with labels',
    // Enough to push Add label clear of the calendar, which covers the row's left part.
    labels: ['example', 'area-frontend', 'needs-design', 'good-first-issue', 'release-blocker'],
  })
  await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}&layout=board`)
  await page.getByRole('button', { name: issue.title, exact: true }).click()

  const drawer = page.getByRole('dialog', { name: 'Issue detail' })
  await drawer.getByRole('button', { name: 'Scheduled', exact: true }).click()
  const row = drawer.getByRole('button', { name: 'Scheduled: Pick date' })
  await expect(row).toBeVisible()
  // Below the date row, so it moves when that row goes.
  const addLabel = drawer.getByRole('button', { name: 'Add label' })
  const before = (await addLabel.boundingBox())!

  // Real mouse events with time between press and release, as a person clicks.
  await addLabel.click({ delay: 100 })
  await expect(row).toBeHidden()
  const field = drawer.getByRole('textbox', { name: 'New label' })
  await expect(field).toBeVisible()
  expect((await field.boundingBox())!.y).toBeLessThan(before.y)
})

// Priority, "Needs you", the hidden count, and "Epic" leave a narrow card little room.
for (const [width, layout] of [
  [390, 'compact'],
  [320, 'compact'],
  [390, 'comfortable'],
  [320, 'comfortable'],
] as const) {
  test.describe(`on a ${width}px touch screen with ${layout} cards`, () => {
    test.use({ viewport: { width, height: 844 }, isMobile: true, hasTouch: true })

    test('a parent keeps its title and its badges clear of the controls', async ({
      page,
      kata,
    }) => {
      const credentials = await kata.launch(page)
      const parent = await kata.seedIssue(page, credentials, {
        title: 'Parent card waiting on a person',
        priority: 1,
        metadata: { 'work.attention': 'needs-human' },
      })
      await kata.seedIssue(page, credentials, {
        title: 'Subtask card',
        metadata: { 'work.attention': 'needs-human' },
        links: [{ type: 'parent', to_ref: parent.short_id }],
      })
      await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}&layout=board`)
      if (layout === 'compact') {
        await page.getByRole('button', { name: 'Display' }).click()
        await page.getByText('Compact', { exact: true }).click()
        await page.keyboard.press('Escape')
      }
      const fold = page.getByRole('button', { name: `Hide subtasks of ${parent.title}` })
      await expect(fold).toBeVisible()

      const card = page.locator('.card.foldable')
      const expectRoom = async () => {
        const layout = await card.evaluate((element) => {
          const box = (selector: string) => element.querySelector(selector)!.getBoundingClientRect()
          const items = [...element.querySelectorAll('.card-top > *')]
          return {
            title: box('.card-title').width,
            textEnd: Math.max(...items.map((item) => item.getBoundingClientRect().right)),
            // The arrow's whole tap area, which is wider than its glyph.
            tapStart: box('.card-fold').left,
          }
        })
        expect(layout.title).toBeGreaterThanOrEqual(24)
        expect(layout.textEnd).toBeLessThanOrEqual(layout.tapStart)
      }
      await expectRoom()

      await fold.click()
      await expect(card.locator('.card-hidden')).toHaveText('1 hidden')
      await expectRoom()
    })
  })
}
