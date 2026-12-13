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
    const guidance = 'Write at least 60 characters, or leave the note empty.'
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
    expect(submit.getAttribute('aria-disabled')).toBe(enabled ? null : 'true')
    if (enabled) expect(dialog.querySelector('.complete-missing')).toBeNull()
    else expect(submit.getAttribute('aria-describedby')).toBe(within(dialog).getByText(guidance).id)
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
    const evidence = within(dialog).getByLabelText('Evidence value')
    expect(submit.getAttribute('aria-disabled')).toBe('true')
    expect(evidence.hasAttribute('required')).toBe(true)
    expect(evidence.closest('label')?.textContent).toContain('(required)')

    await fireEvent.input(within(dialog).getByLabelText(/Completion note/), {
      target: {
        value: 'Completed the example behavior and confirmed the requested interaction works.',
      },
    })
    expect(submit.getAttribute('aria-disabled')).toBe('true')
    const missing = within(dialog).getByText('Add the evidence value for the selected type.')
    expect(submit.getAttribute('aria-describedby')).toBe(missing.id)

    await fireEvent.input(evidence, { target: { value: 'go test ./internal/example' } })
    expect(within(dialog).queryByText(/Add the evidence value/)).toBeNull()
    expect(submit.hasAttribute('aria-describedby')).toBe(false)
    expect(submit.hasAttribute('disabled')).toBe(false)
    expect(submit.hasAttribute('aria-disabled')).toBe(false)
    await fireEvent.click(submit)

    expect(onCloseIssue).toHaveBeenCalledWith({
      reason: 'done',
      message: 'Completed the example behavior and confirmed the requested interaction works.',
      evidence: [{ type: 'test', command: 'go test ./internal/example' }],
    })
  })

  it('closes done with nothing filled in when evidence is optional', async () => {
    const onCloseIssue = vi.fn(async () => true)
    render(IssueStateDialog, {
      props: { issue: makeIssue(), evidenceOptional: true, onCloseIssue, onReopenIssue: vi.fn() },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    const evidence = within(dialog).getByLabelText('Evidence value')
    expect(evidence.hasAttribute('required')).toBe(false)
    expect(evidence.closest('label')?.textContent).toContain('(optional)')
    expect(within(dialog).getByText('(optional, markdown)')).toBeTruthy()
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))

    expect(onCloseIssue).toHaveBeenCalledWith({ reason: 'done', message: '', evidence: [] })
  })

  it('shows a refused close in the form, and no earlier error on open', async () => {
    const error = 'This task needs confirmation.'
    render(IssueStateDialog, {
      props: {
        issue: makeIssue(),
        error,
        onCloseIssue: vi.fn(async () => false),
        onReopenIssue: vi.fn(),
      },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    expect(within(dialog).queryByText(error)).toBeNull()
    await fireEvent.click(within(dialog).getByRole('radio', { name: /Won't do/ }))
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))
    expect(await within(dialog).findByRole('alert')).toHaveProperty('textContent', error)

    await fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    expect(screen.queryByText(error)).toBeNull()
  })

  it.each([
    {
      name: 'a duplicate without a target',
      reason: /Duplicate/,
      evidence: '',
      note: 'Tracked by the example issue.',
      missing: 'Add the target issue.',
    },
    {
      name: 'a superseded task without a target',
      reason: /Superseded/,
      evidence: '',
      note: 'Replaced by the example issue.',
      missing: 'Add the target issue.',
    },
    {
      name: 'a short Done note with evidence in',
      reason: /Done/,
      evidence: 'go test ./internal/example',
      note: 'Too short.',
      missing: 'Write at least 40 characters in the note.',
    },
  ])('names what is missing for $name', async ({ reason, evidence, note, missing }) => {
    render(IssueStateDialog, {
      props: { issue: makeIssue(), onCloseIssue: vi.fn(), onReopenIssue: vi.fn() },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fireEvent.click(within(dialog).getByRole('radio', { name: reason }))
    if (evidence) {
      await fireEvent.input(within(dialog).getByLabelText('Evidence value'), {
        target: { value: evidence },
      })
    }
    await fireEvent.input(within(dialog).getByLabelText(/Completion note/), {
      target: { value: note },
    })
    const guidance = within(dialog).getByText(missing)
    const submit = within(dialog).getByRole('button', { name: 'Complete' })
    expect(submit.getAttribute('aria-disabled')).toBe('true')
    expect(submit.getAttribute('aria-describedby')).toBe(guidance.id)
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
