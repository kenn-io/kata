import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { KataTaskDetail } from '../lib/kata/types'

import IssueProperties from './IssueProperties.svelte'

function makeIssue(overrides: Partial<KataTaskDetail['issue']> = {}): KataTaskDetail {
  return {
    issue: {
      id: 1,
      uid: 'issue-1',
      project_id: 1,
      project_uid: 'project-1',
      project_name: 'Inbox',
      short_id: 'I-1',
      qualified_id: 'INBOX-1',
      title: 'Ship the thing',
      body: 'Body',
      status: 'open',
      metadata: {},
      revision: 1,
      author: 'user-a',
      created_at: '2026-06-01T12:00:00Z',
      updated_at: '2026-06-01T12:00:00Z',
      ...overrides,
    },
    comments: [],
    labels: [
      { issue_id: 1, label: 'review', author: 'user-a', created_at: '2026-06-01T12:00:00Z' },
    ],
    links: [],
  }
}

const ownerOptions = [
  { name: 'user-a', label: 'user-a' },
  { name: 'agent:planner', label: 'agent:planner' },
]

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

function renderProperties(
  props: Partial<{
    issue: KataTaskDetail
    ownerOptions: typeof ownerOptions
    actionsDisabled: boolean
    draftResetGeneration: number
    draftFenceGeneration: number
    onPatchMetadata: (uid: string, patch: Record<string, unknown>) => boolean | Promise<boolean>
    onAssignOwner: (uid: string, owner: string) => boolean | Promise<boolean>
    onClaimAssignment: (uid: string, ttlSeconds: number) => boolean | Promise<boolean>
    onUnassignOwner: (uid: string) => boolean | Promise<boolean>
    onSetPriority: (uid: string, priority: number | null) => boolean | Promise<boolean>
    onAddLabel: (uid: string, label: string) => boolean | Promise<boolean>
    onRemoveLabel: (uid: string, label: string) => void | Promise<void>
  }> = {},
) {
  return render(IssueProperties, {
    props: {
      issue: makeIssue({
        owner: 'user-a',
        metadata: { scheduled_on: '2026-06-01', deadline_on: '2026-06-05' },
      }),
      ownerOptions,
      onPatchMetadata: vi.fn(async () => true),
      onAssignOwner: vi.fn(async () => true),
      onClaimAssignment: vi.fn(async () => true),
      onUnassignOwner: vi.fn(async () => true),
      onSetPriority: vi.fn(async () => true),
      onAddLabel: vi.fn(async () => true),
      onRemoveLabel: vi.fn(),
      ...props,
    },
  })
}

describe('IssueProperties', () => {
  afterEach(() => {
    cleanup()
    vi.useRealTimers()
  })

  it('links the PR on a closed issue even when actions are disabled', () => {
    const url = 'https://github.com/example/project/pull/123'
    renderProperties({
      issue: makeIssue({ status: 'closed', metadata: { 'work.pr_url': url } }),
      actionsDisabled: true,
    })
    const link = screen.getByRole('link', { name: 'github.com/example/project/pull/123' })
    expect(link.getAttribute('href')).toBe(url)
    expect(link.getAttribute('title')).toBe(url)
    expect(link.getAttribute('target')).toBe('_blank')
    expect(link.getAttribute('rel')).toBe('noopener noreferrer')
  })

  it('shows the status and offers missing properties on a closed task', () => {
    const issue = makeIssue({ status: 'closed' })
    issue.labels = []
    renderProperties({ issue })
    expect(screen.getByText('Status')).toBeTruthy()
    expect(screen.getByText('Closed')).toBeTruthy()
    for (const name of ['Priority', 'Scheduled', 'Due', 'Labels']) {
      expect(screen.getByRole('button', { name })).toBeTruthy()
    }
  })

  it('shows the projected day for a zoned schedule in the property pill', () => {
    renderProperties({
      issue: makeIssue({
        scheduled_on_date: '2026-12-09',
        metadata: { scheduled_on: '2026-12-10T09:00[Europe/Paris]' },
      }),
    })
    expect(screen.getByRole('button', { name: /^Edit scheduled:/ }).textContent).toContain('Dec 9')
  })

  it.each([
    ['deadline_on', 'Edit due date', '2025-01-15T17:00', 'Jan 15, 2025, 17:00'],
    ['deadline_on', 'Edit due date', '2025-01-15T17:00:30', 'Jan 15, 2025, 17:00:30'],
    [
      'scheduled_on',
      'Edit scheduled',
      '2025-01-15T17:00[Europe/Paris]',
      'Jan 15, 2025, 17:00 Europe/Paris',
    ],
    ['scheduled_on', 'Edit scheduled', '2025-01-15T17:00', 'Jan 15, 2025, 17:00'],
    ['deadline_on', 'Edit due date', '2025-01-15T17:00:00Z', 'Jan 15, 2025, 17:00 UTC'],
    ['deadline_on', 'Edit due date', '2025-01-15T17:00:00,5', 'Jan 15, 2025, 17:00:00,5'],
  ])('shows the saved time of %s, %s %s', (key, edit, raw, label) => {
    renderProperties({
      issue: makeIssue({ [`${key}_date`]: '2025-01-15', metadata: { [key]: raw } }),
    })
    expect(screen.getByRole('button', { name: `${edit}: ${label}` }).textContent?.trim()).toBe(
      label,
    )
  })

  it("names the task's zone for a time saved without one", () => {
    renderProperties({
      issue: makeIssue({
        deadline_on_date: '2025-01-16',
        metadata: { deadline_on: '2025-01-15T23:00', timezone: 'America/Chicago' },
      }),
    })
    expect(screen.getByRole('button', { name: /^Edit due date:/ }).textContent?.trim()).toBe(
      'Jan 16, 2025 (Jan 15, 2025, 23:00 America/Chicago)',
    )
  })

  it.each([
    ['2025-01-15T00:30:00Z', 'Jan 14, 2025 (Jan 15, 2025, 00:30 UTC)'],
    ['2025-01-15T09:00[Asia/Tokyo]', 'Jan 14, 2025 (Jan 15, 2025, 09:00 Asia/Tokyo)'],
  ])('names both days when %s falls on another day here', (raw, label) => {
    renderProperties({
      issue: makeIssue({ deadline_on_date: '2025-01-14', metadata: { deadline_on: raw } }),
    })
    expect(screen.getByRole('button', { name: /^Edit due date:/ }).textContent?.trim()).toBe(label)
  })

  it.each([
    ['deadline_on', 'Edit due date', '2027-01-15T17:00', '2027-01-15', '2027-01-22T17:00'],
    ['scheduled_on', 'Edit scheduled', '2027-01-15T17:00', '2027-01-15', '2027-01-22T17:00'],
    ['deadline_on', 'Edit due date', '2027-01-15T17:00:30', '2027-01-15', '2027-01-22T17:00:30'],
    [
      'scheduled_on',
      'Edit scheduled',
      '2027-01-15[Asia/Tokyo]',
      '2027-01-15',
      '2027-01-22[Asia/Tokyo]',
    ],
    // Picking January 22 in the viewer’s zone moves the saved day to January 23.
    [
      'deadline_on',
      'Edit due date',
      '2027-01-15T09:00[Asia/Tokyo]',
      '2027-01-14',
      '2027-01-23T09:00[Asia/Tokyo]',
    ],
    ['deadline_on', 'Edit due date', '2027-01-15T00:30:00Z', '2027-01-14', '2027-01-23T00:30:00Z'],
    [
      'scheduled_on',
      'Edit scheduled',
      '2027-01-15T00:30:00.5Z',
      '2027-01-14',
      '2027-01-23T00:30:00.5Z',
    ],
    ['deadline_on', 'Edit due date', '2027-01-15T9:00', '2027-01-15', '2027-01-22T9:00'],
  ])('keeps the time of %s, %s %s, on a new day', async (key, edit, raw, shown, saved) => {
    const onPatchMetadata = vi.fn(async () => true)
    renderProperties({
      issue: makeIssue({ [`${key}_date`]: shown, metadata: { [key]: raw } }),
      onPatchMetadata,
    })
    await fireEvent.click(screen.getByRole('button', { name: new RegExp(`^${edit}:`) }))
    await fireEvent.click(screen.getByRole('gridcell', { name: /January 22, 2027/ }))
    expect(onPatchMetadata).toHaveBeenCalledWith('issue-1', { [key]: saved })
  })

  // The server sends no day for a value whose time or zone it can't read.
  it.each([
    ['deadline_on', 'Edit due date', '2027-01-15 17:00', 22],
    ['deadline_on', 'Edit due date', '2027-01-15Tbad', 22],
    ['deadline_on', 'Edit due date', '2027-01-15T99:00', 22],
    ['scheduled_on', 'Edit scheduled', '2027-01-15[Bad/Zone]', 22],
    ['scheduled_on', 'Edit scheduled', '2027-01-15Tbad', 15],
  ])('replaces the unreadable %s, %s %s, with January %i', async (key, edit, raw, day) => {
    const onPatchMetadata = vi.fn(async () => true)
    renderProperties({ issue: makeIssue({ metadata: { [key]: raw } }), onPatchMetadata })
    await fireEvent.click(screen.getByRole('button', { name: new RegExp(`^${edit}:`) }))
    await fireEvent.click(
      screen.getByRole('gridcell', { name: new RegExp(`January ${day}, 2027`) }),
    )
    expect(onPatchMetadata).toHaveBeenCalledWith('issue-1', { [key]: `2027-01-${day}` })
  })

  it('opens a timed schedule on the day the lists show and leaves a repick unchanged', async () => {
    const onPatchMetadata = vi.fn(async () => true)
    renderProperties({
      issue: makeIssue({
        scheduled_on_date: '2026-08-31',
        metadata: { scheduled_on: '2026-09-01T09:00' },
      }),
      onPatchMetadata,
    })
    await fireEvent.click(screen.getByRole('button', { name: /^Edit scheduled:/ }))
    expect(screen.getByRole('button', { name: /^Scheduled:/ }).textContent).toContain('Aug 31')
    await fireEvent.click(screen.getByRole('gridcell', { name: /August 31, 2026/ }))
    expect(onPatchMetadata).not.toHaveBeenCalled()
  })

  it('adds and removes labels', async () => {
    const onAddLabel = vi.fn(async () => true)
    const onRemoveLabel = vi.fn()

    const view = render(IssueProperties, {
      props: {
        issue: makeIssue({ metadata: { deadline_on: '2026-06-05' } }),
        ownerOptions: [],
        onPatchMetadata: vi.fn(async () => true),
        onAssignOwner: vi.fn(async () => true),
        onUnassignOwner: vi.fn(async () => true),
        onSetPriority: vi.fn(async () => true),
        onAddLabel,
        onRemoveLabel,
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Add label' }))
    const label = screen.getByLabelText('New label')
    await fireEvent.input(label, {
      target: { value: 'blocked' },
    })
    await fireEvent.keyDown(label, { key: 'Escape', isComposing: true })
    expect(label.isConnected).toBe(true)
    await fireEvent.keyDown(label, { key: 'Enter', keyCode: 229 })
    expect(onAddLabel).not.toHaveBeenCalled()
    await fireEvent.keyDown(label, { key: 'Enter' })

    expect(onAddLabel).toHaveBeenCalledWith('issue-1', 'blocked')
    await view.rerender({ draftResetGeneration: 1 })

    await fireEvent.click(screen.getByRole('button', { name: 'Remove label review' }))

    expect(onRemoveLabel).toHaveBeenCalledWith('issue-1', 'review')
  })

  it('keeps a typed label after Escape without adding it', async () => {
    const onAddLabel = vi.fn(async () => true)
    renderProperties({ onAddLabel })
    await fireEvent.click(screen.getByRole('button', { name: 'Add label' }))
    const label = screen.getByLabelText('New label')
    await fireEvent.input(label, { target: { value: 'blocked' } })
    await fireEvent.keyDown(label, { key: 'Escape' })
    // Browsers can blur a focused field as it leaves the page.
    await fireEvent.blur(label)
    expect(screen.queryByLabelText('New label')).toBeNull()
    expect(onAddLabel).not.toHaveBeenCalled()

    await fireEvent.click(screen.getByRole('button', { name: 'Add label' }))
    expect(screen.getByLabelText<HTMLInputElement>('New label').value).toBe('blocked')
  })

  it('adds a natural label as a lowercase hyphenated label', async () => {
    const onAddLabel = vi.fn(async () => true)
    renderProperties({ onAddLabel })

    await fireEvent.click(screen.getByRole('button', { name: 'Add label' }))
    await fireEvent.input(screen.getByLabelText('New label'), {
      target: { value: 'Needs  Review' },
    })
    await fireEvent.keyDown(screen.getByLabelText('New label'), { key: 'Enter' })

    expect(onAddLabel).toHaveBeenCalledWith('issue-1', 'needs-review')
  })

  it.each([
    ['P1', 2, 'Priority control'],
    ['Priority: High', undefined, 'Add menu'],
  ])('points a %s label to where priority is set', async (value, priority, place) => {
    const onAddLabel = vi.fn(async () => true)
    renderProperties({ issue: makeIssue({ priority }), onAddLabel })

    await fireEvent.click(screen.getByRole('button', { name: 'Add label' }))
    await fireEvent.input(screen.getByLabelText('New label'), { target: { value } })
    await fireEvent.keyDown(screen.getByLabelText('New label'), { key: 'Enter' })

    expect(onAddLabel).not.toHaveBeenCalled()
    expect(screen.getByRole('status').textContent).toContain(place)
    expect(screen.getByLabelText<HTMLInputElement>('New label').value).toBe(value)
  })

  it('clears the priority label notice when typing or once priority is set', async () => {
    const onSetPriority = vi.fn(async () => true)
    renderProperties({ issue: makeIssue({ priority: 2 }), onSetPriority })

    await fireEvent.click(screen.getByRole('button', { name: 'Add label' }))
    await fireEvent.input(screen.getByLabelText('New label'), { target: { value: 'P1' } })
    await fireEvent.keyDown(screen.getByLabelText('New label'), { key: 'Enter' })
    expect(screen.getByRole('status')).toBeTruthy()

    await fireEvent.input(screen.getByLabelText('New label'), { target: { value: 'urgent' } })
    expect(screen.queryByRole('status')).toBeNull()

    await fireEvent.input(screen.getByLabelText('New label'), { target: { value: 'P1' } })
    await fireEvent.keyDown(screen.getByLabelText('New label'), { key: 'Enter' })
    expect(screen.getByRole('status')).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: 'Priority: P2' }))
    await fireEvent.click(await screen.findByRole('menuitemradio', { name: 'P1' }))

    await waitFor(() => expect(screen.queryByRole('status')).toBeNull())
    expect(screen.queryByLabelText('New label')).toBeNull()
  })

  it('keeps the label draft visible when label creation fails', async () => {
    renderProperties({
      onAddLabel: vi.fn(async () => false),
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Add label' }))
    await fireEvent.input(screen.getByLabelText('New label'), { target: { value: 'urgent' } })
    await fireEvent.keyDown(screen.getByLabelText('New label'), { key: 'Enter' })

    expect(screen.getByLabelText<HTMLInputElement>('New label').value).toBe('urgent')
  })

  it('resets a label draft after authentication authority changes', async () => {
    const view = renderProperties({ draftFenceGeneration: 0 })
    await fireEvent.click(screen.getByRole('button', { name: 'Add label' }))
    await fireEvent.input(screen.getByLabelText('New label'), {
      target: { value: 'old-authority-label' },
    })

    await view.rerender({ draftFenceGeneration: 1 })

    expect(screen.queryByLabelText('New label')).toBeNull()
  })

  it.each([
    ['deadline UTC instant', 'deadline_on', 'Edit due date', 'Due', '2026-09-01T00:30:00Z'],
    ['deadline local time', 'deadline_on', 'Edit due date', 'Due', '2026-09-01T09:00'],
    [
      'zoned schedule',
      'scheduled_on',
      'Edit scheduled',
      'Scheduled',
      '2026-09-01T09:00[Asia/Tokyo]',
    ],
  ])(
    'uses the projected date for a timed %s without replacing it',
    async (_, key, edit, picker, raw) => {
      const onPatchMetadata = vi.fn(async () => true)
      renderProperties({
        issue: makeIssue({
          [`${key}_date`]: '2026-08-31',
          metadata: { [key]: raw },
        }),
        onPatchMetadata,
      })

      await fireEvent.click(screen.getByRole('button', { name: new RegExp(`^${edit}:`) }))
      expect(screen.getByRole('button', { name: new RegExp(`^${picker}: Aug 31`) })).toBeTruthy()
      await fireEvent.click(screen.getByRole('gridcell', { name: /August 31, 2026/ }))
      expect(onPatchMetadata).not.toHaveBeenCalled()
    },
  )

  it.each([
    ['scheduled', 'scheduled_on', 'Edit scheduled'],
    ['deadline', 'deadline_on', 'Edit due date'],
  ])('keeps the zone when changing the day of a timed %s', async (_, key, edit) => {
    const onPatchMetadata = vi.fn(async () => true)
    renderProperties({
      issue: makeIssue({
        [`${key}_date`]: '2026-06-01',
        metadata: { [key]: '2026-06-01T09:00[Europe/Paris]' },
      }),
      onPatchMetadata,
    })
    await fireEvent.click(screen.getByRole('button', { name: new RegExp(`^${edit}:`) }))
    await fireEvent.click(screen.getByRole('gridcell', { name: /June 10, 2026/ }))
    expect(onPatchMetadata).toHaveBeenCalledWith('issue-1', {
      [key]: '2026-06-10T09:00[Europe/Paris]',
    })
  })

  it('patches scheduled and due dates and closes editors on accepted replacement', async () => {
    const onPatchMetadata = vi.fn(async () => true)
    const view = renderProperties({ onPatchMetadata, draftResetGeneration: 0 })

    await fireEvent.click(screen.getByRole('button', { name: /^Edit scheduled:/ }))
    await fireEvent.click(screen.getByRole('gridcell', { name: /June 10, 2026/ }))

    expect(onPatchMetadata).toHaveBeenCalledWith('issue-1', { scheduled_on: '2026-06-10' })
    expect(screen.getByRole('button', { name: /^Scheduled: Jun 10/ })).toBeTruthy()
    await view.rerender({
      draftResetGeneration: 1,
      issue: makeIssue({
        owner: 'user-a',
        metadata: { scheduled_on: '2026-06-10', deadline_on: '2026-06-05' },
      }),
    })
    expect(screen.queryByRole('button', { name: /^Scheduled:/ })).toBeNull()

    await fireEvent.click(screen.getByRole('button', { name: /^Edit due date:/ }))
    await fireEvent.click(screen.getByRole('gridcell', { name: /June 8, 2026/ }))

    expect(onPatchMetadata).toHaveBeenCalledWith('issue-1', { deadline_on: '2026-06-08' })
    expect(screen.getByRole('button', { name: /^Due: Jun 8/ })).toBeTruthy()
    await view.rerender({
      draftResetGeneration: 2,
      issue: makeIssue({
        owner: 'user-a',
        metadata: { scheduled_on: '2026-06-10', deadline_on: '2026-06-08' },
      }),
    })
    expect(screen.queryByRole('button', { name: /^Due:/ })).toBeNull()

    await fireEvent.click(screen.getByRole('button', { name: 'Priority' }))
    await fireEvent.click(await screen.findByRole('menuitemradio', { name: 'P1' }))
    expect(screen.getByRole('button', { name: 'Priority: P1' })).toBeTruthy()

    await view.rerender({
      draftResetGeneration: 3,
      issue: makeIssue({ owner: 'user-a', priority: 3 }),
    })
    expect(screen.getByRole('button', { name: 'Priority: P3' })).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: 'Add label' }))
    await fireEvent.input(screen.getByLabelText('New label'), { target: { value: 'urgent' } })
    await fireEvent.keyDown(screen.getByLabelText('New label'), { key: 'Enter' })
    expect(screen.getByLabelText<HTMLInputElement>('New label').value).toBe('urgent')

    await view.rerender({ draftResetGeneration: 4 })
    expect(screen.queryByLabelText('New label')).toBeNull()
  })

  it('clears date properties and closes date editors on Escape', async () => {
    vi.useFakeTimers({ toFake: ['Date'], now: new Date(2026, 4, 31, 12) })
    const onPatchMetadata = vi.fn(async () => true)
    renderProperties({ onPatchMetadata })

    await fireEvent.click(screen.getByRole('button', { name: /^Edit scheduled:/ }))
    const scheduled = screen.getByRole('button', { name: /^Scheduled: Jun 1/ })
    await fireEvent.keyDown(scheduled, { key: 'Escape' })

    await waitFor(() => {
      expect(screen.queryByRole('button', { name: /^Scheduled:/ })).toBeNull()
      expect(
        within(screen.getByRole('button', { name: /^Edit scheduled:/ })).getByText('Jun 1'),
      ).toBeTruthy()
    })

    await fireEvent.click(screen.getByRole('button', { name: /^Edit scheduled:/ }))
    await fireEvent.click(screen.getByRole('button', { name: 'Clear scheduled' }))

    expect(onPatchMetadata).toHaveBeenCalledWith('issue-1', { scheduled_on: null })

    await fireEvent.click(screen.getByRole('button', { name: /^Edit due date:/ }))
    expect(screen.getByRole('button', { name: /^Due: Jun 5/ })).toBeTruthy()
    await fireEvent.keyDown(screen.getByRole('button', { name: 'Clear due date' }), {
      key: 'Escape',
    })

    await waitFor(() => {
      expect(screen.queryByRole('button', { name: /^Due:/ })).toBeNull()
      expect(
        within(screen.getByRole('button', { name: /^Edit due date:/ })).getByText('Jun 5'),
      ).toBeTruthy()
    })

    await fireEvent.click(screen.getByRole('button', { name: /^Edit due date:/ }))
    await fireEvent.click(screen.getByRole('button', { name: 'Clear due date' }))

    expect(onPatchMetadata).toHaveBeenCalledWith('issue-1', { deadline_on: null })
  })

  async function pressOutside(
    picker: string | RegExp,
    target: Element = document.body,
  ): Promise<void> {
    for (const press of [fireEvent.pointerDown, fireEvent.mouseDown]) {
      await press(target)
      expect(screen.getByRole('button', { name: picker })).toBeTruthy()
      expect(screen.getByRole('dialog')).toBeTruthy()
    }
  }

  it('keeps focus on an outside input when Escape dismisses Due', async () => {
    const { container } = renderProperties({ issue: makeIssue() })
    const input = container.appendChild(document.createElement('input'))
    await fireEvent.click(screen.getByRole('button', { name: 'Due' }))
    input.focus()
    await fireEvent.keyDown(input, { key: 'Escape' })

    expect(screen.getByRole('button', { name: 'Due' })).toBeTruthy()
    expect(document.activeElement).toBe(input)
  })

  it.each(['Scheduled', 'Due'])(
    'removes an added %s row on an outside click without a date',
    async (name) => {
      const onPatchMetadata = vi.fn(async () => true)
      renderProperties({ issue: makeIssue(), onPatchMetadata })

      await fireEvent.click(screen.getByRole('button', { name }))
      await pressOutside(`${name}: Pick date`)
      await fireEvent.click(document.body)

      expect(screen.queryByRole('button', { name: `${name}: Pick date` })).toBeNull()
      expect(screen.getByRole('button', { name })).toBeTruthy()
      expect(onPatchMetadata).not.toHaveBeenCalled()
    },
  )

  it.each([
    ['Edit scheduled', /^Scheduled: Jun 1/],
    ['Edit due date', /^Due: Jun 5/],
  ])('returns to %s on an outside click with a saved date', async (edit, picker) => {
    renderProperties()

    await fireEvent.click(screen.getByRole('button', { name: new RegExp(`^${edit}:`) }))
    await pressOutside(picker)
    await fireEvent.click(document.body)

    expect(screen.queryByRole('button', { name: picker })).toBeNull()
    expect(screen.getByRole('button', { name: new RegExp(`^${edit}:`) })).toBeTruthy()
  })

  it('switches from an empty Scheduled row to the owner editor on one click', async () => {
    renderProperties({ issue: makeIssue() })

    await fireEvent.click(screen.getByRole('button', { name: 'Scheduled' }))
    const owner = screen.getByRole('button', { name: /^Owner:/ })
    await pressOutside('Scheduled: Pick date', owner)
    await fireEvent.click(owner)

    expect(screen.queryByRole('button', { name: /^Scheduled:/ })).toBeNull()
    expect(screen.getByRole('combobox', { name: 'Owner' })).toBeTruthy()
  })

  it.each(['Scheduled', 'Due'])(
    'keeps a failed %s editor open on an outside click',
    async (name) => {
      const onPatchMetadata = vi.fn(async () => false)
      renderProperties({ issue: makeIssue(), onPatchMetadata })

      await fireEvent.click(screen.getByRole('button', { name }))
      await fireEvent.click(screen.getAllByRole('gridcell')[10]!)
      expect(onPatchMetadata).toHaveBeenCalledTimes(1)
      await fireEvent.pointerDown(document.body)
      await fireEvent.mouseDown(document.body)
      await fireEvent.click(document.body)

      expect(screen.getByRole('button', { name: new RegExp(`^${name}: `) })).toBeTruthy()
    },
  )

  it('keeps the property editor open when a property mutation fails', async () => {
    const onPatchMetadata = vi.fn(async () => false)
    const view = renderProperties({
      draftResetGeneration: 0,
      onPatchMetadata,
    })

    await fireEvent.click(screen.getByRole('button', { name: /^Edit scheduled:/ }))
    await fireEvent.click(screen.getByRole('gridcell', { name: /June 10, 2026/ }))
    expect(onPatchMetadata).toHaveBeenCalledWith('issue-1', { scheduled_on: '2026-06-10' })

    await waitFor(() => {
      expect(screen.getByRole('button', { name: /^Scheduled: Jun 10/ })).toBeTruthy()
    })
    await view.rerender({
      draftResetGeneration: 1,
      issue: makeIssue({
        owner: 'user-a',
        metadata: { scheduled_on: '2026-06-01', deadline_on: '2026-06-05' },
      }),
    })
    expect(screen.getByRole('button', { name: /^Scheduled: Jun 10/ })).toBeTruthy()
  })

  it('assigns highlighted, custom, and unassigned owners', async () => {
    const onAssignOwner = vi.fn(async () => true)
    const onUnassignOwner = vi.fn(async () => true)
    const view = renderProperties({ onAssignOwner, onUnassignOwner, draftResetGeneration: 0 })

    await fireEvent.click(screen.getByRole('button', { name: 'Owner: user-a' }))
    const ownerInput = screen.getByRole('combobox', { name: 'Owner' })
    expect(ownerInput).toBe(document.activeElement)
    await fireEvent.input(ownerInput, { target: { value: 'planner' } })
    await fireEvent.keyDown(ownerInput, { key: 'ArrowUp' })
    await fireEvent.keyDown(ownerInput, { key: 'Enter' })

    expect(onAssignOwner).toHaveBeenCalledWith('issue-1', 'agent:planner')
    await view.rerender({
      draftResetGeneration: 1,
      issue: makeIssue({ owner: 'agent:planner' }),
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Owner: agent:planner' }))
    await fireEvent.input(screen.getByRole('combobox', { name: 'Owner' }), {
      target: { value: 'agent:new' },
    })
    await fireEvent.keyDown(screen.getByRole('combobox', { name: 'Owner' }), { key: 'Enter' })

    expect(onAssignOwner).toHaveBeenCalledWith('issue-1', 'agent:new')
    await view.rerender({
      draftResetGeneration: 2,
      issue: makeIssue({ owner: 'agent:new' }),
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Owner: agent:new' }))
    await fireEvent.mouseDown(screen.getByRole('option', { name: 'Unassigned' }))

    expect(onUnassignOwner).toHaveBeenCalledWith('issue-1')
  })

  it('shows assignment expiry and starts or renews a timed assignment', async () => {
    const onClaimAssignment = vi.fn(async () => true)
    renderProperties({
      issue: makeIssue({
        owner: 'user-a',
        assignment_expires_on: '2026-06-01T13:00:00Z',
      }),
      onClaimAssignment,
    })

    expect(screen.getByText(/until.*Jun 1/)).toBeTruthy()

    await fireEvent.click(screen.getByRole('combobox', { name: /Assignment duration/ }))
    await fireEvent.click(screen.getByRole('option', { name: '1 hour' }))

    expect(onClaimAssignment).toHaveBeenCalledWith('issue-1', 3600)
  })

  it('assigns the current owner of a timed assignment when picked again', async () => {
    const onAssignOwner = vi.fn(async () => true)
    renderProperties({
      issue: makeIssue({ owner: 'user-a', assignment_expires_on: '2026-06-01T13:00:00Z' }),
      onAssignOwner,
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Owner: user-a' }))
    await fireEvent.mouseDown(screen.getByRole('option', { name: /user-a/ }))

    expect(onAssignOwner).toHaveBeenCalledWith('issue-1', 'user-a')
  })

  it('keeps custom owner text visible when owner assignment fails', async () => {
    renderProperties({
      onAssignOwner: vi.fn(async () => false),
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Owner: user-a' }))
    const ownerInput = screen.getByRole<HTMLInputElement>('combobox', { name: 'Owner' })
    await fireEvent.input(ownerInput, { target: { value: 'agent:new' } })
    await fireEvent.keyDown(ownerInput, { key: 'Enter' })

    expect(screen.getByRole('combobox', { name: 'Owner' })).toBeTruthy()
    expect(screen.getByRole<HTMLInputElement>('combobox', { name: 'Owner' }).value).toBe(
      'agent:new',
    )
  })

  it('fences closed and active property controls without disabling an already-open owner editor', async () => {
    const onRemoveLabel = vi.fn()
    const view = renderProperties({ onRemoveLabel })

    await view.rerender({ actionsDisabled: true })
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Owner: user-a' }).disabled).toBe(
      true,
    )

    await view.rerender({ actionsDisabled: false })
    await fireEvent.click(screen.getByRole('button', { name: 'Owner: user-a' }))
    const ownerInput = screen.getByRole<HTMLInputElement>('combobox', { name: 'Owner' })
    await fireEvent.input(ownerInput, { target: { value: 'agent:new' } })
    await view.rerender({ actionsDisabled: true })
    expect(ownerInput.disabled).toBe(false)
    expect(ownerInput.value).toBe('agent:new')

    await view.rerender({ actionsDisabled: false })
    await fireEvent.keyDown(ownerInput, { key: 'Escape' })
    await fireEvent.click(screen.getByRole('button', { name: /^Edit scheduled:/ }))
    await view.rerender({ actionsDisabled: true })
    expect(screen.getByRole<HTMLButtonElement>('button', { name: /^Scheduled:/ }).disabled).toBe(
      true,
    )

    await view.rerender({ actionsDisabled: false })
    await fireEvent.keyDown(screen.getByRole('button', { name: /^Scheduled:/ }), { key: 'Escape' })
    await fireEvent.click(screen.getByRole('button', { name: 'Priority' }))
    await view.rerender({ actionsDisabled: true })
    expect(screen.getByRole<HTMLButtonElement>('button', { name: /^Priority: / }).disabled).toBe(
      true,
    )

    const removeLabel = screen.getByRole<HTMLButtonElement>('button', {
      name: 'Remove label review',
    })
    expect(removeLabel.disabled).toBe(true)
    await fireEvent.click(removeLabel)
    expect(onRemoveLabel).not.toHaveBeenCalled()
  })

  it('keeps a successful owner draft open until accepted replacement and preserves newer input', async () => {
    const assignment = deferred<boolean>()
    const onAssignOwner = vi.fn(() => assignment.promise)
    const view = renderProperties({ draftResetGeneration: 0, onAssignOwner })

    await fireEvent.click(screen.getByRole('button', { name: 'Owner: user-a' }))
    const ownerInput = screen.getByRole<HTMLInputElement>('combobox', { name: 'Owner' })
    await fireEvent.input(ownerInput, { target: { value: 'agent:first' } })
    await fireEvent.keyDown(ownerInput, { key: 'Enter' })
    await view.rerender({ actionsDisabled: true })
    await fireEvent.input(ownerInput, { target: { value: 'agent:newer' } })
    assignment.resolve(true)

    await waitFor(() => expect(onAssignOwner).toHaveBeenCalledWith('issue-1', 'agent:first'))
    await view.rerender({
      actionsDisabled: false,
      draftResetGeneration: 1,
      issue: makeIssue({ owner: 'agent:first' }),
    })

    expect(screen.getByRole<HTMLInputElement>('combobox', { name: 'Owner' }).value).toBe(
      'agent:newer',
    )
  })

  it('preserves an owner query cleared during a slow acknowledgement', async () => {
    const assignment = deferred<boolean>()
    const view = renderProperties({
      draftResetGeneration: 0,
      onAssignOwner: vi.fn(() => assignment.promise),
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Owner: user-a' }))
    const ownerInput = screen.getByRole<HTMLInputElement>('combobox', { name: 'Owner' })
    await fireEvent.input(ownerInput, { target: { value: 'agent:first' } })
    await fireEvent.keyDown(ownerInput, { key: 'Enter' })
    await view.rerender({ actionsDisabled: true })
    await fireEvent.input(ownerInput, { target: { value: '' } })
    assignment.resolve(true)

    await view.rerender({
      actionsDisabled: false,
      draftResetGeneration: 1,
      issue: makeIssue({ owner: 'agent:first' }),
    })

    expect(screen.getByRole<HTMLInputElement>('combobox', { name: 'Owner' }).value).toBe('')
  })

  it.each([
    ['P1', 1],
    ['No priority', null],
  ])('sets priority to %s through the detail property control', async (label, priority) => {
    const onSetPriority = vi.fn(async () => true)
    renderProperties({ issue: makeIssue({ priority: 2 }), onSetPriority })

    await fireEvent.click(screen.getByRole('button', { name: 'Priority: P2' }))
    await fireEvent.click(await screen.findByRole('menuitemradio', { name: label }))

    expect(onSetPriority).toHaveBeenCalledWith('issue-1', priority)
  })
})
