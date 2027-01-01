import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import type { ComponentProps } from 'svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'

import { dismissFlash } from '@kenn-io/kit-ui'

import type { KataTaskSummary } from '../lib/kata/types'
import { maxDoneLimit } from '../lib/kata/board'
import { TaskDrafts } from '../lib/kata/taskDrafts'
import IssueBoard from './IssueBoard.svelte'

function task(overrides: Partial<KataTaskSummary>): KataTaskSummary {
  return {
    id: 1,
    uid: 'issue-uid',
    project_id: 7,
    project_uid: 'project-example',
    project_name: 'example-project',
    short_id: 'abc1',
    qualified_id: 'example-project#abc1',
    title: 'Untitled',
    status: 'open',
    metadata: {},
    revision: 1,
    author: 'user-a',
    labels: [],
    created_at: '2026-05-01T00:00:00Z',
    updated_at: '2026-05-01T00:00:00Z',
    ...overrides,
  }
}

// One card per state: Open (unclaimed), In progress (owned), Needs attention
// (an agent asked for a human), and Closed.
const triage = task({ id: 1, uid: 'u-triage', short_id: 'tri1', title: 'Triage inbox' })
const doing = task({
  id: 2,
  uid: 'u-doing',
  short_id: 'doi1',
  title: 'Write the parser',
  labels: ['bug'],
  priority: 1,
  owner: 'user-b',
})
const waiting = task({
  id: 4,
  uid: 'u-waiting',
  short_id: 'wai1',
  title: 'Choose a schema',
  owner: 'agent-a',
  metadata: { 'work.attention': 'needs-human', 'work.attention_msg': 'Pick one of two designs' },
})
const shipped = task({
  id: 3,
  uid: 'u-shipped',
  short_id: 'shp1',
  title: 'Ship the release',
  status: 'closed',
  closed_at: '2026-05-03T00:00:00Z',
})

type Props = ComponentProps<typeof IssueBoard>

// The board's fixture cards, typed here because the linter cannot resolve the
// component's prop types through ComponentProps.
const fixtureIssues: readonly KataTaskSummary[] = [triage, doing, waiting, shipped]

function baseProps(overrides: Partial<Props> = {}): Props {
  return {
    issues: fixtureIssues,
    selectedIssueUID: null,
    showProject: false,
    onOpenIssue: vi.fn(),
    onMoveIssue: vi.fn(async () => true),
    onCompleteIssue: vi.fn(async () => true),
    taskHref: (uid: string) => `/kata?issue=${uid}`,
    onOpenMatch: vi.fn(),
    ...overrides,
  }
}

function renderBoard(overrides: Partial<Props> = {}) {
  const props = baseProps(overrides)
  render(IssueBoard, { props })
  return props
}

// The app refreshes the board after a move, so these tests can hand the moved
// card back to the board the way that refresh does.
function renderMoving(moved: KataTaskSummary, overrides: Partial<Props> = {}) {
  const view = render(IssueBoard, { props: baseProps(overrides) })
  const issues = fixtureIssues
  let moves = 0
  const onMoveIssue = vi.fn(async (issue: KataTaskSummary): Promise<boolean> => {
    moves += 1
    if (moves === 1) {
      await view.rerender({
        issues: issues.map((candidate) => (candidate.uid === issue.uid ? moved : candidate)),
      })
    }
    return true
  })
  void view.rerender({ onMoveIssue })
  return { view, onMoveIssue }
}

function column(name: string): HTMLElement {
  return screen.getByRole('region', { name: new RegExp(`^${name},`) })
}

async function fillCompletion(dialog: HTMLElement): Promise<void> {
  await fireEvent.input(within(dialog).getByRole('textbox', { name: 'Evidence value' }), {
    target: { value: 'make test' },
  })
  await fireEvent.input(within(dialog).getByRole('textbox', { name: /Completion note/ }), {
    target: { value: 'Finished the parser and its tests; the suite passes.' },
  })
}

function cardButton(title: string): HTMLElement {
  return screen.getByRole('button', { name: title })
}

function dragTo(cardTitle: string, target: string, uid: string): Promise<void> {
  const transfer = { setData: vi.fn(), getData: () => uid, effectAllowed: '', dropEffect: '' }
  return (async () => {
    await fireEvent.dragStart(cardButton(cardTitle).closest('li')!, { dataTransfer: transfer })
    await fireEvent.dragOver(column(target), { dataTransfer: transfer })
    await fireEvent.drop(column(target), { dataTransfer: transfer })
  })()
}

afterEach(() => {
  cleanup()
  dismissFlash()
})

describe('IssueBoard columns', () => {
  it('shows the four states Kata records, with counts', () => {
    renderBoard()

    expect(
      within(screen.getByRole('region', { name: 'Issue board' }))
        .getAllByRole('region')
        .map((region) => region.getAttribute('aria-label')),
    ).toEqual(['Open, 1 card', 'In progress, 1 card', 'Needs attention, 1 card', 'Closed, 1 card'])
    expect(within(column('Open')).getByText('Triage inbox')).toBeTruthy()
    expect(within(column('In progress')).getByText('Write the parser')).toBeTruthy()
    expect(within(column('Needs attention')).getByText('Choose a schema')).toBeTruthy()
    expect(within(column('Closed')).getByText('Ship the release')).toBeTruthy()
  })

  it('says why each closed card was closed', () => {
    const closed = (id: number, title: string, closed_reason?: KataTaskSummary['closed_reason']) =>
      task({
        id,
        uid: `u-closed-${id}`,
        short_id: `cls${id}`,
        title,
        status: 'closed',
        closed_at: `2026-05-0${id}T00:00:00Z`,
        ...(closed_reason ? { closed_reason } : {}),
      })
    renderBoard({
      issues: [
        closed(1, 'Ship the release', 'done'),
        closed(2, 'Rewrite in another language', 'wontfix'),
        closed(3, 'Fix the same crash', 'duplicate'),
        closed(4, 'Plan the old migration', 'superseded'),
        closed(5, 'Imported without a reason'),
      ],
    })

    const card = (title: string) =>
      within(column('Closed')).getByRole('button', { name: new RegExp(`^${title}`) }).parentElement!
    expect(within(card('Ship the release')).getByText('Done')).toBeTruthy()
    expect(within(card('Rewrite in another language')).getByText("Won't do")).toBeTruthy()
    expect(within(card('Fix the same crash')).getByText('Duplicate')).toBeTruthy()
    expect(within(card('Plan the old migration')).getByText('Superseded')).toBeTruthy()
    expect(within(card('Imported without a reason')).queryByText(/Closed as/)).toBeNull()
  })

  it('shows priority, owner, and labels on the card', () => {
    renderBoard()

    const card = within(column('In progress')).getByRole('listitem')
    expect(within(card).getByText('P1')).toBeTruthy()
    expect(within(card).getByText('user-b')).toBeTruthy()
    expect(within(card).getByText('bug')).toBeTruthy()
  })

  it('shows a card whose due date cannot be read', () => {
    const metadata = { deadline_on: {} } as unknown as KataTaskSummary['metadata']
    renderBoard({ issues: [task({ title: 'Unreadable due date', metadata }), doing] })
    expect(cardButton('Unreadable due date')).toBeTruthy()
    expect(cardButton('Write the parser')).toBeTruthy()
  })

  it('says why a card needs attention', () => {
    const review = task({
      id: 5,
      uid: 'u-review',
      title: 'Review the docs',
      labels: ['needs-review'],
    })
    renderBoard({ issues: [waiting, review] })

    const waitingCard = cardButton('Choose a schema').closest('li')!
    expect(within(waitingCard).getByText('Needs you')).toBeTruthy()
    expect(within(waitingCard).getByText('Needs a human: Pick one of two designs')).toBeTruthy()
    const reviewCard = cardButton('Review the docs').closest('li')!
    expect(within(reviewCard).getByText('Review')).toBeTruthy()
    expect(within(reviewCard).queryByText('needs-review')).toBeNull()
    // A bare label repeats the badge, so only a reason with a message gets a visible line.
    expect(reviewCard.querySelector('.card-reason')).toBeNull()
    // The badge already says "Needs you", so the visible line is just the message.
    expect(waitingCard.querySelector('.card-reason')?.textContent?.trim()).toBe(
      'Pick one of two designs',
    )
    expect(
      screen.getByRole('button', {
        name: 'Choose a schema',
        description: /Needs a human: Pick one of two designs/,
      }),
    ).toBeTruthy()
  })

  it('shows a review note on the attention card', () => {
    renderBoard({
      issues: [
        task({
          title: 'Review the fix',
          labels: ['needs-review'],
          metadata: { 'work.attention_msg': 'Commit the fix' },
        }),
      ],
    })

    const card = cardButton('Review the fix').closest('li')!
    expect(card.querySelector('.card-reason')?.textContent?.trim()).toBe('Commit the fix')
    expect(within(card).getByText('Needs review: Commit the fix')).toBeTruthy()
  })

  it('keeps blocked and parked work in its own column and says why it is not ready', () => {
    const blocked = task({
      id: 6,
      uid: 'u-blocked',
      title: 'Ship after review',
      open_blocked_by: [
        { uid: 'u-review', short_id: 'rev1', qualified_id: 'example-project#rev1' },
      ],
    })
    const someday = task({
      id: 7,
      uid: 'u-someday',
      title: 'Try a dark theme',
      owner: 'agent-a',
      metadata: { someday: true },
    })
    renderBoard({ issues: [blocked, someday] })

    expect(
      within(within(column('Open')).getByRole('listitem')).getByText('Waiting on rev1'),
    ).toBeTruthy()
    expect(
      within(within(column('In progress')).getByRole('listitem')).getByText('Someday'),
    ).toBeTruthy()
    expect(column('Needs attention').getAttribute('aria-label')).toBe('Needs attention, 0 cards')
  })

  it("shows only requests in the viewer's inbox", () => {
    const asked = task({
      id: 8,
      uid: 'u-asked',
      title: 'Pick a release date',
      metadata: { 'notify.Y29vcmRpbmF0b3I': { from: 'agent-a', message: 'Pick a date' } },
    })
    renderBoard({ issues: [asked], viewer: { actor: 'reviewer', inbox: 'reviewer' } })
    expect(within(column('Open')).getByText('Pick a release date')).toBeTruthy()
    cleanup()

    renderBoard({ issues: [asked], viewer: { actor: 'coordinator', inbox: 'coordinator' } })
    expect(within(column('Needs attention')).getByText('Pick a release date')).toBeTruthy()
  })

  it('opens the issue when its card is clicked', async () => {
    const props = renderBoard()

    await fireEvent.click(cardButton('Triage inbox'))

    expect(props.onOpenIssue).toHaveBeenCalledWith(triage)
  })

  it('moves focus between cards and columns with the arrow keys', async () => {
    const second = task({ id: 9, uid: 'u-two', title: 'Second open' })
    renderBoard({ issues: [triage, second, doing] })

    cardButton('Triage inbox').focus()
    await fireEvent.keyDown(cardButton('Triage inbox'), { key: 'ArrowDown' })
    expect(document.activeElement).toBe(cardButton('Second open'))
    await fireEvent.keyDown(cardButton('Second open'), { key: 'ArrowRight' })
    expect(document.activeElement).toBe(cardButton('Write the parser'))
  })
})

describe('IssueBoard column strip', () => {
  it('lists each column with its count and marks the one in view', () => {
    renderBoard()

    const strip = screen.getByRole('navigation', { name: 'Board columns' })
    const buttons = within(strip).getAllByRole('button')
    expect(buttons.map((button) => button.textContent?.replace(/\s+/g, ' ').trim())).toEqual([
      'Open 1',
      'In progress 1',
      'Needs attention 1',
      'Closed 1',
    ])
    expect(buttons.map((button) => button.getAttribute('aria-current'))).toEqual([
      'true',
      null,
      null,
      null,
    ])
  })

  it('brings a column into view when its name is tapped', async () => {
    const scrolled: [Element, ScrollIntoViewOptions | boolean | undefined][] = []
    const scrollIntoView = vi
      .spyOn(Element.prototype, 'scrollIntoView')
      .mockImplementation(function (this: Element, options) {
        scrolled.push([this, options])
      })
    renderBoard()

    const strip = screen.getByRole('navigation', { name: 'Board columns' })
    await fireEvent.click(within(strip).getByRole('button', { name: 'Closed 1' }))

    // The strip also scrolls its own names; only the Closed column moves the board.
    const columns = scrolled.filter(([element]) => element.matches('section'))
    expect(columns).toEqual([
      [column('Closed'), expect.objectContaining({ inline: 'start', block: 'nearest' })],
    ])
    expect(
      within(strip).getByRole('button', { name: 'Closed 1' }).getAttribute('aria-current'),
    ).toBe('true')
    scrollIntoView.mockRestore()
  })
})

describe('IssueBoard collapsed column from the strip', () => {
  it('expands a collapsed column when its name is tapped', async () => {
    const scrollIntoView = vi
      .spyOn(Element.prototype, 'scrollIntoView')
      .mockImplementation(() => {})
    const onToggleColumn = vi.fn()
    renderBoard({ collapsedColumns: ['done'], onToggleColumn })

    const strip = screen.getByRole('navigation', { name: 'Board columns' })
    await fireEvent.click(within(strip).getByRole('button', { name: 'Closed 1' }))

    expect(onToggleColumn).toHaveBeenCalledWith('done')
    await fireEvent.click(within(strip).getByRole('button', { name: 'Open 1' }))
    expect(onToggleColumn).toHaveBeenCalledOnce()
    scrollIntoView.mockRestore()
  })
})

describe('IssueBoard moves', () => {
  it('claims a card moved from Open to In progress with Alt+ArrowRight', async () => {
    const props = renderBoard()

    await fireEvent.keyDown(cardButton('Triage inbox'), { key: 'ArrowRight', altKey: true })

    expect(props.onMoveIssue).toHaveBeenCalledWith(triage, { claim: true })
    await waitFor(() => expect(screen.getByText('Moved Triage inbox to In progress.')).toBeTruthy())
  })

  it('puts focus on the moved card after a move from its menu', async () => {
    const claimed = { ...triage, owner: 'user-a', revision: 2 }
    renderMoving(claimed)

    await fireEvent.click(screen.getByRole('button', { name: 'Actions for Triage inbox' }))
    await fireEvent.click(
      within(screen.getByRole('menu')).getByRole('menuitem', { name: 'Move to In progress' }),
    )

    await waitFor(() => expect(document.activeElement).toBe(cardButton('Triage inbox')))
  })

  it('releases a card moved from In progress back to Open', async () => {
    const props = renderBoard()

    await fireEvent.keyDown(cardButton('Write the parser'), { key: 'ArrowLeft', altKey: true })

    expect(props.onMoveIssue).toHaveBeenCalledWith(doing, { release: true })
    // Taking away someone's claim is named, not left implied by the column.
    expect(
      await screen.findByText('Moved Write the parser to Open and released user-b.'),
    ).toBeTruthy()
  })

  it("names the owner a move to Open releases in the card's menu", async () => {
    renderBoard()

    await fireEvent.click(screen.getByRole('button', { name: 'Actions for Write the parser' }))

    expect(
      within(screen.getByRole('menu')).getByRole('menuitem', {
        name: 'Move to Open and release user-b',
      }),
    ).toBeTruthy()
  })

  it('confirms a card added from the board where everyone can see it', async () => {
    const onAddCard = vi.fn(async () => true)
    renderBoard({ onAddCard })

    await fireEvent.click(screen.getByRole('button', { name: 'Add card to Open' }))
    const title = screen.getByRole('textbox', { name: 'New card in Open' })
    await fireEvent.input(title, { target: { value: 'Write the changelog' } })
    await fireEvent.keyDown(title, { key: 'Enter' })

    // On a large board the new card can land past the cards shown, so the
    // confirmation is a visible flash, not only screen-reader text.
    await waitFor(() =>
      expect(document.querySelector('.kit-flash-stack')?.textContent).toContain(
        'Added Write the changelog to Open.',
      ),
    )
  })

  it('keeps matching tasks after a failed retry and clears them after a successful retry', async () => {
    const candidates = [{ uid: 'u1', short_id: 'k-1', title: 'Buy milk' }]
    let retries = 0
    const onAddCard = vi.fn(async (_title: string, forceNew?: boolean) =>
      forceNew ? ++retries > 1 : { candidates },
    )
    const onOpenMatch = vi.fn()
    renderBoard({ onAddCard, onOpenMatch })

    await fireEvent.click(screen.getByRole('button', { name: 'Add card to Open' }))
    const title = screen.getByRole('textbox', { name: 'New card in Open' })
    await fireEvent.input(title, { target: { value: 'Buy milk' } })
    await fireEvent.keyDown(title, { key: 'Enter' })

    const open = within(column('Open'))
    const link = await open.findByRole('link', { name: /k-1\s+Buy milk/ })
    expect(open.getByText('Matches 1 existing task')).toBeTruthy()
    expect(onAddCard).toHaveBeenLastCalledWith('Buy milk')

    await fireEvent.click(link)
    expect(onOpenMatch).toHaveBeenCalledWith('u1')

    await fireEvent.click(open.getByRole('button', { name: 'Add' }))
    await screen.findByText('Could not add Buy milk.')
    expect(onAddCard).toHaveBeenLastCalledWith('Buy milk', true)
    expect(open.getByRole('link', { name: /k-1/ })).toBeTruthy()
    expect((title as HTMLTextAreaElement).value).toBe('Buy milk')

    await fireEvent.click(open.getByRole('button', { name: 'Add' }))
    await waitFor(() => expect(open.queryByRole('link', { name: /k-1/ })).toBeNull())
    expect(onAddCard).toHaveBeenLastCalledWith('Buy milk', true)
  })

  it('clears matching tasks when the title changes', async () => {
    const candidates = [{ uid: 'u1', short_id: 'k-1', title: 'Buy milk' }]
    renderBoard({ onAddCard: vi.fn(async () => ({ candidates })) })
    const open = within(column('Open'))

    await fireEvent.click(screen.getByRole('button', { name: 'Add card to Open' }))
    const title = screen.getByRole('textbox', { name: 'New card in Open' })
    await fireEvent.input(title, { target: { value: 'Buy milk' } })
    await fireEvent.keyDown(title, { key: 'Enter' })
    await open.findByRole('link', { name: /k-1/ })

    await fireEvent.input(title, { target: { value: 'Buy oat milk' } })
    await waitFor(() => expect(open.queryByRole('link', { name: /k-1/ })).toBeNull())
  })

  it('keeps the card in its target column while the move is pending', async () => {
    let finish: (value: boolean) => void = () => {}
    renderBoard({
      onMoveIssue: vi.fn(() => new Promise<boolean>((resolve) => (finish = resolve))),
    })

    await fireEvent.keyDown(cardButton('Triage inbox'), { key: 'ArrowRight', altKey: true })

    expect(within(column('In progress')).getByText('Triage inbox')).toBeTruthy()
    finish(false)
    await waitFor(() => expect(within(column('Open')).getByText('Triage inbox')).toBeTruthy())
    // An earlier step of the move may have saved, so claim nothing about where
    // the card is; the refreshed board shows that.
    expect(screen.getByText('Could not finish moving Triage inbox.')).toBeTruthy()
    expect(screen.queryByText(/back in/)).toBeNull()
  })

  it('asks the owner from the card menu without moving the card', async () => {
    const onAskIssue = vi.fn(async () => true)
    const props = renderBoard({ onAskIssue })

    await fireEvent.click(screen.getByRole('button', { name: 'Actions for Write the parser' }))
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Ask user-b…' }))
    const dialog = screen.getByRole('dialog', { name: 'Ask user-b' })
    const send = within(dialog).getByRole('button', { name: 'Send request' })
    expect(send.hasAttribute('disabled')).toBe(true)
    const message = within(dialog).getByRole('textbox', { name: 'Message' })
    await fireEvent.input(message, {
      target: { value: '  Which parser API should ship?  ' },
    })
    await fireEvent.keyDown(message, { key: 'Enter', keyCode: 229 })
    expect(onAskIssue).not.toHaveBeenCalled()
    await fireEvent.click(send)

    expect(onAskIssue).toHaveBeenCalledWith(doing, 'user-b', 'Which parser API should ship?')
    expect(props.onMoveIssue).not.toHaveBeenCalled()
    expect(await screen.findByText('Asked user-b about Write the parser.')).toBeTruthy()
    expect(within(column('In progress')).getByText('Write the parser')).toBeTruthy()
  })

  it('explains a refused request inside the Ask dialog and keeps the message', async () => {
    const onAskIssue = vi.fn(async () => false)
    renderBoard({ onAskIssue, mutationMessage: 'validation: message is not allowed' })

    await fireEvent.click(screen.getByRole('button', { name: 'Actions for Write the parser' }))
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Ask user-b…' }))
    const dialog = screen.getByRole('dialog', { name: 'Ask user-b' })
    const field = within(dialog).getByRole('textbox', { name: 'Message' })
    await fireEvent.input(field, { target: { value: 'Which parser API should ship?' } })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Send request' }))

    expect(await within(dialog).findByRole('alert')).toHaveProperty(
      'textContent',
      expect.stringContaining('validation: message is not allowed'),
    )
    expect((field as HTMLTextAreaElement).value).toBe('Which parser API should ship?')
  })

  it('counts a request in bytes, as the daemon does, before it is sent', async () => {
    const onAskIssue = vi.fn(async () => true)
    renderBoard({ onAskIssue })

    await fireEvent.click(screen.getByRole('button', { name: 'Actions for Write the parser' }))
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Ask user-b…' }))
    const dialog = screen.getByRole('dialog', { name: 'Ask user-b' })
    // 400 characters, but 1,200 bytes in UTF-8: over the daemon's 1,024-byte limit.
    await fireEvent.input(within(dialog).getByRole('textbox', { name: 'Message' }), {
      target: { value: '界'.repeat(400) },
    })

    expect(within(dialog).getByText('Too long: 1,200 of 1,024 bytes.')).toBeTruthy()
    const send = within(dialog).getByRole('button', { name: 'Send request' })
    expect(send.hasAttribute('disabled')).toBe(true)
    await fireEvent.click(send)
    expect(onAskIssue).not.toHaveBeenCalled()
  })

  it('asks the author when nobody owns the card, and never offers to ask yourself', async () => {
    renderBoard({ onAskIssue: vi.fn(async () => true), viewer: { actor: 'user-b' } })

    await fireEvent.click(screen.getByRole('button', { name: 'Actions for Triage inbox' }))
    expect(screen.getByRole('menuitem', { name: 'Ask user-a…' })).toBeTruthy()
    await fireEvent.keyDown(screen.getByRole('menu'), { key: 'Escape' })
    await fireEvent.click(screen.getByRole('button', { name: 'Actions for Write the parser' }))
    expect(screen.queryByRole('menuitem', { name: /^Ask/ })).toBeNull()
  })

  it('clears attention when a card leaves Needs attention for In progress', async () => {
    const props = renderBoard()

    await fireEvent.keyDown(cardButton('Choose a schema'), { key: 'ArrowLeft', altKey: true })

    expect(props.onMoveIssue).toHaveBeenCalledWith(waiting, {
      clearAttention: {
        metadata: { 'work.attention': 'ok', 'work.attention_msg': null },
        removeLabels: [],
      },
    })
  })

  it('says that moving a card out of Needs attention marks it handled', async () => {
    renderBoard()

    expect(
      screen.getByRole('button', {
        name: 'Choose a schema',
        description: /Moving it out of Needs attention marks it handled\./,
      }),
    ).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: 'Actions for Choose a schema' }))
    expect(
      within(screen.getByRole('menu'))
        .getAllByRole('menuitem')
        .map((item) => item.textContent?.trim()),
    ).toContain('Mark handled and move to In progress')
    await fireEvent.click(
      screen.getByRole('menuitem', { name: 'Mark handled and move to In progress' }),
    )
    await screen.findByText('Moved Choose a schema to In progress and marked it handled.')
  })

  it('never moves a card into Needs attention: Alt+→ skips it and it takes no drops', async () => {
    const props = renderBoard()

    await fireEvent.keyDown(cardButton('Write the parser'), { key: 'ArrowRight', altKey: true })
    expect(screen.getByRole('dialog', { name: 'Complete task' })).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))

    await dragTo('Triage inbox', 'Needs attention', 'u-triage')
    expect(props.onMoveIssue).not.toHaveBeenCalled()
    expect(within(column('Open')).getByText('Triage inbox')).toBeTruthy()
  })

  it('asks for a completion note before a card dropped on Closed closes', async () => {
    const props = renderBoard()

    await dragTo('Triage inbox', 'Closed', 'u-triage')

    expect(props.onMoveIssue).not.toHaveBeenCalled()
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fireEvent.click(within(dialog).getByRole('radio', { name: /Won't do/ }))
    await fireEvent.input(within(dialog).getByRole('textbox'), {
      target: { value: 'No longer needed because the inbox flow was replaced last week.' },
    })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))

    expect(props.onCompleteIssue).toHaveBeenCalledWith(triage, {
      reason: 'wontfix',
      message: 'No longer needed because the inbox flow was replaced last week.',
      evidence: [],
    })
  })

  it('keeps the completion note when the daemon refuses the close', async () => {
    const note = 'No longer needed because the inbox flow was replaced last week.'
    const props = renderBoard({ onCompleteIssue: vi.fn(async () => false) })

    await dragTo('Triage inbox', 'Closed', 'u-triage')
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fireEvent.click(within(dialog).getByRole('radio', { name: /Won't do/ }))
    await fireEvent.input(within(dialog).getByRole('textbox'), { target: { value: note } })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))

    await waitFor(() => expect(props.onCompleteIssue).toHaveBeenCalledOnce())
    const stillOpen = screen.getByRole('dialog', { name: 'Complete task' })
    expect(within(stillOpen).getByRole('textbox')).toHaveProperty('value', note)
    expect(within(column('Open')).getByText('Triage inbox')).toBeTruthy()
  })

  it('closes the completion form once the daemon accepts the close', async () => {
    renderBoard()

    await dragTo('Triage inbox', 'Closed', 'u-triage')
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fireEvent.click(within(dialog).getByRole('radio', { name: /Won't do/ }))
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))

    await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Complete task' })).toBeNull())
  })

  // Completing from the keyboard or the card menu removes the card that
  // opened the form, so focus must follow it to Closed.
  function renderCompleting(overrides: Partial<Props> = {}) {
    const view = render(IssueBoard, { props: baseProps(overrides) })
    const closed = { ...doing, status: 'closed' as const, closed_at: '2026-05-04T00:00:00Z' }
    const onCompleteIssue = vi.fn(async (): Promise<boolean> => {
      await view.rerender({
        issues: fixtureIssues.map((issue) => (issue.uid === doing.uid ? closed : issue)),
      })
      return true
    })
    void view.rerender({ onCompleteIssue })
    return { onCompleteIssue }
  }

  async function completeWontDo(): Promise<void> {
    const dialog = await screen.findByRole('dialog', { name: 'Complete task' })
    await fireEvent.click(within(dialog).getByRole('radio', { name: /Won't do/ }))
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))
  }

  it('puts focus on a card completed with Alt+ArrowRight in Closed', async () => {
    const { onCompleteIssue } = renderCompleting()

    cardButton('Write the parser').focus()
    await fireEvent.keyDown(cardButton('Write the parser'), { key: 'ArrowRight', altKey: true })
    await completeWontDo()

    await waitFor(() => expect(onCompleteIssue).toHaveBeenCalledOnce())
    await waitFor(() => expect(document.activeElement).toBe(cardButton('Write the parser')))
    expect(column('Closed').contains(document.activeElement)).toBe(true)
  })

  it('puts focus on a collapsed Closed column after a menu completion', async () => {
    const { onCompleteIssue } = renderCompleting({
      collapsedColumns: ['done'],
      onToggleColumn: vi.fn(),
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Actions for Write the parser' }))
    await fireEvent.click(
      within(screen.getByRole('menu')).getByRole('menuitem', { name: 'Move to Closed' }),
    )
    await completeWontDo()

    await waitFor(() => expect(onCompleteIssue).toHaveBeenCalledOnce())
    await waitFor(() =>
      expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Expand Closed' })),
    )
  })

  it('reopens and claims a Closed card dragged into In progress', async () => {
    const props = renderBoard()

    await dragTo('Ship the release', 'In progress', 'u-shipped')

    expect(props.onMoveIssue).toHaveBeenCalledWith(shipped, { reopen: true, claim: true })
  })

  it('offers the columns a card can move to, then Ask, from the card menu', async () => {
    const props = renderBoard({ onAskIssue: vi.fn(async () => true) })

    await fireEvent.click(screen.getByRole('button', { name: 'Actions for Triage inbox' }))
    const menu = screen.getByRole('menu')
    expect(
      within(menu)
        .getAllByRole('menuitem')
        .map((item) => item.textContent?.trim()),
    ).toEqual(['Move to In progress', 'Move to Closed', 'Ask user-a…'])
    await fireEvent.click(within(menu).getByRole('menuitem', { name: 'Move to In progress' }))

    expect(props.onMoveIssue).toHaveBeenCalledWith(triage, { claim: true })
  })

  it('starts no move, ask, or add while another change is still saving', async () => {
    const onAskIssue = vi.fn(async () => true)
    const onAddCard = vi.fn(async () => true)
    const props = renderBoard({ busy: true, onAskIssue, onAddCard })

    await fireEvent.keyDown(cardButton('Triage inbox'), { key: 'ArrowRight', altKey: true })
    await dragTo('Triage inbox', 'In progress', 'u-triage')
    expect(props.onMoveIssue).not.toHaveBeenCalled()
    expect(
      screen.getByRole('button', { name: 'Actions for Triage inbox' }).hasAttribute('disabled'),
    ).toBe(true)
    await fireEvent.click(within(column('Open')).getByRole('button', { name: 'Add card to Open' }))
    const title = within(column('Open')).getByRole('textbox', { name: 'New card in Open' })
    await fireEvent.input(title, { target: { value: 'Waits for the save' } })
    expect(
      within(column('Open')).getByRole('button', { name: 'Add' }).hasAttribute('disabled'),
    ).toBe(true)
    // Enter submits without the button, so it must wait for the save too.
    await fireEvent.keyDown(title, { key: 'Enter' })
    expect(onAddCard).not.toHaveBeenCalled()
  })

  it('says when the current filters hide a card it just added, and offers to clear them', async () => {
    const onAddCard = vi.fn(async () => true)
    const onClearFilters = vi.fn()
    renderBoard({ onAddCard, newCardHidden: () => true, onClearFilters })

    await fireEvent.click(within(column('Open')).getByRole('button', { name: 'Add card to Open' }))
    const title = within(column('Open')).getByRole('textbox', { name: 'New card in Open' })
    await fireEvent.input(title, { target: { value: 'Hidden by the label filter' } })
    await fireEvent.keyDown(title, { key: 'Enter' })

    const note = await within(column('Open')).findByText(
      'Added Hidden by the label filter, but the current filters hide it.',
    )
    expect(note).toBeTruthy()
    await fireEvent.click(within(column('Open')).getByRole('button', { name: 'Clear filters' }))
    expect(onClearFilters).toHaveBeenCalledOnce()
  })

  it('says nothing extra when the added card is visible', async () => {
    const onAddCard = vi.fn(async () => true)
    renderBoard({ onAddCard, newCardHidden: () => false, onClearFilters: vi.fn() })

    await fireEvent.click(within(column('Open')).getByRole('button', { name: 'Add card to Open' }))
    const title = within(column('Open')).getByRole('textbox', { name: 'New card in Open' })
    await fireEvent.input(title, { target: { value: 'Shows up' } })
    await fireEvent.keyDown(title, { key: 'Enter' })

    await waitFor(() => expect(onAddCard).toHaveBeenCalledOnce())
    expect(within(column('Open')).queryByText(/the current filters hide it/)).toBeNull()
    expect(within(column('Open')).queryByRole('button', { name: 'Clear filters' })).toBeNull()
  })

  it('keeps the note when the refreshed board shows the task already completed', async () => {
    const board: { view?: ReturnType<typeof render> } = {}
    const onCompleteIssue = vi.fn<(issue: KataTaskSummary) => Promise<boolean>>(async () => {
      // The close saved but its response was lost, or someone else closed it first.
      await board.view!.rerender({
        issues: fixtureIssues.map((issue: KataTaskSummary) =>
          issue.uid === doing.uid
            ? {
                ...issue,
                status: 'closed' as const,
                closed_at: '2026-05-04T00:00:00Z',
                revision: 2,
              }
            : issue,
        ),
      })
      return false
    })
    board.view = render(IssueBoard, {
      props: baseProps({
        onCompleteIssue,
        mutationMessage:
          'The write result is uncertain. Kata refreshed current authority before retry.',
      }),
    })

    await fireEvent.keyDown(cardButton('Write the parser'), { key: 'ArrowRight', altKey: true })
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fillCompletion(dialog)
    const note = within(dialog).getByRole<HTMLTextAreaElement>('textbox', {
      name: /Completion note/,
    }).value
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))

    expect((await within(dialog).findByRole('alert')).textContent).toContain('already completed')
    expect(
      within(dialog).getByRole<HTMLTextAreaElement>('textbox', { name: /Completion note/ }).value,
    ).toBe(note)
    const button = await within(dialog).findByRole<HTMLButtonElement>('button', {
      name: 'Complete',
    })
    expect(button.disabled).toBe(true)
    expect(onCompleteIssue).toHaveBeenCalledOnce()
  })

  it('says when a refused close leaves the task outside the filters, and stops retrying', async () => {
    const board: { view?: ReturnType<typeof render> } = {}
    const onCompleteIssue = vi.fn<(issue: KataTaskSummary) => Promise<boolean>>(async () => {
      // Someone reassigned the task; the refreshed, owner-filtered board drops it.
      await board.view!.rerender({
        issues: fixtureIssues.filter((issue: KataTaskSummary) => issue.uid !== doing.uid),
      })
      return false
    })
    board.view = render(IssueBoard, {
      props: baseProps({
        onCompleteIssue,
        mutationMessage:
          'The write result is uncertain. Kata refreshed current authority before retry.',
      }),
    })

    await fireEvent.keyDown(cardButton('Write the parser'), { key: 'ArrowRight', altKey: true })
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fillCompletion(dialog)
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))

    const alert = await within(screen.getByRole('dialog', { name: 'Complete task' })).findByRole(
      'alert',
    )
    // A lost response can hide a close that went through; say so, and keep the app's warning.
    expect(alert.textContent).toContain('The write result is uncertain.')
    expect(alert.textContent).toContain('the close may have saved')
    expect(alert.textContent).toContain('Logbook')
    const complete = await within(screen.getByRole('dialog', { name: 'Complete task' })).findByRole(
      'button',
      { name: 'Complete' },
    )
    expect(complete.hasAttribute('disabled')).toBe(true)
    expect(
      within(screen.getByRole('dialog', { name: 'Complete task' })).getByRole('textbox', {
        name: /Completion note/,
      }),
    ).toHaveProperty('value', 'Finished the parser and its tests; the suite passes.')
    // The keyboard shortcut must honour the disabled button too.
    await fireEvent.keyDown(
      within(screen.getByRole('dialog', { name: 'Complete task' })).getByRole('textbox', {
        name: /Completion note/,
      }),
      { key: 'Enter', ctrlKey: true },
    )
    await new Promise((resolve) => setTimeout(resolve, 50))
    expect(onCompleteIssue).toHaveBeenCalledOnce()
  })

  it('explains a refused completion inside the form and keeps the draft', async () => {
    const onCompleteIssue = vi.fn(async () => false)
    renderBoard({
      onCompleteIssue,
      mutationMessage: 'validation: evidence commit xyz is not a commit',
    })

    await fireEvent.keyDown(cardButton('Write the parser'), { key: 'ArrowRight', altKey: true })
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fireEvent.input(within(dialog).getByRole('textbox', { name: 'Evidence value' }), {
      target: { value: 'make test' },
    })
    await fireEvent.input(within(dialog).getByRole('textbox', { name: /Completion note/ }), {
      target: { value: 'Finished the parser and its tests; the suite passes.' },
    })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))

    const alert = await within(dialog).findByRole('alert')
    expect(alert.textContent).toContain('evidence commit xyz is not a commit')
    expect(within(dialog).getByRole('textbox', { name: /Completion note/ })).toHaveProperty(
      'value',
      'Finished the parser and its tests; the suite passes.',
    )
  })

  it('closes the revision the form opened with, even after a live refresh', async () => {
    const onCompleteIssue = vi.fn<(issue: KataTaskSummary) => Promise<boolean>>(async () => true)
    const view = render(IssueBoard, { props: baseProps({ onCompleteIssue }) })

    await fireEvent.keyDown(cardButton('Write the parser'), { key: 'ArrowRight', altKey: true })
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    // An agent renames the issue while the form is open; the board refreshes live.
    await view.rerender({
      issues: fixtureIssues.map((issue: KataTaskSummary) =>
        issue.uid === doing.uid
          ? { ...issue, title: 'Write the parser v2', revision: issue.revision + 1 }
          : issue,
      ),
    })
    await fillCompletion(dialog)
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))

    await waitFor(() => expect(onCompleteIssue).toHaveBeenCalledOnce())
    // The daemon refuses this stale revision rather than closing what the form never showed.
    expect(onCompleteIssue.mock.calls[0]![0]).toMatchObject({
      uid: doing.uid,
      revision: doing.revision,
    })
  })

  it('shows the issue as it now is after a refused close, and a deliberate retry closes that', async () => {
    // The mock needs the rendered board, which exists only after it is created.
    const board: { view?: ReturnType<typeof render> } = {}
    const newer = { ...doing, title: 'Write the parser v2', revision: doing.revision + 1 }
    const onCompleteIssue = vi.fn<(issue: KataTaskSummary) => Promise<boolean>>(async () => {
      if (onCompleteIssue.mock.calls.length > 1) return true
      // The app refreshes the board before it reports the refusal.
      await board.view!.rerender({
        issues: fixtureIssues.map((issue: KataTaskSummary) =>
          issue.uid === doing.uid ? newer : issue,
        ),
      })
      return false
    })
    board.view = render(IssueBoard, { props: baseProps({ onCompleteIssue }) })

    await fireEvent.keyDown(cardButton('Write the parser'), { key: 'ArrowRight', altKey: true })
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fillCompletion(dialog)
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))

    await within(dialog).findByText('Write the parser v2')
    const retry = await within(screen.getByRole('dialog', { name: 'Complete task' })).findByRole(
      'button',
      { name: 'Complete' },
    )
    await fireEvent.click(retry)
    await waitFor(() => expect(onCompleteIssue).toHaveBeenCalledTimes(2))
    expect(onCompleteIssue.mock.calls[1]![0]).toMatchObject({ revision: newer.revision })
  })

  it('drops open forms when the app fences drafts after a lost session', async () => {
    const onAskIssue = vi.fn(async () => true)
    const onAddCard = vi.fn(async () => true)
    const view = render(IssueBoard, { props: baseProps({ onAskIssue, onAddCard }) })

    await fireEvent.click(within(column('Open')).getByRole('button', { name: 'Add card to Open' }))
    await fireEvent.input(
      within(column('Open')).getByRole('textbox', { name: 'New card in Open' }),
      { target: { value: 'Typed before the session ended' } },
    )
    await fireEvent.click(screen.getByRole('button', { name: 'Actions for Write the parser' }))
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Ask user-b…' }))
    await fireEvent.input(screen.getByRole('textbox', { name: 'Message' }), {
      target: { value: 'Typed before the session ended' },
    })

    await view.rerender({ draftFenceGeneration: 1 })

    expect(screen.queryByRole('dialog', { name: 'Ask user-b' })).toBeNull()
    expect(within(column('Open')).queryByRole('textbox', { name: 'New card in Open' })).toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Actions for Write the parser' }))
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Ask user-b…' }))
    expect(screen.getByRole('textbox', { name: 'Message' })).toHaveProperty('value', '')
    expect(onAskIssue).not.toHaveBeenCalled()
    expect(onAddCard).not.toHaveBeenCalled()
  })

  it('keeps the completion form open when the app fences drafts', async () => {
    const view = render(IssueBoard, { props: baseProps() })

    await fireEvent.keyDown(cardButton('Write the parser'), { key: 'ArrowRight', altKey: true })
    expect(screen.getByRole('dialog', { name: 'Complete task' })).toBeTruthy()

    await view.rerender({ draftFenceGeneration: 1 })

    expect(screen.getByRole('dialog', { name: 'Complete task' })).toBeTruthy()
  })

  it('does not move cards and says why when changes are blocked', async () => {
    const props = renderBoard({ moveBlockedReason: 'This credential is read-only.' })

    await fireEvent.keyDown(cardButton('Triage inbox'), { key: 'ArrowRight', altKey: true })

    expect(props.onMoveIssue).not.toHaveBeenCalled()
    expect(screen.queryByRole('button', { name: 'Actions for Triage inbox' })).toBeNull()
    expect(within(column('Open')).getByRole('listitem').getAttribute('draggable')).toBe('false')
    expect(screen.getByText('This credential is read-only.')).toBeTruthy()
  })
})

describe('IssueBoard after a move', () => {
  it('briefly highlights the card where it landed', async () => {
    renderMoving({ ...triage, owner: 'kata-web' })

    await fireEvent.keyDown(cardButton('Triage inbox'), { key: 'ArrowRight', altKey: true })

    await waitFor(() =>
      expect(
        within(column('In progress')).getByRole('button', { name: 'Triage inbox' }).closest('li')!
          .classList,
      ).toContain('just-moved'),
    )
  })

  it('confirms a move without Undo, and leaves Ctrl+Z to the browser', async () => {
    // Every move is one kata action; moving the card back reverses it.
    const { onMoveIssue } = renderMoving({ ...triage, owner: 'kata-web' })

    await fireEvent.keyDown(cardButton('Triage inbox'), { key: 'ArrowRight', altKey: true })
    await screen.findByText('Moved Triage inbox to In progress.')
    expect(screen.queryByRole('button', { name: 'Undo' })).toBeNull()
    await fireEvent.keyDown(cardButton('Triage inbox'), { key: 'z', ctrlKey: true })

    expect(onMoveIssue).toHaveBeenCalledOnce()
  })
})

describe('IssueBoard epics and subtasks', () => {
  const epic = task({
    id: 20,
    uid: 'u-epic',
    short_id: 'epc1',
    title: 'Launch the board',
    priority: 2,
    child_counts: { open: 2, total: 3 },
  })
  const firstChild = task({
    id: 21,
    uid: 'u-child-a',
    title: 'Draw the columns',
    priority: 1,
    parent: { uid: 'u-epic', short_id: 'epc1' },
  })
  const elsewhereChild = task({
    id: 23,
    uid: 'u-child-c',
    title: 'Review the copy',
    owner: 'user-b',
    parent: { uid: 'u-epic', short_id: 'epc1' },
  })

  it('marks epic cards and lists their subtasks underneath in the same column', () => {
    renderBoard({ issues: [firstChild, epic, elsewhereChild] })

    const cards = within(column('Open')).getAllByRole('listitem')
    expect(cards.map((card) => card.querySelector('.card-title')?.textContent)).toEqual([
      'Launch the board',
      'Draw the columns',
    ])
    expect(within(cards[0]!).getByText('Epic')).toBeTruthy()
    expect(cards.map((card) => card.getAttribute('data-depth'))).toEqual(['0', '1'])
    expect(
      screen.getByRole('button', {
        name: 'Draw the columns',
        description: /Subtask of Launch the board/,
      }),
    ).toBeTruthy()
  })

  it('shows which epic a subtask belongs to when the epic is in another column', () => {
    renderBoard({ issues: [epic, elsewhereChild] })

    const card = within(column('In progress')).getByRole('listitem')
    expect(card.getAttribute('data-depth')).toBe('0')
    expect(within(card).getByText('epc1').closest('.card-parent')).toBeTruthy()
  })

  const grandchild = task({
    id: 24,
    uid: 'u-grandchild',
    title: 'Pick the colors',
    parent: { uid: 'u-child-a', short_id: 'abc1' },
  })

  it.each([false, true])('folds and unfolds from the arrow (compact: %s)', async (compact) => {
    const onToggleParent = vi.fn()
    const onOpenIssue = vi.fn()
    const issues = [epic, firstChild, grandchild]
    const view = render(IssueBoard, {
      props: baseProps({ issues, compact, onToggleParent, onOpenIssue }),
    })

    const hide = screen.getByRole('button', { name: 'Hide subtasks of Launch the board' })
    expect(hide.getAttribute('aria-expanded')).toBe('true')
    expect(screen.queryByText(/hidden$/)).toBeNull()
    await fireEvent.click(hide)
    expect(onToggleParent).toHaveBeenCalledExactlyOnceWith('u-epic')
    expect(onOpenIssue).not.toHaveBeenCalled()

    await view.rerender({ foldedParents: ['u-epic'] })
    const show = screen.getByRole('button', { name: 'Show 2 subtasks of Launch the board' })
    expect(show.getAttribute('aria-expanded')).toBe('false')
    // Folding keeps the Epic badge, and the count sits last, next to the arrow.
    const badges = [...show.closest('li')!.querySelector('.card-top')!.children]
    expect(badges.slice(-2).map((badge) => badge.textContent)).toEqual(['Epic', '2 hidden'])
    expect(screen.queryByText('Draw the columns')).toBeNull()

    await view.rerender({ issues: [epic, firstChild] })
    expect(screen.getByRole('button', { name: 'Show 1 subtask of Launch the board' })).toBeTruthy()

    await view.rerender({ filtered: true })
    expect(screen.getByText('Draw the columns')).toBeTruthy()
    expect(screen.queryByRole('button', { name: /subtasks of/ })).toBeNull()
  })

  it('offers no arrow in Closed', () => {
    const closed = { status: 'closed', closed_at: '2026-05-03T00:00:00Z' } as const
    renderBoard({
      issues: [
        { ...epic, ...closed },
        { ...firstChild, ...closed },
      ],
      foldedParents: ['u-epic'],
      onToggleParent: vi.fn(),
    })

    expect(screen.queryByRole('button', { name: /subtasks of/ })).toBeNull()
    expect(screen.queryByText(/hidden$/)).toBeNull()
  })

  const inProgress = { ...epic, owner: 'user-b' }
  const attention = { ...epic, metadata: waiting.metadata }

  it.each([
    {
      scenario: 'two folded ancestors under a filter',
      parents: [inProgress, { ...firstChild, owner: 'user-b' }],
      child: grandchild,
      filtered: true,
      unfolded: [[firstChild.uid], [epic.uid]],
    },
    { scenario: 'parent in Needs attention', parents: [attention], unfolded: [] },
    { scenario: 'move refused', parents: [inProgress], refused: true, unfolded: [] },
  ])(
    'unfolds only parents in the destination column: $scenario',
    async ({ parents, child = firstChild, filtered = false, refused = false, unfolded }) => {
      const onToggleParent = vi.fn()
      renderBoard({
        issues: [...parents, child],
        foldedParents: parents.map((parent) => parent.uid),
        filtered,
        onToggleParent,
        onMoveIssue: vi.fn(async () => !refused),
      })

      await fireEvent.keyDown(cardButton(child.title), { key: 'ArrowRight', altKey: true })
      if (refused) {
        await screen.findByText(`Could not finish moving ${child.title}.`)
      } else {
        await screen.findByText(`Moved ${child.title} to In progress.`)
      }
      expect(onToggleParent.mock.calls).toEqual(unfolded)
    },
  )
})

describe('IssueBoard Closed paging', () => {
  const closed = Array.from({ length: 35 }, (_, n) =>
    task({
      id: 100 + n,
      uid: `u-closed-${n}`,
      title: `Closed ${n}`,
      status: 'closed',
      closed_at: `2026-04-01T00:${String(n).padStart(2, '0')}:00Z`,
    }),
  )

  it('shows only the newest Closed cards until asked for more', async () => {
    // Given oldest first, as an older daemon without closed paging sends them.
    renderBoard({ issues: closed })

    const shown = within(column('Closed'))
      .getAllByRole('listitem')
      .map((card) => card.querySelector('.card-title')?.textContent)
    expect(shown).toHaveLength(30)
    expect(shown[0]).toBe('Closed 34')
    expect(shown).not.toContain('Closed 4')
    await fireEvent.click(screen.getByRole('button', { name: 'Show 5 more' }))
    expect(within(column('Closed')).getAllByRole('listitem')).toHaveLength(35)
  })

  it('reports the server total and asks the server for the next page', async () => {
    const onShowMoreDone = vi.fn()
    renderBoard({ issues: closed.slice(0, 30), doneTotal: 75, onShowMoreDone })

    expect(column('Closed').getAttribute('aria-label')).toBe('Closed, 75 cards')
    await fireEvent.click(screen.getByRole('button', { name: 'Show 30 more' }))
    expect(onShowMoreDone).toHaveBeenCalledOnce()
  })

  it('points to Logbook once Closed holds the most closed cards the daemon pages', async () => {
    const page = Array.from({ length: maxDoneLimit }, (_, n) =>
      task({ id: 1000 + n, uid: `u-page-${n}`, title: `Paged ${n}`, status: 'closed' }),
    )
    const onShowMoreDone = vi.fn()
    const onOpenLogbook = vi.fn()
    renderBoard({ issues: page, doneTotal: maxDoneLimit + 250, onShowMoreDone, onOpenLogbook })

    expect(screen.queryByRole('button', { name: /^Show \d+ more$/ })).toBeNull()
    expect(within(column('Closed')).getByText(/Showing the newest 1,000/)).toBeTruthy()
    await fireEvent.click(within(column('Closed')).getByRole('button', { name: 'Open Logbook' }))
    expect(onOpenLogbook).toHaveBeenCalledOnce()
    expect(onShowMoreDone).not.toHaveBeenCalled()
  }, 20_000)
})

describe('IssueBoard open column paging', () => {
  const open = Array.from({ length: 120 }, (_, n) =>
    task({ id: 2000 + n, uid: `u-open-${n}`, short_id: `o${n}`, title: `Open ${n}` }),
  )

  it('renders a page of cards per column and shows more on request', async () => {
    const parent = { uid: triage.uid, short_id: triage.short_id }
    renderBoard({
      issues: [triage, { ...open[0]!, parent }, ...open.slice(1)],
      foldedParents: [triage.uid],
      onToggleParent: vi.fn(),
    })

    expect(within(column('Open')).getAllByRole('listitem')).toHaveLength(50)
    await fireEvent.click(within(column('Open')).getByRole('button', { name: 'Show 50 more' }))
    expect(within(column('Open')).getAllByRole('listitem')).toHaveLength(100)
    await fireEvent.click(within(column('Open')).getByRole('button', { name: 'Show 20 more' }))
    expect(within(column('Open')).getAllByRole('listitem')).toHaveLength(120)
    expect(within(column('Open')).queryByRole('button', { name: /^Show \d+ more$/ })).toBeNull()
  })

  it('keeps a card moved past the page of a full column in view and focused', async () => {
    const busy = Array.from({ length: 60 }, (_, n) =>
      task({
        id: 3000 + n,
        uid: `u-busy-${n}`,
        short_id: `b${n}`,
        title: `Busy ${n}`,
        owner: 'user-b',
        priority: 1,
      }),
    )
    const low = task({ id: 3100, uid: 'u-low', short_id: 'low1', title: 'Low task', priority: 4 })
    const view = render(IssueBoard, { props: baseProps({ issues: [...busy, low] }) })
    const onMoveIssue = vi.fn(async (): Promise<boolean> => {
      await view.rerender({ issues: [...busy, { ...low, owner: 'user-a', revision: 2 }] })
      return true
    })
    await view.rerender({ onMoveIssue })

    await fireEvent.keyDown(cardButton('Low task'), { key: 'ArrowRight', altKey: true })

    await waitFor(() => expect(onMoveIssue).toHaveBeenCalledOnce())
    const inProgress = column('In progress')
    await waitFor(() => expect(document.activeElement).toBe(cardButton('Low task')))
    expect(inProgress.contains(cardButton('Low task'))).toBe(true)
    expect(within(inProgress).getAllByRole('listitem')).toHaveLength(51)
    expect(within(inProgress).getByRole('button', { name: 'Show 10 more' })).toBeTruthy()
  })
})

describe('IssueBoard density, collapsing, and comments', () => {
  it("describes each card's ID, and its project on boards that span projects", () => {
    renderBoard({ compact: true, showProject: true })

    expect(
      screen.getByRole('button', {
        name: 'Triage inbox',
        description: /example-project#abc1.*project example-project/,
      }),
    ).toBeTruthy()
  })

  it.each([false, true])('describes why a card needs attention (compact: %s)', (compact) => {
    renderBoard({ compact })

    expect(
      within(column('Needs attention')).getByRole('button', {
        name: 'Choose a schema',
        description: /Needs a human: Pick one of two designs/,
      }),
    ).toBeTruthy()
  })

  it.each([false, true])("describes a card's priority (compact: %s)", (compact) => {
    renderBoard({ compact })

    expect(
      screen.getByRole('button', { name: 'Write the parser', description: /priority P1/ }),
    ).toBeTruthy()
  })

  it("shows a compact card's attention reasons as a tooltip on the card", () => {
    renderBoard({ compact: true })

    // Compact cards show only the badge; hovering anywhere on the card shows why.
    expect(cardButton('Choose a schema').getAttribute('title')).toBe(
      'Needs a human: Pick one of two designs',
    )
    expect(cardButton('Write the parser').hasAttribute('title')).toBe(false)
  })

  it('leaves the tooltip off comfortable cards, which show the reasons', () => {
    renderBoard()

    expect(cardButton('Choose a schema').hasAttribute('title')).toBe(false)
  })

  it('shows the year on starts and deadlines outside the current year', async () => {
    const issues = [{ ...triage, scheduled_on_date: '2027-02-01', deadline_on_date: '2026-08-31' }]
    const view = render(IssueBoard, { props: baseProps({ issues, today: '2026-12-31' }) })
    expect(screen.getByText("Starts Feb 1 '27")).toBeTruthy()
    expect(screen.getByText('Aug 31')).toBeTruthy()

    await view.rerender({ today: '2027-01-01' })

    expect(screen.getByText('Starts Feb 1')).toBeTruthy()
    expect(screen.getByText("Aug 31 '26")).toBeTruthy()
  })

  it("follows the shell's date, so a board left open past midnight updates its markers", async () => {
    const scheduled = { ...triage, scheduled_on_date: '2026-06-10' }
    const view = render(IssueBoard, {
      props: baseProps({ issues: [scheduled], today: '2026-06-09' }),
    })
    expect(within(column('Open')).getByText(/^Starts/)).toBeTruthy()

    // The next day arrives while the board stays open.
    await view.rerender({ today: '2026-06-10' })

    expect(within(column('Open')).queryByText(/^Starts/)).toBeNull()
  })

  it('keeps ID, priority, and title on one line in compact mode', () => {
    renderBoard({ compact: true })

    const card = within(column('In progress')).getByRole('listitem')
    expect(within(card).getByText('doi1')).toBeTruthy()
    expect(within(card).getByText('P1')).toBeTruthy()
    expect(within(card).queryByText('user-b')).toBeNull()
  })

  it('offers collapse only where it saves space', () => {
    renderBoard({ issues: [], onToggleColumn: vi.fn() })

    // With every column empty, narrowing three of them would hide nothing.
    expect(
      screen.getAllByRole('button', { name: /^Collapse/ }).map((button) => button.textContent),
    ).toHaveLength(1)
    expect(screen.getByRole('button', { name: 'Collapse Closed' })).toBeTruthy()
  })

  it('offers to collapse Closed and empty columns, and a collapsed column still takes drops', async () => {
    const props = renderBoard({
      issues: [triage, shipped],
      collapsedColumns: ['done'],
      onToggleColumn: vi.fn(),
    })

    expect(
      within(column('In progress')).getByRole('button', { name: 'Collapse In progress' }),
    ).toBeTruthy()
    expect(within(column('Open')).queryByRole('button', { name: /^Collapse/ })).toBeNull()
    expect(within(column('Closed')).queryAllByRole('listitem')).toHaveLength(0)
    await fireEvent.click(within(column('Closed')).getByRole('button', { name: 'Expand Closed' }))
    expect(props.onToggleColumn).toHaveBeenCalledWith('done')

    await dragTo('Triage inbox', 'Closed', 'u-triage')
    expect(screen.getByRole('dialog', { name: 'Complete task' })).toBeTruthy()
  })

  it('shows a comment count only on cards that have comments', () => {
    renderBoard({ issues: [{ ...triage, comment_count: 3 }, doing] })

    expect(
      cardButton('Triage inbox').closest('li')!.querySelector('.comment-pill')?.textContent,
    ).toContain('3')
    expect(
      screen.getByRole('button', { name: 'Triage inbox', description: /3 comments/ }),
    ).toBeTruthy()
    expect(cardButton('Write the parser').closest('li')!.querySelector('.comment-pill')).toBeNull()
  })
})

describe('IssueBoard remote changes', () => {
  const cardOf = (title: string) => cardButton(title).closest('li')!

  it('flashes a card someone else moved or added, but not on first load', async () => {
    const view = render(IssueBoard, { props: baseProps({ scopeKey: 'project-example' }) })
    expect(cardOf('Triage inbox').classList).not.toContain('remote-change')

    const added = task({ id: 50, uid: 'u-added', title: 'Added by an agent' })
    await view.rerender({
      issues: [{ ...triage, owner: 'agent-a' }, doing, waiting, shipped, added],
    })

    expect(within(column('In progress')).getByRole('button', { name: 'Triage inbox' })).toBeTruthy()
    expect(cardOf('Triage inbox').classList).toContain('remote-change')
    expect(cardOf('Added by an agent').classList).toContain('remote-change')
    expect(cardOf('Write the parser').classList).not.toContain('remote-change')
  })

  it('flashes nothing when the highlight is off or the board switches scope', async () => {
    const view = render(IssueBoard, {
      props: baseProps({ scopeKey: 'project-example', highlightRemoteChanges: false }),
    })
    await view.rerender({ issues: [{ ...triage, owner: 'agent-a' }, doing, waiting, shipped] })
    expect(cardOf('Triage inbox').classList).not.toContain('remote-change')

    await view.rerender({
      highlightRemoteChanges: true,
      scopeKey: 'project-other',
      issues: [task({ id: 60, uid: 'u-other', title: 'Other project card' })],
    })
    expect(cardOf('Other project card').classList).not.toContain('remote-change')
  })

  it('does not flash a card the viewer moved', async () => {
    renderMoving({ ...triage, owner: 'kata-web' }, { scopeKey: 'project-example' })

    await fireEvent.keyDown(cardButton('Triage inbox'), { key: 'ArrowRight', altKey: true })

    await waitFor(() => expect(cardOf('Triage inbox').classList).toContain('just-moved'))
    expect(cardOf('Triage inbox').classList).not.toContain('remote-change')
  })
})

describe('IssueBoard add card', () => {
  it('adds a card from the Open column and stays open for the next one', async () => {
    const onAddCard = vi.fn(async () => true)
    renderBoard({ onAddCard })

    expect(within(column('In progress')).queryByRole('button', { name: /^Add card/ })).toBeNull()
    await fireEvent.click(within(column('Open')).getByRole('button', { name: 'Add card to Open' }))
    const input = within(column('Open')).getByRole('textbox', { name: 'New card in Open' })
    expect(document.activeElement).toBe(input)
    await fireEvent.input(input, { target: { value: '  Write release notes  ' } })
    await fireEvent.keyDown(input, { key: 'Escape', isComposing: true })
    expect(input.isConnected).toBe(true)
    await fireEvent.keyDown(input, { key: 'Enter', keyCode: 229 })
    expect(onAddCard).not.toHaveBeenCalled()
    await fireEvent.keyDown(input, { key: 'Enter' })

    expect(onAddCard).toHaveBeenCalledWith('Write release notes')
    await waitFor(() => expect((input as HTMLTextAreaElement).value).toBe(''))
  })

  it('keeps the draft when adding fails, and Escape closes the form', async () => {
    const onAddCard = vi.fn(async () => false)
    renderBoard({ onAddCard })

    await fireEvent.click(within(column('Open')).getByRole('button', { name: 'Add card to Open' }))
    const input = within(column('Open')).getByRole('textbox', { name: 'New card in Open' })
    await fireEvent.input(input, { target: { value: 'Keep me' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(onAddCard).toHaveBeenCalledOnce())
    expect((input as HTMLTextAreaElement).value).toBe('Keep me')

    await fireEvent.keyDown(input, { key: 'Escape' })
    expect(within(column('Open')).queryByRole('textbox')).toBeNull()
  })
})

describe('IssueBoard drafts', () => {
  const forms = {
    'Add card': {
      field: 'New card in Open',
      open: () => fireEvent.click(screen.getByRole('button', { name: 'Add card to Open' })),
      submit: 'Add',
    },
    Ask: {
      field: 'Message',
      open: async () => {
        await fireEvent.click(screen.getByRole('button', { name: 'Actions for Write the parser' }))
        await fireEvent.click(screen.getByRole('menuitem', { name: 'Ask user-b…' }))
      },
      submit: 'Send request',
    },
  }

  describe.each(Object.entries(forms))('%s', (_name, { field, open, submit }) => {
    const input = () => screen.queryByRole<HTMLTextAreaElement>('textbox', { name: field })
    const press = (name: string) => fireEvent.click(screen.getByRole('button', { name }))
    function board(overrides: Partial<Props> = {}) {
      return render(IssueBoard, {
        props: baseProps({
          drafts: new TaskDrafts(),
          cardDraftUID: 'project-1',
          onAddCard: vi.fn(async () => true),
          onAskIssue: vi.fn(async () => true),
          ...overrides,
        }),
      })
    }

    it.each(['Escape', 'Cancel'])('keeps its text after %s and a reload', async (how) => {
      const close = () =>
        how === 'Cancel' ? press('Cancel') : fireEvent.keyDown(input()!, { key: 'Escape' })
      const first = board()
      await open()
      await fireEvent.input(input()!, { target: { value: 'Typed text' } })
      await close()
      expect(input()).toBeNull()
      await open()
      expect(input()?.value).toBe('Typed text')
      await close()
      first.unmount()
      board()
      expect(input()).toBeNull()
      await open()
      expect(input()?.value).toBe('Typed text')
    })

    it('closes when the app fences drafts, and sends nothing until reopened', async () => {
      const onAddCard = vi.fn(async () => true)
      const onAskIssue = vi.fn(async () => true)
      const view = board({ onAddCard, onAskIssue })
      await open()
      await fireEvent.input(input()!, { target: { value: 'Typed text' } })
      await view.rerender({ draftFenceGeneration: 1 })
      expect(input()).toBeNull()
      expect(onAddCard).not.toHaveBeenCalled()
      expect(onAskIssue).not.toHaveBeenCalled()
      await open()
      expect(input()?.value).toBe('Typed text')
    })

    it('forgets its text on Discard', async () => {
      board()
      await open()
      expect(screen.queryByRole('button', { name: 'Discard' })).toBeNull()
      await fireEvent.input(input()!, { target: { value: 'Typed text' } })
      await press('Discard')
      expect(input()).toBeNull()
      await open()
      expect(input()?.value).toBe('')
    })

    it('stays open on Escape while saving, then forgets the saved text', async () => {
      const save = Promise.withResolvers<boolean>()
      const first = board({ onAddCard: () => save.promise, onAskIssue: () => save.promise })
      await open()
      await fireEvent.input(input()!, { target: { value: 'Typed text' } })
      await press(submit)
      expect(screen.getByRole('button', { name: 'Cancel' })).toHaveProperty('disabled', true)
      await fireEvent.keyDown(input()!, { key: 'Escape' })
      expect(input()?.value).toBe('Typed text')
      save.resolve(true)
      await waitFor(() => expect(input()?.value ?? '').toBe(''))
      first.unmount()
      board()
      await open()
      expect(input()?.value).toBe('')
    })
  })

  it('keeps a card title with the project it was typed for', async () => {
    const save = Promise.withResolvers<boolean>()
    const props = baseProps({
      drafts: new TaskDrafts(),
      cardDraftUID: 'project-1',
      onAddCard: () => save.promise,
    })
    const view = render(IssueBoard, { props })
    const input = () =>
      screen.queryByRole<HTMLTextAreaElement>('textbox', { name: 'New card in Open' })
    await forms['Add card'].open()
    await fireEvent.input(input()!, { target: { value: 'For project one' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    await view.rerender({ cardDraftUID: 'project-2' })
    expect(input()).toBeNull()
    save.resolve(false)
    await waitFor(() => expect(screen.getByText('Could not add For project one.')).toBeTruthy())
    await forms['Add card'].open()
    expect(input()?.value).toBe('')
    await view.rerender({ cardDraftUID: 'project-1' })
    await forms['Add card'].open()
    expect(input()?.value).toBe('For project one')
  })
})
