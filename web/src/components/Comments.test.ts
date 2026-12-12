import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'

import type { UIIssueReference } from '../lib/api/generated'
import type { KataTaskDetail } from '../lib/kata/types'
import { TaskDrafts } from '../lib/kata/taskDrafts'
import Comments from './Comments.svelte'

type Reference = UIIssueReference

function deferred<T>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>((r) => (resolve = r))
  return { promise, resolve }
}

describe('Comments', () => {
  afterEach(cleanup)

  it('shows retained contributors and suppresses empty routing fallback', () => {
    const model = issue()
    Object.assign(model.comments[0]!, { teammate: 'route', attributed_teammate: 'writer' })
    model.comments = [
      model.comments[0]!,
      { ...model.comments[0]!, id: 999, uid: 'comment-999', attributed_teammate: '' },
    ]
    renderComments({ issue: model })
    expect(screen.getByText('user-a / writer')).toBeTruthy()
    expect(screen.getByText('user-a')).toBeTruthy()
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
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Add comment' }).disabled).toBe(
      true,
    )
  })

  it('submits comments and preserves an uncertain draft until accepted authority replaces it', async () => {
    const onAddComment = vi.fn(async () => false)
    const view = renderComments({ onAddComment, draftResetGeneration: 0 })

    await fireEvent.input(screen.getByLabelText('Comment'), {
      target: { value: 'Keep this reply' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))

    expect(onAddComment).toHaveBeenCalledWith('issue-1', 'Keep this reply')
    expect(screen.getByLabelText<HTMLTextAreaElement>('Comment').value).toBe('Keep this reply')

    await view.rerender({
      onAddComment: vi.fn(async () => true),
      draftResetGeneration: 1,
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))
    expect(screen.getByLabelText<HTMLTextAreaElement>('Comment').value).toBe('Keep this reply')

    await view.rerender({ draftResetGeneration: 2 })
    expect(screen.getByLabelText<HTMLTextAreaElement>('Comment').value).toBe('')
  })

  it('fences an old-authority draft until the user edits it under current authority', async () => {
    const onAddComment = vi.fn(async () => true)
    const view = renderComments({ onAddComment, draftFenceGeneration: 0 })

    const composer = screen.getByLabelText<HTMLTextAreaElement>('Comment')
    await fireEvent.input(composer, { target: { value: 'Old authority draft' } })
    await view.rerender({ draftFenceGeneration: 1 })

    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Add comment' }).disabled).toBe(
      true,
    )

    await fireEvent.input(composer, { target: { value: 'Old authority draft, reviewed' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))

    expect(onAddComment).toHaveBeenCalledWith('issue-1', 'Old authority draft, reviewed')
  })

  it('does not accept draft edits made while replacement authority is pending', async () => {
    const view = renderComments({ draftFenceGeneration: 0 })
    const composer = screen.getByLabelText<HTMLTextAreaElement>('Comment')

    await fireEvent.input(composer, { target: { value: 'Old authority draft' } })
    await view.rerender({ actionsDisabled: true, draftFenceGeneration: 1 })
    await fireEvent.input(composer, { target: { value: 'Edited during renewal' } })
    await view.rerender({ actionsDisabled: false })

    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Add comment' }).disabled).toBe(
      true,
    )
  })

  describe('drafts kept while away', () => {
    const composer = () => screen.getByLabelText<HTMLTextAreaElement>('Comment')

    it('keeps the reply target and kind', async () => {
      const drafts = new TaskDrafts()
      const first = renderComments({
        drafts,
        initialReply: { replyTo: 'target-one', kind: 'confirm', force: false },
      })
      await fireEvent.input(screen.getByLabelText('Reply evidence'), {
        target: { value: 'Evidence typed for the confirmation' },
      })
      first.unmount()
      renderComments({ drafts })
      expect(screen.getByLabelText<HTMLTextAreaElement>('Reply evidence').value).toBe(
        'Evidence typed for the confirmation',
      )
      expect(
        screen.getByRole('radio', { name: 'Confirm, with evidence' }).getAttribute('aria-checked'),
      ).toBe('true')
    })

    it('restores the text and reply target after a reload', async () => {
      const first = renderComments({
        drafts: new TaskDrafts(),
        initialReply: { replyTo: 'target-one', kind: 'confirm', force: false },
      })
      await fireEvent.input(screen.getByLabelText('Reply evidence'), {
        target: { value: 'Evidence typed before the reload' },
      })
      first.unmount()
      renderComments({ drafts: new TaskDrafts() })
      expect(screen.getByLabelText<HTMLTextAreaElement>('Reply evidence').value).toBe(
        'Evidence typed before the reload',
      )
      expect(
        screen.getByRole('radio', { name: 'Confirm, with evidence' }).getAttribute('aria-checked'),
      ).toBe('true')
    })

    it('stays unpostable after a reload when the text predates a renewal', async () => {
      const view = renderComments({ drafts: new TaskDrafts(), draftFenceGeneration: 1 })
      await fireEvent.input(composer(), { target: { value: 'Old authority draft' } })
      await view.rerender({ draftFenceGeneration: 2 })
      view.unmount()
      renderComments({ drafts: new TaskDrafts(), draftFenceGeneration: 2 })
      expect(composer().value).toBe('Old authority draft')
      expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Add comment' }).disabled).toBe(
        true,
      )
    })

    it('forgets the stored text once the post succeeds or the composer is emptied', async () => {
      const view = renderComments({ drafts: new TaskDrafts() })
      await fireEvent.input(composer(), { target: { value: 'Sent text' } })
      await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))
      await new Promise((resolve) => setTimeout(resolve))
      view.unmount()
      renderComments({ drafts: new TaskDrafts() })
      expect(composer().value).toBe('')
      await fireEvent.input(composer(), { target: { value: 'Typed, then cleared' } })
      await fireEvent.input(composer(), { target: { value: '' } })
      cleanup()
      renderComments({ drafts: new TaskDrafts() })
      expect(composer().value).toBe('')
    })

    it('keeps the stored text when a post fails after leaving and returning', async () => {
      const drafts = new TaskDrafts()
      const post = deferred<boolean>()
      const first = renderComments({ drafts, onAddComment: () => post.promise })
      await fireEvent.input(composer(), { target: { value: 'Text in flight' } })
      await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))
      first.unmount()
      renderComments({ drafts }).unmount()
      post.resolve(false)
      await new Promise((resolve) => setTimeout(resolve))
      renderComments({ drafts: new TaskDrafts() })
      expect(composer().value).toBe('Text in flight')
    })

    it('stays unpostable when the session renewed while the user was away', async () => {
      const drafts = new TaskDrafts()
      const first = renderComments({ drafts, draftFenceGeneration: 1 })
      await fireEvent.input(composer(), { target: { value: 'Old authority draft' } })
      first.unmount()
      const submit = () => screen.getByRole<HTMLButtonElement>('button', { name: 'Add comment' })
      const second = renderComments({ drafts, draftFenceGeneration: 1 })
      expect(submit().disabled).toBe(false)
      second.unmount()
      renderComments({ drafts, draftFenceGeneration: 2 })
      expect(composer().value).toBe('Old authority draft')
      expect(submit().disabled).toBe(true)
    })

    it.each(['after the post succeeds', 'while the post runs'])(
      'shows an empty composer when the user leaves %s',
      async (when) => {
        const drafts = new TaskDrafts()
        const post = deferred<boolean>()
        if (when === 'after the post succeeds') post.resolve(true)
        const first = renderComments({ drafts, onAddComment: () => post.promise })
        await fireEvent.input(composer(), { target: { value: 'Posted text' } })
        await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))
        first.unmount()
        renderComments({ drafts })
        expect(composer().value).toBe('')
        post.resolve(true)
        await new Promise((resolve) => setTimeout(resolve))
        expect(composer().value).toBe('')
      },
    )

    it.each(['a remount', 'the refresh'])(
      'keeps a comment retyped to match the posted one through %s',
      async (how) => {
        const drafts = new TaskDrafts()
        const view = renderComments({ drafts, draftResetGeneration: 0 })
        await fireEvent.input(composer(), { target: { value: 'Same text' } })
        await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))
        await fireEvent.input(composer(), { target: { value: '' } })
        await fireEvent.input(composer(), { target: { value: 'Same text' } })
        if (how === 'a remount') {
          view.unmount()
          renderComments({ drafts })
        } else {
          await view.rerender({ draftResetGeneration: 1 })
        }
        expect(composer().value).toBe('Same text')
      },
    )

    describe('a refused duplicate reply', () => {
      const evidence = 'Evidence that is long enough to post for this refutation'
      const duplicate = 'duplicate_reply'
      const reply = { replyTo: 'target-one', kind: 'refute', force: false }
      const start = async (drafts: TaskDrafts, post: Promise<boolean>) => {
        const first = renderComments({
          drafts,
          onAddComment: () => post,
          initialReply: reply,
          commentError: duplicate,
        })
        await fireEvent.input(screen.getByLabelText('Reply evidence'), {
          target: { value: evidence },
        })
        await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))
        return first
      }

      it.each(['before the refusal', 'after the refusal', 'having left after the refusal'])(
        'returns the text and offers another reply when the user returns %s',
        async (when) => {
          const drafts = new TaskDrafts()
          const post = deferred<boolean>()
          const first = await start(drafts, post.promise)
          if (when === 'having left after the refusal') {
            post.resolve(false)
            await waitFor(() =>
              expect(screen.getByRole('button', { name: 'Send another reply' })).toBeTruthy(),
            )
          }
          first.unmount()
          if (when === 'before the refusal') {
            renderComments({ drafts, commentError: duplicate })
            expect(composer().value).toBe('')
          }
          post.resolve(false)
          await new Promise((resolve) => setTimeout(resolve))
          if (when !== 'before the refusal') renderComments({ drafts, commentError: duplicate })
          expect(screen.getByLabelText<HTMLTextAreaElement>('Reply evidence').value).toBe(evidence)
          expect(screen.getByRole('button', { name: 'Send another reply' })).toBeTruthy()
        },
      )
    })

    it('lets a new reply intent replace a restored draft', async () => {
      const drafts = new TaskDrafts()
      const first = renderComments({
        drafts,
        initialReply: { replyTo: 'target-one', kind: 'refute', force: false },
      })
      await fireEvent.input(screen.getByLabelText('Reply evidence'), {
        target: { value: 'Unsent evidence' },
      })
      first.unmount()
      renderComments({
        drafts,
        initialReply: { replyTo: 'target-two', kind: 'confirm', force: false },
      })
      expect(screen.getByLabelText<HTMLTextAreaElement>('Reply evidence').value).toBe(
        'Unsent evidence',
      )
      expect(
        screen.getByRole('radio', { name: 'Confirm, with evidence' }).getAttribute('aria-checked'),
      ).toBe('true')
    })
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

    const composer = screen.getByLabelText<HTMLTextAreaElement>('Comment')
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
    expect(within(second).getByRole<HTMLButtonElement>('button', { name: 'Reply' }).disabled).toBe(
      true,
    )
    expect(within(first).getByLabelText<HTMLTextAreaElement>('Reply evidence').value).toBe(
      'For first',
    )
    await fireEvent.input(within(first).getByLabelText('Reply evidence'), {
      target: { value: '' },
    })
    await fireEvent.click(within(second).getByRole('button', { name: 'Reply' }))
    expect(within(second).getByLabelText<HTMLTextAreaElement>('Reply evidence').value).toBe('')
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
      drafts: new TaskDrafts(),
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
    const composer = screen.getByLabelText<HTMLTextAreaElement>('Comment')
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
