import { Drafts, draftKey } from '@kenn-io/kit-ui'
import { CommentRequestBodyKind } from '../api/generated'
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
  // The user closed the editor, so it waits for them to open it again.
  dismissed?: boolean | undefined
}

export interface CommentDraft {
  text: string
  reply?: KataCommentReplyIntent | undefined
  // The refused duplicate reply this text belongs to, so its retry offer survives a return.
  failedKey?: string | undefined
  // The authority generation the text was last edited under.
  fence?: number | undefined
}

export interface TitleDraft {
  text: string
  start: string
  bodyStart: string
  revision?: number | undefined
  conflict: boolean
  // The user closed the editor, so it waits for them to open it again.
  dismissed?: boolean | undefined
}

export interface NoteDraft {
  text: string
  reason: string
  evidenceType: string
  evidenceValue: string
  targetIssue: string
  // The user closed the form, so it waits for them to open it again.
  dismissed?: boolean | undefined
}

export interface ChildParent {
  projectID: number
  projectUID: string
  issueUID: string
}

export interface NewTaskDraft {
  text: string
  projectUID?: string | undefined
  // Set when the text was typed as a subtask.
  parent?: ChildParent | undefined
  // The user closed the dialog, so it waits for them to open it again.
  dismissed?: boolean | undefined
}

export interface AskDraft {
  text: string
}

// Forms with one unsent value: a title edit, a completion note, a new task, and a question.
interface Forms {
  title: TitleDraft
  note: NoteDraft
  task: NewTaskDraft
  ask: AskDraft
}

type Kind = 'body' | 'comment' | keyof Forms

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
}

type Stored = Record<string, unknown>

type Checked = Stored & { text: string; reply?: KataCommentReplyIntent | undefined }

function parse(raw: string): Stored | null {
  try {
    return JSON.parse(raw) as Stored | null
  } catch {
    return null
  }
}

const replyKinds: unknown[] = Object.values(CommentRequestBodyKind)

function fitsNewTask(v: Stored): boolean {
  const parent = v.parent as Partial<ChildParent> | undefined
  return (
    (v.projectUID === undefined || typeof v.projectUID === 'string') &&
    (!parent ||
      (typeof parent.projectID === 'number' &&
        typeof parent.projectUID === 'string' &&
        typeof parent.issueUID === 'string'))
  )
}

function checked(kind: Kind, v: Stored | null): v is Checked {
  if (!v || typeof v.text !== 'string') return false
  const strings = (...keys: string[]) => keys.every((key) => typeof v[key] === 'string')
  const revision = () => v.revision === undefined || typeof v.revision === 'number'
  if (kind === 'task') return fitsNewTask(v)
  if (kind === 'ask') return true
  if (kind === 'note') return strings('reason', 'evidenceType', 'evidenceValue', 'targetIssue')
  if (kind === 'title')
    return strings('start', 'bodyStart') && revision() && typeof v.conflict === 'boolean'
  if (kind === 'comment') {
    const r = v.reply as Partial<KataCommentReplyIntent> | undefined
    return !r || (typeof r.replyTo === 'string' && replyKinds.includes(r.kind))
  }
  return (
    typeof v.start === 'string' &&
    typeof v.titleStart === 'string' &&
    revision() &&
    typeof v.conflict === 'boolean'
  )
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
    private owner: () => string | undefined = () => undefined,
  ) {}

  // Keyed by owner, so another account never reads, overwrites, or discards a draft.
  private key(kind: Kind, uid: string): string {
    return draftKey(...this.scope(), this.owner() ?? '', kind, uid)
  }

  sync(kind: 'body' | 'comment', uid: string, value: object | undefined): void {
    const key = this.key(kind, uid)
    if (value) this.storage.set(key, this.stamp(value))
    else if (!(kind === 'body' ? this.bodies : this.comments).pending(uid))
      this.storage.discard(key)
  }

  // Returns only to the same owner, like a description or comment.
  form<K extends keyof Forms>(kind: K, uid = ''): Forms[K] | undefined {
    return this.stored(kind, uid) as unknown as Forms[K] | undefined
  }

  // A draft that no longer fits its kind is dropped.
  private stored(kind: Kind, uid: string): Checked | undefined {
    const key = this.key(kind, uid)
    const raw = this.storage.get(key)
    if (raw === undefined) return undefined
    const v = parse(raw)
    if (checked(kind, v)) return v
    this.storage.discard(key)
    return undefined
  }

  keepForm<K extends keyof Forms>(kind: K, uid: string, value: Forms[K] | undefined): void {
    const key = this.key(kind, uid)
    if (value) this.storage.set(key, JSON.stringify(value))
    else this.storage.discard(key)
  }

  // Discards what a write sent, unless the text changed meanwhile.
  saved(kind: Kind, uid: string, text: string): void {
    const key = this.key(kind, uid)
    const kept = parse(this.storage.get(key) ?? 'null')?.text
    // Some forms send their text trimmed.
    if (typeof kept === 'string' && kept.trim() === text.trim()) this.storage.discard(key)
  }

  private stamp(value: object): string {
    return JSON.stringify({ ...value, epoch: this.epoch() })
  }

  // Counts session renewals in storage, so a reload still tells which drafts predate one.
  private epoch(): number {
    return Number(this.storage.get(draftKey('epoch')) ?? 0)
  }

  renewed(): void {
    this.storage.set(draftKey('epoch'), String(this.epoch() + 1))
  }

  private read(kind: 'body', uid: string): BodyDraft | undefined
  private read(kind: 'comment', uid: string): CommentDraft | undefined
  private read(kind: 'body' | 'comment', uid: string): BodyDraft | CommentDraft | undefined {
    const v = this.stored(kind, uid)
    if (!v) return undefined
    if (kind === 'body') return v as unknown as BodyDraft
    const renewed = v.epoch !== this.epoch()
    return { text: v.text, reply: v.reply, fence: renewed || v.stale ? -1 : undefined }
  }
}
