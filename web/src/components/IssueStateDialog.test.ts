import { cleanup, fireEvent, render, screen, within } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { KataTaskDetail } from '../lib/kata/types'

import IssueStateDialog from './IssueStateDialog.svelte'

function makeIssue(status: 'open' | 'closed' = 'open'): KataTaskDetail {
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
      status,
      metadata: {},
      revision: 1,
      author: 'user-a',
      created_at: '2026-06-01T12:00:00Z',
      updated_at: '2026-06-01T12:00:00Z',
    },
    comments: [],
    labels: [],
    links: [],
  }
}

describe('IssueStateDialog', () => {
  afterEach(() => {
    cleanup()
  })

  async function openCompletePreview(blockedUIDs: string[]): Promise<HTMLElement> {
    const issue = makeIssue()
    for (const [index, uid] of blockedUIDs.entries()) {
      issue.links.push({
        id: index + 1,
        project_id: 1,
        type: 'blocks',
        from: { uid: 'issue-1', short_id: 'I-1', qualified_id: 'INBOX-1', status: 'open' },
        to: { uid, short_id: uid, qualified_id: uid, status: 'open' },
        author: 'user-a',
        created_at: '',
      })
    }
    render(IssueStateDialog, {
      props: { issue, onCloseIssue: vi.fn(), onReopenIssue: vi.fn() },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    return screen.getByRole('dialog', { name: 'Complete task' })
  }

  it('counts open tasks losing this blocker', async () => {
    let dialog = await openCompletePreview(['issue-2', 'issue-3', 'issue-4'])
    expect(within(dialog).getByText('3 open tasks lose this blocker.')).toBeTruthy()
    expect(within(dialog).getByText('Comments and links stay.')).toBeTruthy()

    cleanup()
    dialog = await openCompletePreview(['issue-2'])
    expect(within(dialog).getByText('1 open task loses this blocker.')).toBeTruthy()

    cleanup()
    const issue = makeIssue()
    const selected = {
      uid: 'issue-1',
      short_id: 'I-1',
      qualified_id: 'INBOX-1',
      status: 'open' as const,
    }
    const open = {
      uid: 'issue-2',
      short_id: 'I-2',
      qualified_id: 'INBOX-2',
      status: 'open' as const,
    }
    const closed = {
      uid: 'issue-3',
      short_id: 'I-3',
      qualified_id: 'INBOX-3',
      status: 'closed' as const,
    }
    issue.links = [
      {
        id: 1,
        project_id: 1,
        type: 'blocks',
        from: selected,
        to: closed,
        author: 'user-a',
        created_at: '',
      },
      {
        id: 2,
        project_id: 1,
        type: 'blocks',
        from: open,
        to: selected,
        author: 'user-a',
        created_at: '',
      },
    ]
    render(IssueStateDialog, { props: { issue, onCloseIssue: vi.fn(), onReopenIssue: vi.fn() } })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    expect(within(screen.getByRole('dialog')).queryByText(/this blocker/)).toBeNull()
  })

  it('uses shared Kit UI actions', async () => {
    render(IssueStateDialog, {
      props: { issue: makeIssue(), onCloseIssue: vi.fn(), onReopenIssue: vi.fn() },
    })

    const trigger = screen.getByRole('button', { name: 'Complete…' })
    expect(trigger.classList).toContain('kit-button')
    await fireEvent.click(trigger)

    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fireEvent.click(within(dialog).getByRole('radio', { name: /Won't do/ }))
    expect(within(dialog).getByText(/optional; at least 60 characters if written/)).toBeTruthy()
    expect(within(dialog).getByRole('button', { name: 'Cancel' }).classList).toContain('kit-button')
    expect(within(dialog).getByRole('button', { name: 'Complete' }).classList).toContain(
      'kit-button',
    )
  })

  it.each([
    {
      name: 'valid note',
      note: 'This task is no longer aligned with the current example workflow and will not be pursued.',
      message:
        'This task is no longer aligned with the current example workflow and will not be pursued.',
      enabled: true,
    },
    {
      name: 'blank note',
      note: '',
      message:
        'Removed from active work through the web issue detail because this task is no longer intended to be completed.',
      enabled: true,
    },
    { name: 'short note', note: 'Not needed', message: '', enabled: false },
  ])("handles Won't do with a $name", async ({ note, message, enabled }) => {
    const onCloseIssue = vi.fn(async () => true)
    render(IssueStateDialog, {
      props: { issue: makeIssue(), onCloseIssue, onReopenIssue: vi.fn() },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fireEvent.click(within(dialog).getByRole('radio', { name: /Won't do/ }))
    await fireEvent.input(within(dialog).getByLabelText(/Completion note/), {
      target: { value: note },
    })
    const submit = within(dialog).getByRole('button', { name: 'Complete' })
    expect(submit.hasAttribute('disabled')).toBe(!enabled)
    await fireEvent.click(submit)
    if (enabled)
      expect(onCloseIssue).toHaveBeenCalledWith({ reason: 'wontfix', message, evidence: [] })
    else expect(onCloseIssue).not.toHaveBeenCalled()
  })

  it('collects completion evidence before enabling a done close', async () => {
    const onCloseIssue = vi.fn(async () => true)

    render(IssueStateDialog, {
      props: { issue: makeIssue(), onCloseIssue, onReopenIssue: vi.fn() },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    const submit = within(dialog).getByRole('button', { name: 'Complete' })
    expect(submit.hasAttribute('disabled')).toBe(true)

    await fireEvent.input(within(dialog).getByLabelText(/Completion note/), {
      target: {
        value: 'Completed the example behavior and confirmed the requested interaction works.',
      },
    })
    await fireEvent.input(within(dialog).getByLabelText('Evidence value'), {
      target: { value: 'go test ./internal/example' },
    })
    await fireEvent.click(submit)

    expect(onCloseIssue).toHaveBeenCalledWith({
      reason: 'done',
      message: 'Completed the example behavior and confirmed the requested interaction works.',
      evidence: [{ type: 'test', command: 'go test ./internal/example' }],
    })
  })

  it('names missing evidence beside a disabled Complete', async () => {
    render(IssueStateDialog, {
      props: { issue: makeIssue(), onCloseIssue: vi.fn(), onReopenIssue: vi.fn() },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    const evidence = within(dialog).getByLabelText('Evidence value')
    expect(evidence.hasAttribute('required')).toBe(true)
    expect(evidence.closest('label')?.textContent).toContain('(required)')

    await fireEvent.input(within(dialog).getByLabelText(/Completion note/), {
      target: { value: 'Wrote the README covering install, usage, and configuration.' },
    })
    const submit = within(dialog).getByRole('button', { name: 'Complete' })
    expect(submit.hasAttribute('disabled')).toBe(true)
    const missing = within(dialog).getByText('Add the evidence value for the selected type.')
    expect(evidence.getAttribute('aria-describedby')).toBe(missing.id)
    expect(submit.getAttribute('aria-describedby')).toBe(missing.id)

    await fireEvent.input(evidence, { target: { value: 'README.md' } })
    expect(submit.hasAttribute('disabled')).toBe(false)
    expect(within(dialog).queryByText(/Add the evidence value/)).toBeNull()
    expect(submit.hasAttribute('aria-describedby')).toBe(false)
    expect(evidence.hasAttribute('aria-describedby')).toBe(false)
  })

  it.each([
    {
      reason: /Duplicate/,
      note: 'Tracked by the example issue.',
      missing: 'Add the task this one duplicates.',
    },
    {
      reason: /Superseded/,
      note: 'Replaced by the example issue.',
      missing: 'Add the task that replaces this one.',
    },
    {
      reason: /Won't do/,
      note: 'Not needed',
      missing: 'Write at least 60 characters, or leave the note empty.',
    },
  ])('names what $reason still needs', async ({ reason, note, missing }) => {
    render(IssueStateDialog, {
      props: { issue: makeIssue(), onCloseIssue: vi.fn(), onReopenIssue: vi.fn() },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fireEvent.click(within(dialog).getByRole('radio', { name: reason }))
    await fireEvent.input(within(dialog).getByLabelText(/Completion note/), {
      target: { value: note },
    })
    const guidance = within(dialog).getByText(missing)
    const field =
      reason.source === "Won't do"
        ? within(dialog).getByLabelText(/Completion note/)
        : within(dialog).getByLabelText('Target issue')
    expect(field.getAttribute('aria-describedby')).toBe(guidance.id)
    expect(within(dialog).getByRole('button', { name: 'Complete' }).hasAttribute('disabled')).toBe(
      true,
    )
  })

  it('names a short note once evidence is in', async () => {
    render(IssueStateDialog, {
      props: { issue: makeIssue(), onCloseIssue: vi.fn(), onReopenIssue: vi.fn() },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fireEvent.input(within(dialog).getByLabelText('Evidence value'), {
      target: { value: 'go test ./internal/example' },
    })
    await fireEvent.input(within(dialog).getByLabelText(/Completion note/), {
      target: { value: 'Too short.' },
    })
    const guidance = within(dialog).getByText('Write at least 40 characters in the note.')
    expect(
      within(dialog)
        .getByLabelText(/Completion note/)
        .getAttribute('aria-describedby'),
    ).toBe(guidance.id)
    expect(within(dialog).getByLabelText('Evidence value').hasAttribute('aria-describedby')).toBe(
      false,
    )
  })

  it("shows nothing missing for Won't do with an empty note", async () => {
    render(IssueStateDialog, {
      props: { issue: makeIssue(), onCloseIssue: vi.fn(), onReopenIssue: vi.fn() },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fireEvent.click(within(dialog).getByRole('radio', { name: /Won't do/ }))
    expect(dialog.querySelector('.complete-missing')).toBeNull()
  })

  it('submits an external account for work completed outside a repository', async () => {
    const onCloseIssue = vi.fn(async () => true)

    render(IssueStateDialog, {
      props: { issue: makeIssue(), onCloseIssue, onReopenIssue: vi.fn() },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fireEvent.change(within(dialog).getByLabelText('Evidence type'), {
      target: { value: 'external' },
    })
    await fireEvent.input(within(dialog).getByLabelText('Evidence value'), {
      target: { value: 'email thread archived; calendar hold sent' },
    })
    await fireEvent.input(within(dialog).getByLabelText(/Completion note/), {
      target: { value: 'Arranged the meeting by email and sent the calendar hold.' },
    })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))

    expect(onCloseIssue).toHaveBeenCalledWith({
      reason: 'done',
      message: 'Arranged the meeting by email and sent the calendar hold.',
      evidence: [{ type: 'external', account: 'email thread archived; calendar hold sent' }],
    })
  })

  it('collects the target reference for duplicate closes', async () => {
    const onCloseIssue = vi.fn(async () => true)

    render(IssueStateDialog, {
      props: { issue: makeIssue(), onCloseIssue, onReopenIssue: vi.fn() },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fireEvent.click(within(dialog).getByRole('radio', { name: /Duplicate/ }))
    await fireEvent.input(within(dialog).getByLabelText('Target issue'), {
      target: { value: 'example-project#d4ex' },
    })
    await fireEvent.input(within(dialog).getByLabelText(/Completion note/), {
      target: { value: 'The same work is already tracked by the referenced example issue.' },
    })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))

    expect(onCloseIssue).toHaveBeenCalledWith({
      reason: 'duplicate',
      message: 'The same work is already tracked by the referenced example issue.',
      evidence: [{ type: 'duplicate-of', issue_ref: 'example-project#d4ex' }],
    })
  })

  it('reopens a closed task', async () => {
    const onReopenIssue = vi.fn()

    render(IssueStateDialog, {
      props: {
        issue: makeIssue('closed'),
        onCloseIssue: vi.fn(),
        onReopenIssue,
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Reopen' }))

    expect(onReopenIssue).toHaveBeenCalledTimes(1)
  })
})
