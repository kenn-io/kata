import type { KataRecurrence, KataRecurrenceTemplateInput } from '../lib/kata/types'

export type RecurrenceEditorMode =
  | {
      kind: 'create'
      projectID: number
      initialIssueRef: string
      initialStartDate?: string | undefined
      prefill?: Omit<KataRecurrenceTemplateInput, 'metadata'> | undefined
    }
  | { kind: 'edit'; recurrence: KataRecurrence; etag: string }
