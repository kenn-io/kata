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
export function commentRetryKey(identity: string): string {
  const saved = JSON.parse(sessionStorage.getItem(retryStorageKey) ?? 'null') as {
    identity: string
    key: string
  } | null
  if (saved?.identity === identity) return saved.key
  const key = crypto.randomUUID()
  sessionStorage.setItem(retryStorageKey, JSON.stringify({ identity, key }))
  return key
}

export function clearCommentRetry(): void {
  sessionStorage.removeItem(retryStorageKey)
}
