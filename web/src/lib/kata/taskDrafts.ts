import { Drafts, draftKey } from '@kenn-io/kit-ui'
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
  fence?: number | undefined
}

interface Entry<T> {
  value: T
  write?: WriteToken | undefined
  onFailed?: ((value: T) => boolean) | undefined
}

// Unsaved text per task. An open task keeps its draft in the editor; leaving
// parks it here and returning takes it back out.
class DraftMap<T> {
  constructor(
    private fallback: (uid: string) => T | undefined,
    private saved: (uid: string, value: T) => void,
  ) {}

  private entries = new Map<string, Entry<T>>()

  park(uid: string, value: T, write?: WriteToken): void {
    this.entries.set(uid, { value, write })
  }

  // An entry whose write still runs stays put and remembers how to hand the
  // text back should that write fail.
  take(uid: string, onFailed: (value: T) => boolean): T | undefined {
    const entry = this.entries.get(uid)
    if (!entry) return this.fallback(uid)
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
      this.saved(uid, entry.value)
      return
    }
    entry.write = undefined
    if (failure) Object.assign(entry.value as object, failure)
    if (entry.onFailed?.(entry.value)) this.entries.delete(uid)
  }

  pending(uid: string): boolean {
    return this.entries.get(uid)?.write !== undefined
  }

  // Starting a new edit supersedes a draft a failed write left behind.
  discard(uid: string): void {
    this.entries.delete(uid)
  }

  clear(): void {
    this.entries.clear()
  }
}

interface Stored {
  text?: unknown
  login?: unknown
  epoch?: unknown
  reply?: unknown
  stale?: unknown
  start?: unknown
  titleStart?: unknown
  revision?: unknown
  conflict?: unknown
}

type Checked = Stored & { text: string; reply?: KataCommentReplyIntent | undefined }

const replyKinds: unknown[] = ['reply', 'confirm', 'refute', 'supersede']

function checked(kind: 'body' | 'comment', v: Stored | null): v is Checked {
  if (!v || typeof v.text !== 'string') return false
  if (kind === 'comment') {
    const r = v.reply as Partial<KataCommentReplyIntent> | undefined
    return (
      !r ||
      (typeof r.replyTo === 'string' && replyKinds.includes(r.kind) && typeof r.force === 'boolean')
    )
  }
  return (
    typeof v.start === 'string' &&
    typeof v.titleStart === 'string' &&
    (v.revision === undefined || typeof v.revision === 'number') &&
    typeof v.conflict === 'boolean'
  )
}

export function encodeBody(draft: BodyDraft) {
  return {
    text: draft.text,
    start: draft.start,
    titleStart: draft.titleStart,
    revision: draft.revision,
    conflict: draft.conflict,
  }
}

export function encodeComment(draft: CommentDraft, generation: number) {
  return {
    text: draft.text,
    reply: draft.reply,
    stale: draft.fence !== generation,
  }
}

export class TaskDrafts {
  private storage = new Drafts('kata-task-1', { storage: 'session' })
  readonly bodies = new DraftMap<BodyDraft>(
    (uid) => this.read('body', uid),
    (uid, value) => this.saved('body', uid, value.text),
  )
  readonly comments = new DraftMap<CommentDraft>(
    (uid) => this.read('comment', uid),
    (uid, value) => this.saved('comment', uid, value.text),
  )

  constructor(
    private scope: () => string[] = () => [],
    private loginID: () => string | undefined = () => undefined,
  ) {}

  sync(kind: 'body' | 'comment', uid: string, value: object | undefined): void {
    const key = draftKey(...this.scope(), kind, uid)
    if (value) this.storage.set(key, this.stamp(value))
    else if (!(kind === 'body' ? this.bodies : this.comments).pending(uid))
      this.storage.discard(key)
  }

  private saved(kind: 'body' | 'comment', uid: string, text: string): void {
    const key = draftKey(...this.scope(), kind, uid)
    const raw = this.storage.get(key)
    if (raw === undefined) return
    try {
      const value = JSON.parse(raw) as Stored | null
      if (value?.text === text) this.storage.discard(key)
    } catch {
      // An unreadable stored value is ignored on restore.
    }
  }

  private stamp(value: object): string {
    return JSON.stringify({ ...value, login: this.loginID() ?? null, epoch: this.epoch() })
  }

  // Counts session renewals in storage, so a reload still tells which drafts predate one.
  private epoch(): number {
    return Number(this.storage.get(draftKey(...this.scope(), 'epoch')) ?? 0)
  }

  renewed(): void {
    this.bodies.clear()
    this.storage.set(draftKey(...this.scope(), 'epoch'), String(this.epoch() + 1))
  }

  private read(kind: 'body', uid: string): BodyDraft | undefined
  private read(kind: 'comment', uid: string): CommentDraft | undefined
  private read(kind: 'body' | 'comment', uid: string): BodyDraft | CommentDraft | undefined {
    const key = draftKey(...this.scope(), kind, uid)
    const raw = this.storage.get(key)
    if (raw === undefined) return undefined
    try {
      const v = JSON.parse(raw) as Stored | null
      const renewed = !v || v.epoch !== this.epoch()
      if (
        !checked(kind, v) ||
        v.login !== (this.loginID() ?? null) ||
        (kind === 'body' && renewed)
      ) {
        this.storage.discard(key)
        return undefined
      }
      if (kind === 'body') return { ...v, fromWrite: true } as BodyDraft
      return { text: v.text, reply: v.reply, fence: renewed || v.stale ? -1 : undefined }
    } catch {
      return undefined
    }
  }
}
