import type { KataCommentReplyIntent } from './types'

export function commentRetryIdentity(
  issueUID: string,
  body: string,
  reply?: KataCommentReplyIntent,
): string {
  return JSON.stringify([
    issueUID,
    body,
    reply?.replyTo ?? null,
    reply?.kind ?? null,
    reply?.force ?? false,
  ])
}

const retryStorageKey = 'kata.web.comment-retry.v1'

// The duplicate-prevention key for one comment submission. It lives in the tab's
// session storage so a reload after a lost response retries with the same key.
export function commentRetryKey(identity: string, storage: Storage = sessionStorage): string {
  try {
    const saved = JSON.parse(storage.getItem(retryStorageKey) ?? 'null') as {
      identity?: unknown
      key?: unknown
    } | null
    if (saved?.identity === identity && typeof saved.key === 'string') return saved.key
  } catch {
    // An unreadable record starts a new submission.
  }
  const key = crypto.randomUUID()
  storage.setItem(retryStorageKey, JSON.stringify({ identity, key }))
  return key
}

export function clearCommentRetry(storage: Storage = sessionStorage): void {
  storage.removeItem(retryStorageKey)
}
