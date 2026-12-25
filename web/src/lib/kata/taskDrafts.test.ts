import { describe, expect, it } from 'vitest'
import { Drafts, draftKey } from '@kenn-io/kit-ui'
import { encodeComment, TaskDrafts } from './taskDrafts'

const scope = () => ['daemon']
const login = () => 'login'
const take = () => false

describe('task draft storage', () => {
  it.each(['{', 'null'])('completes a save with an unreadable stored draft: %s', (raw) => {
    const drafts = new TaskDrafts(scope, login)
    const token = {}
    drafts.comments.park('task', { text: 'reply' }, token)
    new Drafts('kata-task-1', { storage: 'session' }).set(
      draftKey('daemon', 'login', 'comment', 'task'),
      raw,
    )
    expect(() => drafts.comments.settle('task', token, true)).not.toThrow()
  })

  it('keeps body drafts and marks comment drafts stale across a reload after renewal', () => {
    const drafts = new TaskDrafts(scope, login)
    drafts.sync('body', 'task', {
      text: 'edit',
      start: 'old',
      titleStart: 'title',
      conflict: false,
    })
    drafts.sync('comment', 'task', encodeComment({ text: 'reply', fence: 1 }, 1))
    drafts.renewed()
    const reloaded = new TaskDrafts(scope, login)
    expect(reloaded.bodies.take('task', take)?.text).toBe('edit')
    expect(reloaded.comments.take('task', take)).toMatchObject({ text: 'reply', fence: -1 })
    drafts.sync('body', 'new-task', {
      text: 'new body',
      start: '',
      titleStart: '',
      conflict: false,
    })
    drafts.sync('comment', 'new-task', encodeComment({ text: 'new comment', fence: 0 }, 0))
    const current = new TaskDrafts(scope, login)
    expect(current.bodies.take('new-task', take)?.text).toBe('new body')
    expect(current.comments.take('new-task', take)).toMatchObject({
      text: 'new comment',
      fence: undefined,
    })
  })

  it.each([
    {
      kind: 'body' as const,
      value: { text: 'edit', start: 5, titleStart: 'title', revision: 1, conflict: false },
    },
    {
      kind: 'body' as const,
      value: { text: 'edit', start: 'old', titleStart: 5, revision: 1, conflict: false },
    },
    {
      kind: 'body' as const,
      value: { text: 'edit', start: 'old', titleStart: 'title', revision: 'bad', conflict: false },
    },
    {
      kind: 'body' as const,
      value: { text: 'edit', start: 'old', titleStart: 'title', revision: 1, conflict: 'bad' },
    },
    { kind: 'comment' as const, value: { text: 'reply', reply: 'bad' } },
    { kind: 'comment' as const, value: { text: 42 } },
  ])('rejects invalid stored $kind draft: $value', ({ kind, value }) => {
    const store = new TaskDrafts(scope, login)
    store.sync(kind, 'task', value)
    const reloaded = new TaskDrafts(scope, login)
    expect(
      (kind === 'body' ? reloaded.bodies : reloaded.comments).take('task', take),
    ).toBeUndefined()
  })

  it('restores text and edit metadata, and fences another login', () => {
    const first = new TaskDrafts(scope, login)
    first.sync('body', 'task', {
      text: 'edit',
      start: 'old',
      titleStart: 'title',
      revision: 2,
      conflict: false,
    })
    expect(localStorage.length).toBe(0)
    const restored = new TaskDrafts(scope, login).bodies.take('task', take)
    expect(restored).toMatchObject({ text: 'edit', start: 'old', revision: 2 })
    expect(new TaskDrafts(scope, () => 'other').bodies.take('task', take)).toBeUndefined()
  })

  it('keeps a draft when another owner reads and discards the same task', () => {
    const first = new TaskDrafts(scope, login)
    first.sync('body', 'task', { text: 'edit', start: 'old', titleStart: 'title', conflict: false })
    const other = new TaskDrafts(scope, () => 'other')
    expect(other.bodies.take('task', take)).toBeUndefined()
    other.sync('body', 'task', undefined)
    expect(new TaskDrafts(scope, login).bodies.take('task', take)?.text).toBe('edit')
  })

  it('restores comment metadata and preserves the stale flag', () => {
    const first = new TaskDrafts(scope, login)
    const reply = { replyTo: 'c:1', kind: 'confirm' as const, force: true }
    first.sync('comment', 'stale', encodeComment({ text: 'reply', fence: 1 }, 2))
    first.sync('comment', 'current', encodeComment({ text: 'reply', reply, fence: 1 }, 1))
    const reloaded = new TaskDrafts(scope, login)
    expect(reloaded.comments.take('stale', take)).toMatchObject({ text: 'reply', fence: -1 })
    expect(reloaded.comments.take('current', take)).toMatchObject({
      text: 'reply',
      reply,
      fence: undefined,
    })
  })

  it.each([false, true])('keeps a parked draft until its write settles (saved: %s)', (ok) => {
    const first = new TaskDrafts(scope, login)
    const token = {}
    const draft = { text: 'reply', fence: 1 }
    first.sync('comment', 'task', encodeComment(draft, 1))
    first.comments.park('task', draft, token)
    expect(first.comments.take('task', take)).toBeUndefined()
    first.sync('comment', 'task', undefined)
    expect(new TaskDrafts(scope, login).comments.take('task', take)?.text).toBe('reply')
    first.comments.settle('task', token, ok)
    if (ok) {
      expect(new TaskDrafts(scope, login).comments.take('task', take)).toBeUndefined()
    } else {
      expect(first.comments.take('task', take)?.text).toBe('reply')
      expect(new TaskDrafts(scope, login).comments.take('task', take)?.text).toBe('reply')
    }
  })
})
