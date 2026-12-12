import { describe, expect, it } from 'vitest'
import { encodeComment, TaskDrafts } from './taskDrafts'

const scope = () => ['daemon']
const login = () => 'login'
const take = () => false

describe('task draft storage', () => {
  it('fences drafts on another server when shared credentials renew', () => {
    let server = 'first'
    const drafts = new TaskDrafts(() => [server], login)
    drafts.sync('body', 'task', { text: 'edit', start: 'old', titleStart: 'title', conflict: false })
    drafts.sync('comment', 'task', encodeComment({ text: 'reply', fence: 1 }, 1))
    server = 'second'
    drafts.renewed()
    server = 'first'
    const reloaded = new TaskDrafts(() => [server], login)
    expect(reloaded.bodies.take('task', take)).toBeUndefined()
    expect(reloaded.comments.take('task', take)).toMatchObject({ text: 'reply', fence: -1 })
  })

  it('keeps renewal across reload for stored drafts', () => {
    const first = new TaskDrafts(scope, login)
    first.sync('body', 'task', { text: 'edit', start: 'old', titleStart: 'title', conflict: false })
    first.sync('comment', 'task', encodeComment({ text: 'reply', fence: 1 }, 1))
    first.renewed()
    const reloaded = new TaskDrafts(scope, login)
    expect(reloaded.bodies.take('task', take)).toBeUndefined()
    expect(reloaded.comments.take('task', take)).toMatchObject({ text: 'reply', fence: -1 })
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
      fromWrite: false,
    })
    const restored = new TaskDrafts(scope, login).bodies.take('task', take)
    expect(restored).toMatchObject({ text: 'edit', start: 'old', revision: 2, fromWrite: true })
    expect(new TaskDrafts(scope, () => 'other').bodies.take('task', take)).toBeUndefined()
  })

  it('keeps duplicated tabs independent after copying their session storage', () => {
    const original = window.sessionStorage
    const first = new TaskDrafts(scope, login)
    first.sync('comment', 'task', encodeComment({ text: 'original', fence: 1 }, 1))
    const copied = new Map<string, string>()
    for (let i = 0; i < original.length; i++) {
      const key = original.key(i)!
      copied.set(key, original.getItem(key)!)
    }
    const duplicate: Storage = {
      get length() {
        return copied.size
      },
      clear: () => copied.clear(),
      getItem: (key) => copied.get(key) ?? null,
      key: (index) => [...copied.keys()][index] ?? null,
      removeItem: (key) => {
        copied.delete(key)
      },
      setItem: (key, value) => {
        copied.set(key, value)
      },
    }
    Object.defineProperty(window, 'sessionStorage', { configurable: true, value: duplicate })
    try {
      expect(new TaskDrafts(scope, login).comments.take('task', take)?.text).toBe('original')
      new TaskDrafts(scope, login).sync(
        'comment',
        'task',
        encodeComment({ text: 'duplicate', fence: 1 }, 1),
      )
      expect(new TaskDrafts(scope, login).comments.take('task', take)?.text).toBe('duplicate')
    } finally {
      Object.defineProperty(window, 'sessionStorage', { configurable: true, value: original })
    }
    expect(new TaskDrafts(scope, login).comments.take('task', take)?.text).toBe('original')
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

  it('keeps stored text while its write is pending', () => {
    const first = new TaskDrafts(scope, login)
    const token = {}
    const draft = { text: 'reply', fence: 1 }
    first.sync('comment', 'task', encodeComment(draft, 1))
    first.comments.park('task', draft, token)
    expect(first.comments.take('task', take)).toBeUndefined()
    first.sync('comment', 'task', undefined)
    expect(new TaskDrafts(scope, login).comments.take('task', take)?.text).toBe('reply')
    first.comments.settle('task', token, false)
    expect(first.comments.take('task', take)?.text).toBe('reply')
    expect(new TaskDrafts(scope, login).comments.take('task', take)?.text).toBe('reply')
  })
  it('removes a successfully saved parked draft', () => {
    const first = new TaskDrafts(scope, login)
    const token = {}
    const draft = { text: 'reply', fence: 1 }
    first.sync('comment', 'task', encodeComment(draft, 1))
    first.comments.park('task', draft, token)
    first.comments.settle('task', token, true)
    expect(new TaskDrafts(scope, login).comments.take('task', take)).toBeUndefined()
  })
})
