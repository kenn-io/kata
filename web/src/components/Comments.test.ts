import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'

import type { UIIssueReference } from '../lib/api/generated'
import type { KataTaskDetail } from '../lib/kata/types'
import Comments from './Comments.svelte'

type Reference = UIIssueReference

describe('Comments', () => {
  afterEach(cleanup)

  it('shows creation contribution after an edit without displaying the routing teammate', async () => {
    const model = issue()
    Object.assign(model.comments[0]!, {
      teammate: 'route',
      attributed_teammate: 'writer',
      edited_at: '2026-08-02T12:00:00Z',
    })
    renderComments({ issue: model })
    await waitFor(() => expect(screen.getByText('user-a / writer')).toBeTruthy())
    expect(screen.queryByText('user-a / route')).toBeNull()
  })

  it('does not fall back to routing when retained display is explicitly empty', () => {
    const model = issue()
    Object.assign(model.comments[0]!, { teammate: 'route', attributed_teammate: '' })
    renderComments({ issue: model })
    expect(screen.queryByText('user-a / route')).toBeNull()
  })

  it('explains the evidence limit for a confirmation reply', async () => {
    renderComments({ initialReply: { replyTo: 'target-one', kind: 'confirm', force: false } })
    await fireEvent.input(screen.getByLabelText('Reply evidence'), {
      target: { value: 'Too short' },
    })
    expect(
      screen.getByText('Confirm and refute replies need at least 40 characters of evidence. 9/40'),
    ).toBeTruthy()
    expect(
      (screen.getByRole('button', { name: 'Add comment' }) as HTMLButtonElement).disabled,
    ).toBe(true)
  })

  it('submits comments and preserves an uncertain draft until accepted authority replaces it', async () => {
    const onAddComment = vi.fn(async () => false)
    const view = renderComments({ onAddComment, draftResetGeneration: 0 })

    await fireEvent.input(screen.getByLabelText('Comment'), {
      target: { value: 'Keep this reply' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))

    expect(onAddComment).toHaveBeenCalledWith('issue-1', 'Keep this reply')
    expect((screen.getByLabelText('Comment') as HTMLTextAreaElement).value).toBe('Keep this reply')

    await view.rerender({
      onAddComment: vi.fn(async () => true),
      draftResetGeneration: 1,
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))
    expect((screen.getByLabelText('Comment') as HTMLTextAreaElement).value).toBe('Keep this reply')

    await view.rerender({ draftResetGeneration: 2 })
    expect((screen.getByLabelText('Comment') as HTMLTextAreaElement).value).toBe('')
  })

  it('fences an old-authority draft until the user edits it under current authority', async () => {
    const onAddComment = vi.fn(async () => true)
    const view = renderComments({ onAddComment, draftFenceGeneration: 0 })

    const composer = screen.getByLabelText('Comment') as HTMLTextAreaElement
    await fireEvent.input(composer, { target: { value: 'Old authority draft' } })
    await view.rerender({ draftFenceGeneration: 1 })

    expect(
      (screen.getByRole('button', { name: 'Add comment' }) as HTMLButtonElement).disabled,
    ).toBe(true)

    await fireEvent.input(composer, { target: { value: 'Old authority draft, reviewed' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))

    expect(onAddComment).toHaveBeenCalledWith('issue-1', 'Old authority draft, reviewed')
  })

  it('does not accept draft edits made while replacement authority is pending', async () => {
    const view = renderComments({ draftFenceGeneration: 0 })
    const composer = screen.getByLabelText('Comment') as HTMLTextAreaElement

    await fireEvent.input(composer, { target: { value: 'Old authority draft' } })
    await view.rerender({ actionsDisabled: true, draftFenceGeneration: 1 })
    await fireEvent.input(composer, { target: { value: 'Edited during renewal' } })
    await view.rerender({ actionsDisabled: false })

    expect(
      (screen.getByRole('button', { name: 'Add comment' }) as HTMLButtonElement).disabled,
    ).toBe(true)
  })

  it('inserts short references and qualifies duplicate names', async () => {
    const searchReferences = vi.fn(
      async (): Promise<Reference[]> => [
        reference({ uid: 'issue-a', project_name: 'example-project' }),
        reference({
          uid: 'issue-b',
          project_uid: 'project-b',
          project_name: 'example-workspace',
          title: 'Second shared issue',
        }),
      ],
    )
    renderComments({ searchReferences })

    const composer = screen.getByLabelText('Comment') as HTMLTextAreaElement
    await fireEvent.input(composer, { target: { value: 'see #shared' } })
    await waitFor(() =>
      expect(screen.getByRole('listbox', { name: 'Insert reference' })).not.toBeNull(),
    )
    await fireEvent.keyDown(composer, { key: 'Enter' })

    await waitFor(() => expect(composer.value).toBe('see #example-project#shared-1 '))
    expect(searchReferences).toHaveBeenCalledWith('shared')
  })

  it('renders accepted comments newest first', async () => {
    const task = issue()
    task.comments[0]!.uid = 'comment-one'
    task.comments[0]!.handle = 'c:abc123'
    task.comments[0]!.teammate = 'worker-a'
    task.comments[1]!.uid = 'comment-two'
    task.comments[1]!.handle = 'c:def456'
    renderComments({ issue: task, selfActor: 'user-a' })

    const comments = screen.getAllByRole('article')
    await waitFor(() => expect(comments[0]?.textContent).toContain('Newest comment'))
    expect(comments[1]?.textContent).toContain('First comment')
    expect(comments[0]?.textContent).toContain('c:def456')
    expect(comments[1]?.textContent).toContain('c:abc123')
    expect(comments[1]?.textContent).toContain('You / worker-a')
  })

  it('keeps a reply draft on its target until the draft is cleared', async () => {
    const task = issue()
    task.comments[0]!.uid = 'comment-one'
    task.comments[0]!.handle = 'c:first'
    task.comments[1]!.uid = 'comment-two'
    task.comments[1]!.handle = 'c:second'
    renderComments({ issue: task })
    const first = (await screen.findByText('First comment')).closest('article')!
    const second = (await screen.findByText('Newest comment')).closest('article')!
    await fireEvent.click(within(first).getByRole('button', { name: 'Reply' }))
    await fireEvent.input(within(first).getByLabelText('Reply evidence'), {
      target: { value: 'For first' },
    })
    expect(
      (within(second).getByRole('button', { name: 'Reply' }) as HTMLButtonElement).disabled,
    ).toBe(true)
    expect((within(first).getByLabelText('Reply evidence') as HTMLTextAreaElement).value).toBe(
      'For first',
    )
    await fireEvent.input(within(first).getByLabelText('Reply evidence'), { target: { value: '' } })
    await fireEvent.click(within(second).getByRole('button', { name: 'Reply' }))
    expect((within(second).getByLabelText('Reply evidence') as HTMLTextAreaElement).value).toBe('')
  })

  it('shows a federated author by name', () => {
    const id = '11111111-1111-4111-8111-111111111111'
    const detail = issue()
    detail.comments = [
      {
        id: 3,
        issue_id: 1,
        author: `Ana [member:${id}; enrollment:${id}]`,
        teammate: 'worker',
        body: 'Federated comment',
        created_at: '2026-08-01T13:00:00Z',
      },
    ]
    renderComments({ issue: detail })

    const comment = screen.getByRole('article')
    expect(comment.querySelector('.author')?.textContent).toBe('Ana / worker')
    expect(comment.textContent).not.toContain('member:')
  })

  it('offers force only for the draft that received a duplicate refusal', async () => {
    const onAddComment = vi.fn(async () => false)
    const initialReply = { replyTo: 'target-one', kind: 'reply' as const, force: false }
    const view = renderComments({ initialReply, onAddComment })
    await fireEvent.input(screen.getByLabelText('Reply evidence'), {
      target: { value: 'First response' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))
    await view.rerender({ commentError: 'duplicate_reply: a reply of this kind already exists' })
    expect(screen.getByRole('button', { name: 'Send another reply' })).toBeTruthy()

    const other = issue()
    other.issue.uid = 'issue-two'
    await view.rerender({
      issue: other,
      initialReply: { ...initialReply, replyTo: 'target-two' },
    })
    expect(screen.queryByRole('button', { name: 'Send another reply' })).toBeNull()

    await fireEvent.input(screen.getByLabelText('Reply evidence'), {
      target: { value: 'Second response' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))
    expect(await screen.findByRole('button', { name: 'Send another reply' })).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: 'Send another reply' }))
    expect(onAddComment.mock.calls.at(-1)).toEqual([
      'issue-two',
      'Second response',
      { replyTo: 'target-two', kind: 'reply', force: true },
    ])
    await fireEvent.input(screen.getByLabelText('Reply evidence'), {
      target: { value: 'Changed response' },
    })
    expect(screen.queryByRole('button', { name: 'Send another reply' })).toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))
    expect(onAddComment.mock.calls.at(-1)).toEqual([
      'issue-two',
      'Changed response',
      { replyTo: 'target-two', kind: 'reply', force: false },
    ])
  })
})

function renderComments(overrides: Record<string, unknown> = {}) {
  return render(Comments, {
    props: {
      issue: issue(),
      searchReferences: vi.fn(async () => []),
      actionsDisabled: false,
      draftResetGeneration: 0,
      onAddComment: vi.fn(async () => true),
      ...overrides,
    },
  })
}

function issue(): KataTaskDetail {
  return {
    issue: {
      id: 1,
      uid: 'issue-1',
      project_id: 1,
      project_uid: 'project-1',
      project_name: 'example-project',
      short_id: 'example-1',
      qualified_id: 'example-project#example-1',
      title: 'Example issue',
      body: 'Body',
      status: 'open',
      metadata: {},
      revision: 1,
      author: 'user-a',
      created_at: '2026-08-01T12:00:00Z',
      updated_at: '2026-08-01T12:00:00Z',
    },
    comments: [
      {
        id: 1,
        issue_id: 1,
        author: 'user-a',
        body: 'First comment',
        created_at: '2026-08-01T12:30:00Z',
      },
      {
        id: 2,
        issue_id: 1,
        author: 'user-a',
        body: 'Newest comment',
        created_at: '2026-08-01T12:45:00Z',
      },
    ],
    labels: [],
    links: [],
  }
}

function reference(overrides: Partial<Reference> = {}): Reference {
  return {
    uid: 'issue-a',
    project_uid: 'project-a',
    project_name: 'example-project',
    short_id: 'shared-1',
    qualified_id: 'example-project#shared-1',
    title: 'Shared issue',
    status: 'open',
    ...overrides,
  }
}

describe('comment evidence navigation', () => {
  afterEach(cleanup)
  it('focuses a selected editor comment after its destination data arrives without stealing later focus', async () => {
    const model = issue()
    model.comments = []
    const view = renderComments({ issue: model, selectedCommentUID: 'destination' })
    await view.rerender({
      issue: {
        ...model,
        comments: [
          {
            id: 1,
            uid: 'destination',
            issue_id: 1,
            author: 'worker',
            body: 'Evidence',
            created_at: '2030-01-01T00:00:00Z',
          },
        ],
      },
      selectedCommentUID: 'destination',
    })
    const row = view.container.querySelector('[data-comment-uid="destination"]') as HTMLElement
    await waitFor(() => expect(document.activeElement).toBe(row))
    const composer = screen.getByLabelText('Comment') as HTMLTextAreaElement
    composer.focus()
    await view.rerender({
      issue: {
        ...model,
        comments: [
          {
            id: 1,
            uid: 'destination',
            issue_id: 1,
            author: 'worker',
            body: 'Updated evidence',
            created_at: '2030-01-01T00:00:00Z',
          },
        ],
      },
      selectedCommentUID: 'destination',
    })
    expect(document.activeElement).toBe(composer)
  })
})
