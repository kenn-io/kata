import { cleanup, fireEvent, render, screen, within } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { TaskDrafts } from '../lib/kata/taskDrafts'
import type { KataTaskDetail } from '../lib/kata/types'

import IssueStateDialog from './IssueStateDialog.svelte'
import { reference } from '../test/reference'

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

const targetNote = 'The same work is already tracked by the referenced example issue.'

async function openTargetPicker(
  searchReferences: (query: string) => Promise<ReturnType<typeof reference>[]>,
  options: {
    reason?: RegExp
    onCloseIssue?: () => Promise<boolean>
    error?: string
  } = {},
) {
  const issue = makeIssue()
  issue.issue.qualified_id = 'demo#self'
  render(IssueStateDialog, {
    props: {
      issue,
      searchReferences,
      error: options.error,
      onCloseIssue: options.onCloseIssue ?? vi.fn(),
      onReopenIssue: vi.fn(),
    },
  })
  await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
  const dialog = screen.getByRole('dialog', { name: 'Complete task' })
  await fireEvent.click(within(dialog).getByRole('radio', { name: options.reason ?? /Duplicate/ }))
  await fireEvent.input(within(dialog).getByLabelText(/Completion note/), {
    target: { value: targetNote },
  })
  const open = () => fireEvent.click(within(dialog).getByRole('button', { name: /^Target issue/ }))
  await open()
  const search = () => within(dialog).getByRole('combobox', { name: 'Target issue' })
  return { dialog, search, open }
}

describe('IssueStateDialog', () => {
  afterEach(() => {
    cleanup()
  })

  it('reopens a kept completion form until the user closes it', async () => {
    const drafts = new TaskDrafts()
    const props = { issue: makeIssue(), drafts, onCloseIssue: vi.fn(), onReopenIssue: vi.fn() }
    const view = render(IssueStateDialog, { props })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    await fireEvent.click(screen.getByRole('radio', { name: /Duplicate/ }))
    await fireEvent.input(screen.getByLabelText(/Completion note/), {
      target: { value: targetNote },
    })
    view.unmount()

    render(IssueStateDialog, { props })
    expect(screen.getByRole<HTMLInputElement>('radio', { name: /Duplicate/ }).checked).toBe(true)
    expect(screen.getByLabelText<HTMLTextAreaElement>(/Completion note/).value).toBe(targetNote)
    expect(props.onCloseIssue).not.toHaveBeenCalled()
  })

  it.each(['Escape', 'Cancel'])(
    'keeps the note of a form closed with %s for the next opening',
    async (leave) => {
      const drafts = new TaskDrafts()
      const props = { issue: makeIssue(), drafts, onCloseIssue: vi.fn(), onReopenIssue: vi.fn() }
      const view = render(IssueStateDialog, { props })
      await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
      const note = () => screen.getByLabelText<HTMLTextAreaElement>(/Completion note/)
      await fireEvent.input(note(), { target: { value: targetNote } })
      if (leave === 'Cancel') await fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
      else await fireEvent.keyDown(note(), { key: 'Escape' })
      expect(screen.queryByRole('dialog', { name: 'Complete task' })).toBeNull()

      // Coming back to the task, or reloading, leaves the form closed.
      view.unmount()
      render(IssueStateDialog, { props })
      expect(screen.queryByRole('dialog', { name: 'Complete task' })).toBeNull()
      await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
      expect(note().value).toBe(targetNote)
    },
  )

  it.each([
    { outcome: 'an accepted', ok: true, kept: undefined },
    { outcome: 'a refused', ok: false, kept: targetNote },
  ])('after $outcome close, keeps the right note', async ({ ok, kept }) => {
    const drafts = new TaskDrafts()
    const onCloseIssue = vi.fn(async () => ok)
    render(IssueStateDialog, {
      props: {
        issue: makeIssue(),
        drafts,
        evidenceOptional: true,
        onCloseIssue,
        onReopenIssue: vi.fn(),
      },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    await fireEvent.input(screen.getByLabelText(/Completion note/), {
      target: { value: targetNote },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete' }))

    expect(onCloseIssue).toHaveBeenCalledOnce()
    await vi.waitFor(() => expect(drafts.form('note', 'issue-1')?.text).toBe(kept))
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

  it.each([
    { reason: /Duplicate/, type: 'duplicate-of', close: 'duplicate' },
    { reason: /Superseded/, type: 'superseded-by', close: 'superseded' },
  ])('closes against the picked task as $close', async ({ reason, type, close }) => {
    const onCloseIssue = vi.fn(async () => true)
    const { dialog, search } = await openTargetPicker(
      async () => [reference('demo', 'bbbb', 'Login fails on retry')],
      { reason, onCloseIssue },
    )
    await within(dialog).findByRole('option', { name: /Login fails on retry/ })
    await fireEvent.keyDown(search(), { key: 'Enter' })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))

    expect(onCloseIssue).toHaveBeenCalledWith({
      reason: close,
      message: targetNote,
      evidence: [{ type, issue_ref: 'demo#bbbb' }],
    })
  })

  it('shows full IDs, marks closed tasks, never offers itself, and keeps the choice', async () => {
    const onCloseIssue = vi.fn(async () => false)
    const searchReferences = vi.fn(async () => [
      reference('demo', 'self', 'Ship the thing'),
      reference('demo', 'bbbb', 'Login fails on retry', 'closed'),
      reference('other', 'cccc', 'Retry never ends'),
    ])
    const { dialog } = await openTargetPicker(searchReferences, {
      onCloseIssue,
      error: 'That would make a loop.',
    })
    const rows = await within(dialog).findAllByRole('option')
    expect(rows.map((row) => row.textContent?.replace(/\s+/g, ' ').trim())).toEqual([
      'Login fails on retry demo#bbbb · closed',
      'Retry never ends other#cccc',
    ])
    await fireEvent.mouseDown(rows[0]!)
    const chosen = 'Target issue: demo#bbbb Login fails on retry'
    await within(dialog).findByRole('button', { name: chosen })
    await fireEvent.click(within(dialog).getByRole('radio', { name: /Done/ }))
    expect(within(dialog).queryByRole('button', { name: chosen })).toBeNull()
    await fireEvent.click(within(dialog).getByRole('radio', { name: /Duplicate/ }))
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))

    expect(await within(dialog).findByText('That would make a loop.')).toBeTruthy()
    expect(within(dialog).getByRole('button', { name: chosen })).toBeTruthy()
  })

  it('keeps the chosen target task in a kept form', async () => {
    const onCloseIssue = vi.fn(async () => true)
    const props = {
      issue: makeIssue(),
      drafts: new TaskDrafts(),
      searchReferences: async () => [reference('demo', 'bbbb', 'Login fails on retry')],
      onCloseIssue,
      onReopenIssue: vi.fn(),
    }
    const view = render(IssueStateDialog, { props })
    await fireEvent.click(screen.getByRole('button', { name: 'Complete…' }))
    await fireEvent.click(screen.getByRole('radio', { name: /Superseded/ }))
    await fireEvent.input(screen.getByLabelText(/Completion note/), {
      target: { value: targetNote },
    })
    await fireEvent.click(screen.getByRole('button', { name: /^Target issue/ }))
    await fireEvent.mouseDown(await screen.findByRole('option'))
    await screen.findByRole('button', { name: /^Target issue: demo#bbbb/ })
    view.unmount()

    render(IssueStateDialog, { props })
    expect(screen.getByRole('button', { name: 'Target issue: demo#bbbb' })).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: 'Complete' }))
    expect(onCloseIssue).toHaveBeenCalledWith(
      expect.objectContaining({ evidence: [{ type: 'superseded-by', issue_ref: 'demo#bbbb' }] }),
    )
  })

  it('retries a failed search from the list without leaving the form', async () => {
    const searchReferences = vi.fn(async () => [reference('demo', 'bbbb', 'Login fails on retry')])
    searchReferences.mockRejectedValueOnce(new Error('offline'))
    const { dialog, search } = await openTargetPicker(searchReferences)
    expect((await within(dialog).findByRole('alert')).textContent?.trim()).toBe(
      'Could not search tasks.',
    )
    await fireEvent.keyDown(search(), { key: 'Enter' })

    await within(dialog).findByRole('option', { name: /Login fails on retry/ })
    expect(searchReferences.mock.calls).toEqual([
      ['', 'project-1'],
      ['', 'project-1'],
    ])
    expect(within(dialog).queryByRole('alert')).toBeNull()
  })

  it('submits with Cmd/Ctrl+Enter from the note but never from the open list', async () => {
    const onCloseIssue = vi.fn(async () => true)
    const { dialog, search, open } = await openTargetPicker(
      async () => [reference('demo', 'bbbb', 'Login fails on retry')],
      { onCloseIssue },
    )
    await fireEvent.mouseDown(await within(dialog).findByRole('option'))
    // Safari reports a composing key only by key code 229.
    for (const composing of [{ isComposing: true }, { keyCode: 229 }, {}]) {
      await open()
      await within(dialog).findByRole('option')
      await fireEvent.keyDown(search(), { key: 'Enter', ctrlKey: true, ...composing })
    }
    expect(onCloseIssue).not.toHaveBeenCalled()
    await fireEvent.keyDown(within(dialog).getByLabelText(/Completion note/), {
      key: 'Enter',
      ctrlKey: true,
    })

    expect(onCloseIssue).toHaveBeenCalledTimes(1)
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
