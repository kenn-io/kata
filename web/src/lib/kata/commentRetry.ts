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

type SavedRetry = { identity: string; key: string } | null

// Kept in memory so retries stay stable when session storage is full or blocked.
let memory: SavedRetry | undefined

function readSaved(): SavedRetry {
  if (memory !== undefined) return memory
  try {
    return JSON.parse(sessionStorage.getItem(retryStorageKey) ?? 'null') as SavedRetry
  } catch {
    return null
  }
}

function writeSaved(saved: SavedRetry): void {
  memory = saved
  try {
    if (saved) sessionStorage.setItem(retryStorageKey, JSON.stringify(saved))
    else sessionStorage.removeItem(retryStorageKey)
  } catch {
    // Storage is best-effort; the in-memory copy still covers retries in this page.
  }
}

// The duplicate-prevention key for one comment submission. It also lives in the
// tab's session storage so a reload after a lost response retries with the same key.
export function commentRetryKey(identity: string): string {
  const saved = readSaved()
  if (saved?.identity === identity) return saved.key
  const key = crypto.randomUUID()
  writeSaved({ identity, key })
  return key
}

export function clearCommentRetry(): void {
  writeSaved(null)
}
