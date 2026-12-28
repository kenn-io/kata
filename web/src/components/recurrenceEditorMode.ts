import type {
  KataRecurrence,
  KataRecurrenceTemplateInput,
  KataTaskChecklistItem,
} from '../lib/kata/types'

export type RecurrenceEditorMode =
  | {
      kind: 'create'
      projectID: number
      initialIssueRef: string
      initialStartDate?: string | undefined
      prefill?:
        | (Omit<KataRecurrenceTemplateInput, 'metadata'> & {
            checklist?: KataTaskChecklistItem[] | undefined
          })
        | undefined
    }
  | { kind: 'edit'; recurrence: KataRecurrence; etag: string }
