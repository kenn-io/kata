import type { TypeaheadOption } from '@kenn-io/kit-ui'
import type { Snippet } from 'svelte'

import type { UIIssueReference } from '../lib/api/generated'
import type { AttentionViewer } from '../lib/kata/attention'
import type { BoardMovePlan } from '../lib/kata/board'
import type { KataLinkFilters } from '../lib/kata/linkFilters'
import type { TaskDrafts } from '../lib/kata/taskDrafts'
import type {
  KataCommentReplyIntent,
  KataCreateRecurrenceInput,
  KataProjectSummary,
  KataRecurrence,
  KataTaskCloseRequest,
  KataTaskCloseResult,
  KataTaskDetail,
  KataTaskEditPatch,
  KataTaskEvent,
  KataTaskSummary,
} from '../lib/kata/types'

export interface IssueNavigationTarget {
  commentUID?: string | undefined
  returnComment?: { issueUID: string; commentUID: string } | undefined
  uid: string
}

export interface IssueEditorProps {
  selectedCommentUID?: string | undefined
  selfActor?: string | undefined
  attachmentsEnabled?: boolean | undefined
  daemonName?: string | undefined
  onUploadAttachment?: ((uid: string, file: File) => Promise<void>) | undefined
  /** Shown in Attachments while a file action found no Docbank on this computer; call its argument once Docbank connects. */
  docbankMissing?: Snippet<[() => void]> | undefined
  // True while the task shows the list's copy and its comments load.
  pending?: boolean | undefined
  navigationActive?: boolean | undefined
  // The latest failed mutation's message, shown where it was attempted.
  mutationError?: string | undefined
  /** Whose attention the note reads; see AttentionViewer. */
  attentionViewer?: AttentionViewer | undefined
  /** Clears what put the task in Needs attention; false when refused. */
  onMarkHandled?:
    | ((issue: KataTaskSummary, plan: BoardMovePlan) => boolean | Promise<boolean>)
    | undefined
  issue: KataTaskDetail
  today?: string | undefined
  events?: readonly KataTaskEvent[] | undefined
  issueCatalog?: readonly KataTaskSummary[] | undefined
  searchReferences?:
    | ((query: string, projectUID?: string) => Promise<UIIssueReference[]>)
    | undefined
  linkFilters?: KataLinkFilters | undefined
  onLinkFiltersChange?: ((next: KataLinkFilters) => void) | undefined
  projects: KataProjectSummary[]
  ownerOptions: TypeaheadOption[]
  selectedRecurrences?: KataRecurrence[] | undefined
  actionsDisabled?: boolean | undefined
  authorityBlocked?: boolean | undefined
  administrativeActionsAllowed?: boolean | undefined
  /** Done closes need no note or evidence, as in the owner's local session. */
  evidenceOptional?: boolean | undefined
  draftResetGeneration?: number | undefined
  draftFenceGeneration?: number | undefined
  // Unsaved description and comment text, kept while the user is on another task.
  drafts: TaskDrafts
  movePending?: boolean | undefined
  onMoveIssue: (toProjectUID: string) => boolean | Promise<boolean>
  onPatchMetadata: (uid: string, patch: Record<string, unknown>) => boolean | Promise<boolean>
  onAddComment?:
    | ((uid: string, body: string, reply?: KataCommentReplyIntent) => boolean | Promise<boolean>)
    | undefined
  onEditIssue: (uid: string, patch: KataTaskEditPatch) => boolean | Promise<boolean>
  onAssignOwner: (uid: string, owner: string) => boolean | Promise<boolean>
  onClaimAssignment?: ((uid: string, ttlSeconds: number) => boolean | Promise<boolean>) | undefined
  onUnassignOwner: (uid: string) => boolean | Promise<boolean>
  onSetPriority: (uid: string, priority: number | null) => boolean | Promise<boolean>
  onAddLabel: (uid: string, label: string) => boolean | Promise<boolean>
  onRemoveLabel: (uid: string, label: string) => void | Promise<void>
  onCloseIssue: (
    request: KataTaskCloseRequest,
  ) => KataTaskCloseResult | Promise<KataTaskCloseResult>
  onReopenIssue: () => void | Promise<void>
  onSelectIssue?: ((target: IssueNavigationTarget) => void | Promise<void>) | undefined
  onCreateRecurrence?:
    | ((projectID: number, input: KataCreateRecurrenceInput) => Promise<void>)
    | undefined
  onOpenGraph?: ((issue: KataTaskDetail['issue']) => void) | undefined
  graphOpen?: boolean | undefined
  onCloseGraph?: (() => void) | undefined
  statusRequest?: { uid: string; generation: number } | null | undefined
  onStatusRequestConsumed?: (() => void) | undefined
}
