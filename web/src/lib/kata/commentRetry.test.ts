import { expect, test, vi } from 'vitest'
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
  const first = commentRetryKey('a')
  expect(commentRetryKey('a')).toBe(first)
  const second = commentRetryKey('b')
  expect(second).not.toBe(first)
  clearCommentRetry()
  expect(commentRetryKey('b')).not.toBe(second)
})

test('comment retries keep the same key when session storage is full', () => {
  const setItem = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
    throw new DOMException('Storage full', 'QuotaExceededError')
  })
  try {
    const key = commentRetryKey('storage-full')
    expect(commentRetryKey('storage-full')).toBe(key)
    clearCommentRetry()
    expect(commentRetryKey('storage-full')).not.toBe(key)
  } finally {
    setItem.mockRestore()
  }
})
