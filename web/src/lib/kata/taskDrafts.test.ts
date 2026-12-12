import { beforeEach, describe, expect, it } from 'vitest'
import { encodeBody, encodeComment, TaskDrafts } from './taskDrafts'

const scope = () => ['daemon']
const login = () => 'login'
const take = () => false

describe('task draft storage', () => {
  beforeEach(() => {
    localStorage.clear()
    sessionStorage.clear()
  })

  it('restores text and edit metadata, and fences another login', () => {
    const first = new TaskDrafts(scope, login)
    first.sync(
      'body',
      'task',
      encodeBody({
        text: 'edit',
        start: 'old',
        titleStart: 'title',
        revision: 2,
        conflict: false,
        fromWrite: false,
      }),
    )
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
    } finally {
      Object.defineProperty(window, 'sessionStorage', { configurable: true, value: original })
    }
    expect(new TaskDrafts(scope, login).comments.take('task', take)?.text).toBe('original')
  })

  it('retains a failed submission after repeated task switches', () => {
    const drafts = new TaskDrafts(scope, login)
    const token = {}
    const draft = { text: 'unsent', fence: 1 }
    drafts.sync('comment', 'task', encodeComment(draft, 1))
    drafts.comments.park('task', draft, token)
    expect(drafts.comments.take('task', take)).toBeUndefined()
    expect(drafts.comments.take('task', take)).toBeUndefined()
    drafts.comments.settle('task', token, false)
    expect(drafts.comments.take('task', take)?.text).toBe('unsent')
    expect(new TaskDrafts(scope, login).comments.take('task', take)?.text).toBe('unsent')
  })

  it('preserves the stale comment flag', () => {
    const first = new TaskDrafts(scope, login)
    first.sync('comment', 'task', encodeComment({ text: 'reply', fence: 1 }, 2))
    expect(new TaskDrafts(scope, login).comments.take('task', take)).toMatchObject({
      text: 'reply',
      fence: -1,
    })
  })

  it('restores valid reply metadata', () => {
    const first = new TaskDrafts(scope, login)
    const reply = { replyTo: 'c:1', kind: 'confirm' as const, force: true }
    first.sync('comment', 'task', encodeComment({ text: 'reply', reply, fence: 1 }, 1))
    expect(new TaskDrafts(scope, login).comments.take('task', take)).toMatchObject({ reply })
  })

  it('ignores stored drafts without text', () => {
    const store = new TaskDrafts(scope, login)
    store.sync('comment', 'task', { text: 42 })
    expect(new TaskDrafts(scope, login).comments.take('task', take)).toBeUndefined()
  })

  it('drops a stored description after a renewal and blocks the stored comment', () => {
    const first = new TaskDrafts(scope, login)
    first.sync(
      'body',
      'task',
      encodeBody({
        text: 'edit',
        start: 'old',
        titleStart: 'title',
        conflict: false,
        fromWrite: false,
      }),
    )
    first.sync('comment', 'task', encodeComment({ text: 'reply', fence: 1 }, 1))
    const second = new TaskDrafts(scope, login)
    second.renewed()
    expect(second.bodies.take('task', take)).toBeUndefined()
    expect(second.comments.take('task', take)).toMatchObject({ text: 'reply', fence: -1 })
  })

  it('keeps stored text while its write is pending', () => {
    const first = new TaskDrafts(scope, login)
    const token = {}
    const draft = { text: 'reply', fence: 1 }
    first.sync('comment', 'task', encodeComment(draft, 1))
    first.comments.park('task', draft, token)
    first.sync('comment', 'task', undefined)
    expect(new TaskDrafts(scope, login).comments.take('task', take)?.text).toBe('reply')
    first.comments.settle('task', token, false)
    expect(first.comments.take('task', take)?.text).toBe('reply')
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
