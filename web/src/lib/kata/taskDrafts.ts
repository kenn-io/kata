import type { KataCommentReplyIntent } from './types'

// A write's identity: only the completion of the write that parked an entry
// may delete or release it.
export type WriteToken = object

export interface BodyDraft {
  text: string
  start: string
  titleStart: string
  revision?: number | undefined
  conflict: boolean
  // True when a save was sending this text; the conflict check reruns on restore.
  fromWrite: boolean
}

export interface CommentDraft {
  text: string
  reply?: KataCommentReplyIntent | undefined
  // The refused duplicate reply this text belongs to, so its retry offer survives a return.
  failedKey?: string | undefined
  // The authority generation the text was last edited under.
  fence: number
}

interface Entry<T> {
  value: T
  write?: WriteToken | undefined
  onFailed?: ((value: T) => boolean) | undefined
}

// Unsaved text per task. An open task keeps its draft in the editor; leaving
// parks it here and returning takes it back out.
class DraftMap<T> {
  private entries = new Map<string, Entry<T>>()

  park(uid: string, value: T, write?: WriteToken): void {
    this.entries.set(uid, { value, write })
  }

  // An entry whose write still runs stays put and remembers how to hand the
  // text back should that write fail.
  take(uid: string, onFailed: (value: T) => boolean): T | undefined {
    const entry = this.entries.get(uid)
    if (!entry) return undefined
    if (entry.write) {
      entry.onFailed = onFailed
      return undefined
    }
    this.entries.delete(uid)
    return entry.value
  }

  // A success deletes the entry; a failure releases it, and deletes it only
  // when onFailed put the text back in front of the user.
  settle(uid: string, write: WriteToken, ok: boolean, failure?: Partial<T>): void {
    const entry = this.entries.get(uid)
    if (!entry || entry.write !== write) return
    if (ok) {
      this.entries.delete(uid)
      return
    }
    entry.write = undefined
    if (failure) Object.assign(entry.value as object, failure)
    if (entry.onFailed?.(entry.value)) this.entries.delete(uid)
  }

  // Starting a new edit supersedes a draft a failed write left behind.
  discard(uid: string): void {
    this.entries.delete(uid)
  }

  clear(): void {
    this.entries.clear()
  }
}

export class TaskDrafts {
  readonly bodies = new DraftMap<BodyDraft>()
  readonly comments = new DraftMap<CommentDraft>()
}
