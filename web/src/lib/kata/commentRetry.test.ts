import { expect, test } from 'vitest'
import { clearCommentRetry, commentRetryIdentity, commentRetryKey } from './commentRetry'

test('comment retry identity distinguishes each canonical reply field', () => {
  for (const body of ['Answer', 'é'.repeat(40), '\u0000', 'target|answer']) {
    const reply = { replyTo: 'target-comment', kind: 'reply' as const, force: false }
    const original = commentRetryIdentity('source-issue', body, reply)
    expect(commentRetryIdentity('source-issue', body, { ...reply })).toBe(original)
    expect(commentRetryIdentity('other-issue', body, reply)).not.toBe(original)
    expect(commentRetryIdentity('source-issue', body + 'x', reply)).not.toBe(original)
    expect(
      commentRetryIdentity('source-issue', body, { ...reply, replyTo: 'other-target' }),
    ).not.toBe(original)
    expect(commentRetryIdentity('source-issue', body, { ...reply, kind: 'refute' })).not.toBe(
      original,
    )
    expect(commentRetryIdentity('source-issue', body, { ...reply, force: true })).not.toBe(original)
  }
})

test('comment retry key persists per submission intent until cleared', () => {
  const storage = new Map<string, string>()
  const fake = {
    getItem: (k: string) => storage.get(k) ?? null,
    setItem: (k: string, v: string) => void storage.set(k, v),
    removeItem: (k: string) => void storage.delete(k),
  } as Storage
  const first = commentRetryKey('a', fake)
  expect(commentRetryKey('a', fake)).toBe(first)
  const second = commentRetryKey('b', fake)
  expect(second).not.toBe(first)
  expect(commentRetryKey('a', fake)).not.toBe(first)
  clearCommentRetry(fake)
  expect(commentRetryKey('b', fake)).not.toBe(second)
})
