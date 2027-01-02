import { escapeLayer } from '@kenn-io/kit-ui'
import { cleanup, fireEvent, render, screen, within } from '@testing-library/svelte'
import type { ComponentProps } from 'svelte'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type {
  KataProjectSummary,
  KataTaskDetail,
  KataTaskEvent,
  KataTaskSummary,
} from '../lib/kata/types'
import type { UIIssueReference } from '../lib/api/generated'

import { formatDay } from '../lib/kata/dates'
import { TaskDrafts } from '../lib/kata/taskDrafts'
import IssueDetail from './IssueDetail.svelte'

type IssueDetailProps = ComponentProps<typeof IssueDetail>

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
      body: 'Initial body',
      status: 'open',
      metadata: { checklist: [{ id: 'item-1', text: 'Send', done: false }] },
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

function makeProject(uid: string, name: string, role = ''): KataProjectSummary {
  return {
    id: uid === 'project-1' ? 1 : 2,
    uid,
    name,
    metadata: role ? { role } : {},
    open_count: 1,
    revision: 1,
    created_at: '2026-06-01T12:00:00Z',
  }
}

function makeSummary(): KataTaskSummary {
  return {
    id: 2,
    uid: 'blocker-1',
    project_id: 2,
    project_uid: 'project-2',
    project_name: 'Roadmap',
    short_id: 'B-1',
    qualified_id: 'Roadmap#B-1',
    title: 'Verify example packages',
    status: 'open',
    metadata: {},
    revision: 1,
    author: 'user-a',
    created_at: '2026-06-01T12:00:00Z',
    updated_at: '2026-06-01T12:00:00Z',
  }
}

function makeReference(task: KataTaskSummary): UIIssueReference {
  return {
    uid: task.uid,
    short_id: task.short_id,
    qualified_id: task.qualified_id,
    project_uid: task.project_uid,
    project_name: task.project_name,
    title: task.title,
    status: task.status,
  }
}

function renderDetail(props: Partial<IssueDetailProps> = {}) {
  return render(IssueDetail, {
    props: {
      issue: makeIssue(),
      projects: [makeProject('project-1', 'Inbox', 'inbox'), makeProject('project-2', 'Roadmap')],
      ownerOptions: [],
      onMoveIssue: vi.fn(async () => true),
      onPatchMetadata: vi.fn(async () => true),
      onEditIssue: vi.fn(async () => true),
      drafts: new TaskDrafts(),
      onAssignOwner: vi.fn(async () => true),
      onUnassignOwner: vi.fn(async () => true),
      onSetPriority: vi.fn(async () => true),
      onAddLabel: vi.fn(async () => true),
      onRemoveLabel: vi.fn(),
      onCloseIssue: vi.fn(async () => true),
      onReopenIssue: vi.fn(),
      ...props,
    },
  })
}

describe('IssueDetail', () => {
  afterEach(() => {
    cleanup()
    vi.unstubAllGlobals()
    vi.useRealTimers()
  })

  it('keeps Mark handled focused and inactive while a save is pending', async () => {
    const onMarkHandled = vi.fn(async () => false)
    const issue = makeIssue({ metadata: { 'work.attention': 'needs-human' } })
    const view = renderDetail({ issue, onMarkHandled, authorityBlocked: false })
    const action = screen.getByRole('button', { name: 'Mark handled' })
    action.focus()

    await view.rerender({ actionsDisabled: true })
    await fireEvent.click(action)

    expect(screen.getByRole('button', { name: 'Mark handled' })).toBe(action)
    expect(document.activeElement).toBe(action)
    expect(action.getAttribute('aria-disabled')).toBe('true')
    expect(onMarkHandled).not.toHaveBeenCalled()

    await view.rerender({ actionsDisabled: false })
    await fireEvent.click(action)

    expect(onMarkHandled).toHaveBeenCalledOnce()
  })

  it('copies the task ID from the detail header', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    vi.stubGlobal('navigator', { ...navigator, clipboard: { writeText } })
    renderDetail()
    await fireEvent.click(screen.getByRole('button', { name: 'Copy task ID I-1' }))
    expect(writeText).toHaveBeenCalledWith('I-1')
  })

  it('lists every reason the task needs attention, so it can be read before it is cleared', () => {
    const issue = makeIssue({
      metadata: {
        'work.attention': 'needs-human',
        'work.attention_msg': 'Pick one of two release dates',
        [`notify.${btoa('coordinator').replace(/=+$/, '')}`]: {
          from: 'agent-a',
          message: 'Is the changelog ready?',
        },
      },
    })
    issue.labels = [
      { issue_id: 1, label: 'needs-review', author: 'agent-a', created_at: '2026-06-01T12:00:00Z' },
    ]
    renderDetail({ issue, attentionViewer: { actor: 'kata-web' } })

    const note = screen
      .getAllByRole('note')
      .find((candidate) => within(candidate).queryByText('Needs attention'))!
    expect(note).toBeTruthy()
    expect(within(note).getByText('Needs a human: Pick one of two release dates')).toBeTruthy()
    expect(
      within(note).getByText('Request to coordinator from agent-a: Is the changelog ready?'),
    ).toBeTruthy()
    expect(within(note).getByText(/Needs review/)).toBeTruthy()
  })

  it('shows no attention note on a task nobody is waiting on', () => {
    renderDetail({ attentionViewer: { actor: 'kata-web' } })

    expect(screen.queryByText('Needs attention')).toBeNull()
  })

  it('shows the review note once when the task is also stuck', () => {
    const issue = makeIssue({
      metadata: { 'work.attention': 'stuck', 'work.attention_msg': 'Commit the fix' },
    })
    issue.labels = [
      { issue_id: 1, label: 'needs-review', author: 'agent-a', created_at: '2026-06-01T12:00:00Z' },
    ]
    renderDetail({ issue })

    expect(screen.getByText('Stuck: Commit the fix')).toBeTruthy()
    expect(screen.getByText('Needs review')).toBeTruthy()
    expect(screen.queryByText('Needs review: Commit the fix')).toBeNull()
  })

  it('shows the review note on the task page', () => {
    const issue = makeIssue({ metadata: { 'work.attention_msg': 'Commit the fix' } })
    issue.labels = [
      { issue_id: 1, label: 'needs-review', author: 'agent-a', created_at: '2026-06-01T12:00:00Z' },
    ]
    renderDetail({ issue })

    expect(screen.getByText('Needs review: Commit the fix')).toBeTruthy()
  })

  it('keeps an empty description as a one-line section with its Edit action', async () => {
    renderDetail({ issue: makeIssue({ body: '' }) })
    const section = screen.getByRole('region', { name: 'Description' })
    expect(within(section).getByText('No description')).toBeTruthy()
    await fireEvent.click(within(section).getByRole('button', { name: 'Edit description' }))
    expect(within(section).queryByText('No description')).toBeNull()
  })

  it('resolves a blocker title when the selected task list omits the blocker', async () => {
    const blocker = makeSummary()
    const searchReferences = vi.fn(async (query: string) =>
      query === blocker.qualified_id ? [makeReference(blocker)] : [],
    )
    renderDetail({
      issue: makeIssue({
        open_blocked_by: [
          {
            uid: blocker.uid,
            short_id: blocker.short_id,
            qualified_id: blocker.qualified_id,
          },
        ],
      }),
      issueCatalog: [],
      searchReferences,
    })

    await vi.waitFor(() => expect(searchReferences).toHaveBeenCalledWith(blocker.qualified_id))
    await vi.waitFor(() =>
      expect(screen.getByRole('region', { name: 'Task detail' }).textContent).toContain(
        'Verify example packages',
      ),
    )
  })

  it('shows the blocker and overdue date when both apply', () => {
    const blocker = makeSummary()
    const view = renderDetail({
      issue: makeIssue({
        open_blocked_by: [
          {
            uid: blocker.uid,
            short_id: blocker.short_id,
            qualified_id: blocker.qualified_id,
          },
        ],
        metadata: { deadline_on: '2020-01-01' },
      }),
      issueCatalog: [blocker],
    })

    const stateLines = [...view.container.querySelectorAll('.state-line')]
      .map((line) => line.textContent ?? '')
      .join(' ')
    expect(stateLines).toMatch(/Blocked by B-1 Verify example packages/)
    expect(stateLines).toMatch(/Due Jan 1(?:, \d{4})?, \d+ days late/)
  })

  it('updates the overdue count as the date changes', async () => {
    const view = renderDetail({
      issue: makeIssue({ metadata: { deadline_on: '2026-11-21' } }),
      today: '2026-11-21',
    })
    expect(view.container.querySelector('.state-line')).toBeNull()
    await view.rerender({ today: '2026-11-22' })
    expect(view.container.querySelector('.state-line')?.textContent).toContain('1 day late')
    await view.rerender({ today: '2026-11-23' })
    expect(view.container.querySelector('.state-line')?.textContent).toContain('2 days late')
  })

  it.each([
    { field: 'title', title: 'Ship the thing', revision: 0, message: null },
    { field: 'title', title: 'Their title', revision: 3, message: /while you were editing/ },
    { field: 'title', title: 'Ship the thing', revision: 4, message: /Someone changed this task/ },
    {
      field: 'description',
      title: 'Ship the thing',
      revision: 3,
      message: /Someone changed this task/,
    },
  ])(
    'keeps and retries the $field draft after a failed save at revision $revision',
    async ({ field, title, revision, message }) => {
      let finish!: (ok: boolean) => void
      const pending = new Promise<boolean>((resolve) => {
        finish = resolve
      })
      const onEditIssue = vi.fn().mockReturnValueOnce(pending).mockResolvedValueOnce(true)
      const view = renderDetail({ issue: makeIssue({ content_revision: 0 }), onEditIssue })
      const isTitle = field === 'title'
      const editName = isTitle ? 'Edit title' : 'Edit description'
      const draft = isTitle ? 'My title' : 'My description'
      const key = isTitle ? 'title' : 'body'
      await fireEvent.click(screen.getByRole('button', { name: editName }))
      await fireEvent.input(screen.getByRole('textbox', { name: editName }), {
        target: { value: draft },
      })
      const submit = async () => {
        if (isTitle)
          await fireEvent.keyDown(screen.getByRole('textbox', { name: editName }), {
            key: 'Enter',
          })
        else
          await fireEvent.click(
            within(screen.getByRole('region', { name: 'Description' })).getByRole('button', {
              name: 'Save',
            }),
          )
      }
      await submit()
      expect(onEditIssue).toHaveBeenLastCalledWith('issue-1', {
        [key]: draft,
        expected_content_revision: 0,
      })
      await view.rerender({ issue: makeIssue({ title, content_revision: revision }) })
      finish(false)
      if (message) await vi.waitFor(() => expect(screen.getByText(message)).toBeTruthy())
      expect(screen.getByRole<HTMLInputElement>('textbox', { name: editName }).value).toBe(draft)
      if (isTitle) {
        await fireEvent.blur(screen.getByRole('textbox', { name: editName }))
        expect(onEditIssue).toHaveBeenCalledTimes(1)
      } else {
        await vi.waitFor(() =>
          expect(
            within(screen.getByRole('region', { name: 'Description' }))
              .getByRole('button', { name: 'Save' })
              .hasAttribute('disabled'),
          ).toBe(false),
        )
      }
      await submit()
      await vi.waitFor(() => expect(onEditIssue).toHaveBeenCalledTimes(2))
      expect(onEditIssue).toHaveBeenLastCalledWith('issue-1', {
        [key]: draft,
        expected_content_revision: revision,
      })
    },
  )

  it.each(['evidence', 'older effective event', 'no effective event'] as const)(
    'shows the closed task line with %s',
    (kind) => {
      const close = (event_id: number, actor: string, reason: string): KataTaskEvent => ({
        event_id,
        event_uid: `close-${event_id}`,
        origin_instance_uid: 'instance-1',
        type: 'issue.closed',
        project_id: 1,
        project_uid: 'project-1',
        project_name: 'Inbox',
        actor,
        created_at: '2026-06-02T12:00:00Z',
        payload: { reason },
      })
      const event = close(4, kind === 'evidence' ? 'user-a' : 'user-c', 'done')
      if (kind === 'evidence')
        event.payload!.evidence = [{ type: 'test', command: 'go test ./example' }]
      const view = renderDetail({
        issue: {
          ...makeIssue({
            status: 'closed',
            closed_reason: kind === 'no effective event' ? 'wontfix' : 'done',
            closed_at: '2026-06-03T12:00:00Z',
          }),
          ...(kind === 'no effective event' ? {} : { effective_close_event: event }),
        },
        selfActor: 'user-a',
        events: [close(9, 'user-b', 'wontfix')],
      })
      const line = view.container.querySelector('.state-line')?.textContent ?? ''
      if (kind === 'evidence') {
        expect(line).toMatch(/Done\s*·\s*You/)
        expect(screen.getByText('go test ./example')).toBeTruthy()
      } else if (kind === 'older effective event') {
        expect(line).toMatch(/Done\s*·\s*user-c/)
        expect(line).not.toContain('user-b')
      } else {
        expect(line).toContain("Won't do")
        expect(line).toContain('Jun 3')
        expect(line).not.toContain('Done')
        expect(line).not.toContain('You')
      }
    },
  )

  it('waits for the requested task before opening its completion dialog', async () => {
    const onStatusRequestConsumed = vi.fn()
    const view = renderDetail({
      statusRequest: { uid: 'issue-2', generation: 1 },
      onStatusRequestConsumed,
    })
    expect(screen.queryByRole('dialog', { name: 'Complete task' })).toBeNull()
    await view.rerender({
      issue: makeIssue({ uid: 'issue-2', title: 'Second task' }),
      pending: true,
    })
    expect(screen.queryByRole('dialog', { name: 'Complete task' })).toBeNull()
    await view.rerender({ pending: false })
    expect(screen.getByRole('dialog', { name: 'Complete task' }).textContent).toContain(
      'Second task',
    )
    expect(onStatusRequestConsumed).toHaveBeenCalledOnce()
  })

  it('keeps unrelated drafts visible for manual copying after local authority expires', async () => {
    const onEditIssue = vi.fn(async () => true)
    const view = renderDetail({ onEditIssue })

    await fireEvent.click(screen.getByRole('button', { name: 'Edit description' }))
    await fireEvent.input(screen.getByLabelText('Edit description'), {
      target: { value: 'Keep this unrelated body draft' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Edit title' }))
    const title = screen.getByLabelText('Edit title')
    await fireEvent.input(title, {
      target: { value: 'Accepted title' },
    })
    await fireEvent.keyDown(title, { key: 'Escape', isComposing: true })
    expect(title.isConnected).toBe(true)
    await fireEvent.keyDown(title, { key: 'Enter', keyCode: 229 })
    expect(onEditIssue).not.toHaveBeenCalled()
    await fireEvent.keyDown(title, { key: 'Enter' })

    await view.rerender({ actionsDisabled: true })

    expect(screen.getByRole('region', { name: 'Task detail' }).inert).toBe(true)
    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Edit title' }).value).toBe(
      'Accepted title',
    )
    expect(
      screen.getByRole<HTMLTextAreaElement>('textbox', { name: 'Edit description' }).value,
    ).toBe('Keep this unrelated body draft')

    await view.rerender({ actionsDisabled: true, draftResetGeneration: 1 })
    await view.rerender({ actionsDisabled: false })

    expect(screen.queryByRole('textbox', { name: 'Edit title' })).toBeNull()
    expect(
      screen.getByRole<HTMLTextAreaElement>('textbox', { name: 'Edit description' }).value,
    ).toBe('Keep this unrelated body draft')
    expect(onEditIssue).toHaveBeenCalledWith('issue-1', { title: 'Accepted title' })
  })

  it('preserves a newer selection draft when an older mutation reset arrives', async () => {
    const view = renderDetail({
      issue: makeIssue({ uid: 'issue-2', short_id: 'I-2', qualified_id: 'INBOX-2' }),
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Edit description' }))
    await fireEvent.input(screen.getByLabelText('Edit description'), {
      target: { value: 'Draft on the newer task' },
    })

    await view.rerender({ actionsDisabled: true, draftResetGeneration: 1 })
    await view.rerender({ actionsDisabled: false })

    expect(
      screen.getByRole<HTMLTextAreaElement>('textbox', { name: 'Edit description' }).value,
    ).toBe('Draft on the newer task')
  })

  it('shows each task only its own completion note', async () => {
    const drafts = new TaskDrafts()
    const note = (text: string) => ({
      text,
      reason: 'done',
      evidenceType: 'test',
      evidenceValue: '',
      targetIssue: '',
    })
    drafts.keepForm('note', 'issue-1', note('Note for the first task'))
    drafts.keepForm('note', 'issue-2', note('Note for the second task'))
    const view = renderDetail({ issue: makeIssue({ uid: 'issue-1' }), drafts })
    const field = () =>
      screen.getByRole<HTMLTextAreaElement>('textbox', { name: /Completion note/ })
    expect(field().value).toBe('Note for the first task')

    await view.rerender({ issue: makeIssue({ uid: 'issue-2' }) })

    expect(field().value).toBe('Note for the second task')
  })

  it('keeps the title and description drafts after authentication renews', async () => {
    const onEditIssue = vi.fn(async () => false)
    const view = renderDetail({
      issue: makeIssue({ content_revision: 1 }),
      draftFenceGeneration: 0,
      onEditIssue,
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Edit title' }))
    await fireEvent.input(screen.getByLabelText('Edit title'), {
      target: { value: 'Old authority title' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Edit description' }))
    await fireEvent.input(screen.getByLabelText('Edit description'), {
      target: { value: 'Old authority body' },
    })

    await view.rerender({ draftFenceGeneration: 1 })

    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Edit title' }).value).toBe(
      'Old authority title',
    )
    expect(editor()?.value).toBe('Old authority body')
    expect(screen.queryByText(/Someone changed this task/)).toBeNull()

    await view.rerender({ issue: makeIssue({ body: 'Theirs', content_revision: 2 }) })

    await view.rerender({ issue: makeIssue({ body: 'Theirs again', content_revision: 3 }) })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await settle()

    expect(onEditIssue).toHaveBeenLastCalledWith('issue-1', {
      body: 'Old authority body',
      expected_content_revision: 1,
    })
    expect(editor()?.value).toBe('Old authority body')
    expect(screen.getByText(/Someone changed this task/)).toBeTruthy()
  })

  it('moves the issue from its project property', async () => {
    const onMoveIssue = vi.fn(async () => true)
    renderDetail({ onMoveIssue })

    await fireEvent.click(screen.getByRole('button', { name: 'Project: Inbox' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Roadmap 1' }))

    expect(onMoveIssue).toHaveBeenCalledWith('project-2')
  })

  it('offers recurrence creation only on an open task without a rule', async () => {
    const view = renderDetail({ issue: makeIssue({ metadata: {} }), selectedRecurrences: [] })
    expect(screen.getByRole('button', { name: 'Repeats…' })).toBeTruthy()
    await view.rerender({ issue: makeIssue({ status: 'closed', metadata: {} }) })
    expect(screen.queryByRole('button', { name: 'Repeats…' })).toBeNull()
  })

  it.each([
    { schedule: { metadata: { scheduled_on: '2030-03-15' } }, start: '2030-03-15' },
    {
      schedule: {
        metadata: { scheduled_on: '2027-05-12T08:30[Asia/Tokyo]' },
        scheduled_on_date: '2027-05-11',
      },
      start: '2027-05-11',
    },
  ])('prefills a repeating task from the selected task for $start', async ({ schedule, start }) => {
    renderDetail({
      issue: makeIssue({
        owner: 'user-a',
        priority: 2,
        ...schedule,
      }),
      selectedRecurrences: [],
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Repeats…' }))
    const dialog = screen.getByRole('dialog')
    expect(
      within(dialog).getByRole('button', { name: `Start date: ${formatDay(start)}` }),
    ).toBeTruthy()
    expect(within(dialog).getByLabelText<HTMLInputElement>('Title').value).toBe('Ship the thing')
    expect(within(dialog).getByLabelText<HTMLTextAreaElement>('Body').value).toBe('Initial body')
    expect(within(dialog).getByLabelText<HTMLInputElement>('Owner').value).toBe('user-a')
    expect(within(dialog).getByRole('combobox', { name: 'Priority: P2' })).toBeTruthy()
    expect(within(dialog).getByLabelText<HTMLInputElement>('Labels').value).toBe('review')
    expect(within(dialog).getByLabelText<HTMLTextAreaElement>('Metadata').value).toBe('')
  })

  it('prefills only the checklist with every item unticked', async () => {
    const item = { id: 'build', text: 'Build', done: true }
    renderDetail({
      issue: makeIssue({ metadata: { checklist: [item], area: 'work' } }),
      selectedRecurrences: [],
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Repeats…' }))
    const dialog = screen.getByRole('dialog')
    const metadata = within(dialog).getByLabelText<HTMLTextAreaElement>('Metadata')
    expect(JSON.parse(metadata.value)).toEqual({ checklist: [{ ...item, done: false }] })
  })

  it('shows only the attached rule in the Repeats row', async () => {
    const recurrence = {
      id: 1,
      uid: 'rec-1',
      project_id: 1,
      rrule: 'FREQ=WEEKLY',
      dtstart: '2026-05-20',
      timezone: 'UTC',
      template_title: 'Weekly task',
      template_body: '',
      template_owner: '',
      template_labels: [],
      template_metadata: {},
      next_occurrence_key: '2026-05-27',
      last_materialized_uid: 'issue-1',
      author: 'user-a',
      revision: 1,
      created_at: '2026-05-15T12:00:00Z',
      updated_at: '2026-05-15T12:00:00Z',
    }
    const view = renderDetail({ selectedRecurrences: [recurrence] })
    expect(screen.queryByText('Repeats')).toBeNull()
    await view.rerender({ issue: makeIssue({ recurrence_id: 1 }) })
    expect(screen.getByText(/Weekly task/)).toBeTruthy()

    const stopped = 'Stopped. Reopen this task and mark it done to continue.'
    await view.rerender({
      issue: makeIssue({ recurrence_id: 1, status: 'closed', closed_reason: 'done' }),
    })
    expect(screen.queryByText(stopped)).toBeNull()
    await view.rerender({
      issue: makeIssue({ recurrence_id: 1, status: 'closed', closed_reason: 'wontfix' }),
    })
    expect(screen.getByText(stopped)).toBeTruthy()
  })

  it('closes a recurrence draft after authentication authority changes', async () => {
    const view = renderDetail({
      issue: makeIssue({ metadata: {} }),
      selectedRecurrences: [],
      draftFenceGeneration: 0,
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Repeats…' }))
    const recurrenceDialog = screen.getByRole('dialog')
    await fireEvent.input(within(recurrenceDialog).getByLabelText(/Title/i), {
      target: { value: 'Old authority recurrence' },
    })

    await view.rerender({ draftFenceGeneration: 1 })

    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('passes comments to the selected task', async () => {
    const onAddComment = vi.fn(async () => true)
    renderDetail({ onAddComment })
    await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))
    await fireEvent.input(screen.getByLabelText('Comment'), {
      target: { value: 'New comment' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))
    expect(onAddComment).toHaveBeenCalledWith('issue-1', 'New comment')
  })

  it('opens a related issue from the read view links', async () => {
    const onSelectIssue = vi.fn()
    renderDetail({
      onSelectIssue,
      issue: {
        ...makeIssue(),
        links: [
          {
            id: 9,
            project_id: 1,
            type: 'related',
            author: 'user-a',
            created_at: '2026-06-01T12:00:00Z',
            from: { uid: 'issue-1', short_id: 'I-1', qualified_id: 'INBOX-1', status: 'open' },
            to: { uid: 'issue-2', short_id: 'I-2', qualified_id: 'INBOX-2', status: 'closed' },
          },
        ],
      } as KataTaskDetail,
    })

    await fireEvent.click(screen.getByRole('button', { name: /^Related INBOX-2/ }))

    expect(onSelectIssue).toHaveBeenCalledWith({ uid: 'issue-2' })
  })

  it.each([false, true])(
    'opens the reachable graph for the selected task (read-only: %s)',
    async (actionsDisabled) => {
      const onOpenGraph = vi.fn()
      renderDetail({ onOpenGraph, actionsDisabled, authorityBlocked: false })

      await fireEvent.click(screen.getByRole('button', { name: 'Graph' }))

      expect(onOpenGraph).toHaveBeenCalledWith(expect.objectContaining({ uid: 'issue-1' }))
    },
  )

  it.each([{ actionsDisabled: true }, { authorityBlocked: true }])(
    'disables completion when authority is fenced',
    async (fence) => {
      renderDetail(fence)
      const action = screen.getByRole<HTMLButtonElement>('button', { name: 'Complete…' })
      expect(action.disabled).toBe(true)
      await fireEvent.click(action)
      expect(screen.queryByRole('dialog', { name: 'Complete task' })).toBeNull()
    },
  )
})

describe('comment evidence navigation', () => {
  afterEach(cleanup)
  it('keeps the return route available in the task view', async () => {
    const onSelectIssue = vi.fn()
    renderDetail({
      onSelectIssue,
      returnComment: { issueUID: 'source-issue', commentUID: 'original' },
    })
    const back = screen.getByRole('button', { name: 'Return to original comment' })
    await fireEvent.click(back)
    expect(onSelectIssue).toHaveBeenCalledWith({ uid: 'source-issue', commentUID: 'original' })
  })
})

it('disables attachment uploads with blocked authority or disabled actions', async () => {
  const view = renderDetail({
    authorityBlocked: true,
    attachmentsEnabled: true,
    onUploadAttachment: vi.fn(async () => {}),
  })
  expect(screen.getByRole('button', { name: 'Attach files' }).hasAttribute('disabled')).toBe(true)
  await view.rerender({ authorityBlocked: false, actionsDisabled: true })
  expect(screen.getByRole('button', { name: 'Attach files' }).hasAttribute('disabled')).toBe(true)
})

function deferred<T>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>((r) => (resolve = r))
  return { promise, resolve }
}

const taskA = (overrides: Partial<KataTaskDetail['issue']> = {}) =>
  makeIssue({ content_revision: 1, ...overrides })
const taskB = () => makeIssue({ uid: 'issue-2', id: 2, short_id: 'I-2', title: 'Second task' })
const settle = () => new Promise((resolve) => setTimeout(resolve))
const editor = () =>
  screen.queryByRole<HTMLTextAreaElement>('textbox', { name: 'Edit description' })
async function typeBody(value: string) {
  await fireEvent.click(screen.getByRole('button', { name: 'Edit description' }))
  await fireEvent.input(screen.getByLabelText('Edit description'), { target: { value } })
}

describe('IssueDetail drafts kept while away', () => {
  beforeEach(cleanup)
  afterEach(cleanup)

  it.each(['visiting another task', 'closing and reopening the task', 'a reload'])(
    'brings an unsaved description back after %s',
    async (how) => {
      const drafts = new TaskDrafts()
      const view = renderDetail({ issue: taskA(), drafts })
      await typeBody('Two paragraphs\n\nof text')
      if (how === 'visiting another task') {
        await view.rerender({ issue: taskB() })
        expect(editor()).toBeNull()
        await view.rerender({ issue: taskA() })
      } else {
        view.unmount()
        renderDetail({ issue: taskA(), drafts: how === 'a reload' ? new TaskDrafts() : drafts })
      }
      expect(editor()?.value).toBe('Two paragraphs\n\nof text')
    },
  )

  it('warns after a reload when the task changed meanwhile', async () => {
    const onEditIssue = vi.fn(async () => true)
    const first = renderDetail({ issue: taskA(), drafts: new TaskDrafts() })
    await typeBody('My edit')
    first.unmount()
    renderDetail({
      issue: taskA({ body: 'Someone else edited this', content_revision: 2 }),
      drafts: new TaskDrafts(),
      onEditIssue,
    })
    await settle()
    expect(editor()?.value).toBe('My edit')
    expect(screen.getAllByText(/Someone changed this task/).length).toBeGreaterThan(0)
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(onEditIssue).toHaveBeenLastCalledWith('issue-1', {
      body: 'My edit',
      expected_content_revision: 2,
    })
  })

  it('warns on returning to a draft when the task changed while it was away', async () => {
    const view = renderDetail({ issue: taskA(), drafts: new TaskDrafts() })
    await typeBody('My edit')
    await view.rerender({ issue: taskB() })
    await view.rerender({ issue: taskA({ body: 'Theirs', content_revision: 2 }) })
    await settle()
    expect(editor()?.value).toBe('My edit')
    expect(screen.getByText(/Someone changed this task/)).toBeTruthy()
  })

  it('drops a title that was saved although its reply was lost', async () => {
    const first = renderDetail({
      issue: taskA(),
      drafts: new TaskDrafts(),
      onEditIssue: async () => false,
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Edit title' }))
    await fireEvent.input(screen.getByLabelText('Edit title'), { target: { value: 'New title ' } })
    await fireEvent.keyDown(screen.getByLabelText('Edit title'), { key: 'Enter' })
    await settle()
    first.unmount()
    const drafts = new TaskDrafts()
    renderDetail({ issue: taskA({ title: 'New title', content_revision: 2 }), drafts })
    await settle()
    expect(screen.queryByRole('textbox', { name: 'Edit title' })).toBeNull()
    expect(drafts.form('title', 'issue-1')).toBeUndefined()
  })

  describe.each(['title', 'description'] as const)('an unsaved %s', (field) => {
    const name = `Edit ${field}`
    const input = () => screen.queryByRole<HTMLInputElement>('textbox', { name })
    const open = () => fireEvent.click(screen.getByRole('button', { name }))
    async function type(value: string) {
      await open()
      await fireEvent.input(input()!, { target: { value } })
    }

    it('stays closed but kept after Escape, across tasks and a reload', async () => {
      const drafts = new TaskDrafts()
      const view = renderDetail({ issue: taskA(), drafts })
      await type('Typed text')
      await fireEvent.keyDown(input()!, { key: 'Escape', keyCode: 229 })
      expect(input()?.value).toBe('Typed text')
      await fireEvent.keyDown(input()!, { key: 'Escape' })
      expect(input()).toBeNull()
      await open()
      expect(input()?.value).toBe('Typed text')

      await fireEvent.keyDown(input()!, { key: 'Escape' })
      await view.rerender({ issue: taskB() })
      await view.rerender({ issue: taskA() })
      expect(input()).toBeNull()
      view.unmount()
      renderDetail({ issue: taskA(), drafts: new TaskDrafts() })
      expect(input()).toBeNull()
      await open()
      expect(input()?.value).toBe('Typed text')
      await settle()
      expect(screen.queryByText(/while you were editing/)).toBeNull()
    })

    it('is thrown away only by Discard', async () => {
      const onEditIssue = vi.fn(async () => true)
      const view = renderDetail({ issue: taskA(), drafts: new TaskDrafts(), onEditIssue })
      await open()
      const saved = input()!.value
      expect(screen.queryByRole('button', { name: 'Discard' })).toBeNull()
      await fireEvent.input(input()!, { target: { value: 'Typed text' } })
      const discard = screen.getByRole('button', { name: 'Discard' })
      // Tab reaches the button by blurring the field.
      input()!.focus()
      discard.focus()
      await fireEvent.click(discard)
      expect(input()).toBeNull()
      expect(onEditIssue).not.toHaveBeenCalled()
      await open()
      expect(input()?.value).toBe(saved)
      view.unmount()
      renderDetail({ issue: taskA(), drafts: new TaskDrafts() })
      expect(input()).toBeNull()
    })

    it('warns on reopening when the task changed after Escape', async () => {
      const view = renderDetail({ issue: taskA(), drafts: new TaskDrafts() })
      await type('Typed text')
      await fireEvent.keyDown(input()!, { key: 'Escape' })
      const theirs = field === 'title' ? { title: 'Theirs' } : { body: 'Theirs' }
      await view.rerender({ issue: taskA({ ...theirs, content_revision: 2 }) })
      expect(input()).toBeNull()
      await open()
      await settle()
      expect(input()?.value).toBe('Typed text')
      expect(screen.getByText(/while you were editing/)).toBeTruthy()
    })

    it('ignores Escape while saving, wherever the focus went', async () => {
      const save = deferred<boolean>()
      const closeDrawer = vi.fn()
      const removeLayer = escapeLayer(closeDrawer)
      try {
        renderDetail({ issue: taskA(), drafts: new TaskDrafts(), onEditIssue: () => save.promise })
        await type('Typed text')
        await fireEvent.keyDown(input()!, { key: 'Enter', ctrlKey: field === 'description' })
        await fireEvent.keyDown(document.body, { key: 'Escape' })
        expect(input()?.value).toBe('Typed text')
        expect(closeDrawer).not.toHaveBeenCalled()
        save.resolve(false)
        await settle()
        await fireEvent.keyDown(document.body, { key: 'Escape' })
        expect(input()).toBeNull()
        expect(closeDrawer).not.toHaveBeenCalled()
        await fireEvent.keyDown(document.body, { key: 'Escape' })
        expect(closeDrawer).toHaveBeenCalledOnce()
      } finally {
        removeLayer()
      }
    })
  })

  it('closes an unchanged title when the user clicks elsewhere', async () => {
    const onEditIssue = vi.fn(async () => true)
    renderDetail({ issue: taskA(), drafts: new TaskDrafts(), onEditIssue })
    await fireEvent.click(screen.getByRole('button', { name: 'Edit title' }))
    await fireEvent.blur(screen.getByRole('textbox', { name: 'Edit title' }))
    expect(screen.queryByRole('textbox', { name: 'Edit title' })).toBeNull()
    expect(onEditIssue).not.toHaveBeenCalled()
  })

  it('keeps a description closed with Cancel', async () => {
    renderDetail({ issue: taskA(), drafts: new TaskDrafts() })
    await typeBody('Typed text')
    await fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(editor()).toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Edit description' }))
    expect(editor()?.value).toBe('Typed text')
  })

  it.each([
    { when: 'while the user is away', ok: true },
    { when: 'while the user is away', ok: false },
    { when: 'after the user returns', ok: true },
    { when: 'after the user returns', ok: false },
    { when: 'while the pane is unmounted', ok: false },
  ])('keeps only failed text when a save settles $when (saved: $ok)', async ({ when, ok }) => {
    const drafts = new TaskDrafts()
    const save = deferred<boolean>()
    const view = renderDetail({ issue: taskA(), drafts, onEditIssue: () => save.promise })
    await typeBody('Sending')
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    if (when === 'while the pane is unmounted') view.unmount()
    else await view.rerender({ issue: taskB() })
    if (when === 'after the user returns') {
      await view.rerender({ issue: taskA() })
      expect(editor()).toBeNull()
    }
    save.resolve(ok)
    await settle()
    if (when === 'while the user is away') {
      expect(screen.getByRole('button', { name: 'Edit description' })).toBeTruthy()
      await view.rerender({ issue: taskA() })
    }
    if (when === 'while the pane is unmounted') renderDetail({ issue: taskA(), drafts })
    if (ok) expect(editor()).toBeNull()
    else expect(editor()?.value).toBe('Sending')
  })

  it('does not bring back failed text the user has since replaced and saved', async () => {
    for (const stillEditing of [false, true]) {
      const drafts = new TaskDrafts()
      const first = deferred<boolean>()
      const second = deferred<boolean>()
      const onEditIssue = vi
        .fn()
        .mockReturnValueOnce(first.promise)
        .mockReturnValueOnce(second.promise)
      const view = renderDetail({ issue: taskA(), drafts, onEditIssue })
      await typeBody('Old failed text')
      await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
      await view.rerender({ issue: taskB() })
      await view.rerender({ issue: taskA() })
      await typeBody('Newer text')
      if (!stillEditing) {
        await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
        second.resolve(true)
        await settle()
      }
      first.resolve(false)
      await settle()
      if (stillEditing) await fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
      await view.rerender({ issue: taskB() })
      await view.rerender({ issue: taskA() })
      expect(editor()).toBeNull()
      cleanup()
    }
  })

  it.each(['before the user leaves', 'after the user returns'])(
    'warns about a conflict when a save fails %s, and saves against the refreshed revision',
    async (when) => {
      const drafts = new TaskDrafts()
      const save = deferred<boolean>()
      const onEditIssue = vi.fn(() => save.promise)
      const view = renderDetail({ issue: taskA(), drafts, onEditIssue })
      const theirs = () => taskA({ body: 'Theirs', content_revision: 2 })
      await typeBody('My version')
      await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
      if (when === 'before the user leaves') {
        await view.rerender({ issue: theirs() })
        save.resolve(false)
        await settle()
        expect(screen.getByText(/Someone changed this task/)).toBeTruthy()
      }
      await view.rerender({ issue: taskB() })
      await view.rerender({ issue: theirs() })
      if (when === 'after the user returns') {
        save.resolve(false)
        await settle()
      }
      expect(editor()?.value).toBe('My version')
      expect(screen.getByText(/Someone changed this task/)).toBeTruthy()
      await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
      expect(onEditIssue).toHaveBeenLastCalledWith('issue-1', {
        body: 'My version',
        expected_content_revision: 2,
      })
    },
  )

  it.each([
    {
      name: 'sends a revision and warns after a competing edit when text typed after a save returns',
      more: 'Saved text and more',
      refreshed: { body: 'Theirs', content_revision: 3 },
      warns: true,
    },
    {
      name: 'sends a revision without a warning when the refresh matches the saved text',
      more: 'Saved text and more',
      refreshed: { body: 'Saved text', content_revision: 2 },
      warns: false,
    },
    {
      name: 'does not return the saved text when the refresh has not advanced',
      more: undefined,
      refreshed: {},
      warns: false,
    },
  ])('$name', async ({ more, refreshed, warns }) => {
    const drafts = new TaskDrafts()
    const onEditIssue = vi.fn(async () => true)
    const view = renderDetail({ issue: taskA(), drafts, onEditIssue })
    await typeBody('Saved text')
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await settle()
    if (more) {
      await fireEvent.input(screen.getByLabelText('Edit description'), { target: { value: more } })
    }
    await view.rerender({ issue: taskB() })
    await view.rerender({ issue: taskA(refreshed) })
    if (!more) {
      expect(editor()).toBeNull()
      return
    }
    expect(Boolean(screen.queryByText(/Someone changed this task/))).toBe(warns)
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(onEditIssue).toHaveBeenLastCalledWith('issue-1', {
      body: more,
      expected_content_revision: refreshed.content_revision,
    })
  })

  it('keeps text typed after a save through the refresh', async () => {
    const open = renderDetail({ issue: taskA(), draftResetGeneration: 0 })
    await typeBody('Saved text')
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await settle()
    await fireEvent.input(screen.getByLabelText('Edit description'), {
      target: { value: 'Saved text and more' },
    })
    await open.rerender({
      issue: taskA({ body: 'Saved text', content_revision: 2 }),
      draftResetGeneration: 1,
    })
    expect(editor()?.value).toBe('Saved text and more')
  })

  it.each(['before', 'after'])(
    'keeps text canceled after a save and reopened %s the refresh',
    async (when) => {
      const view = renderDetail({ issue: taskA(), draftResetGeneration: 0 })
      await typeBody('Saved text')
      await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
      await settle()
      await fireEvent.input(screen.getByLabelText('Edit description'), {
        target: { value: 'Saved text and more' },
      })
      await fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
      const reopen = () => fireEvent.click(screen.getByRole('button', { name: 'Edit description' }))
      if (when === 'before') {
        await reopen()
        await settle()
        expect(editor()?.value).toBe('Saved text and more')
        expect(screen.queryByText(/while you were editing/)).toBeNull()
      }
      await view.rerender({
        issue: taskA({ body: 'Saved text', content_revision: 2 }),
        draftResetGeneration: 1,
      })
      if (when === 'after') await reopen()
      await settle()
      expect(editor()?.value).toBe('Saved text and more')
      expect(screen.queryByText(/while you were editing/)).toBeNull()
    },
  )
})
