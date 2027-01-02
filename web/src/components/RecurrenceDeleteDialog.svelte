<script lang="ts">
  import { Button, ConfirmDialog } from '@kenn-io/kit-ui'

  import type { KataRecurrence } from '../lib/kata/types'
  import { formatNextOccurrence, formatRRule } from '../lib/recurrence/rrule'

  interface Props {
    open: boolean
    recurrence: KataRecurrence
    disabled?: boolean | undefined
    error?: string | undefined
    // Set when the rule moved to a newer revision while this dialog was open.
    // Stop stays off until the user acknowledges the rule shown here.
    onReviewChange?: (() => void) | undefined
    onConfirm: () => void
    onCancel: () => void
  }

  let {
    open,
    recurrence,
    disabled = false,
    error = '',
    onReviewChange,
    onConfirm,
    onCancel,
  }: Props = $props()

  let template = $derived(
    [
      recurrence.template_owner,
      recurrence.template_priority === undefined ? '' : `P${recurrence.template_priority}`,
      ...recurrence.template_labels,
    ]
      .filter(Boolean)
      .join(' · '),
  )
</script>

<ConfirmDialog
  {open}
  title="Stop repeating"
  hint="Stop creating new occurrences? Existing open issues are not affected."
  error={error || undefined}
  confirmLabel="Stop repeating"
  confirmDisabled={disabled}
  maxWidth="min(420px, calc(100vw - 40px))"
  onconfirm={onConfirm}
  oncancel={onCancel}
>
  <div class="rule" class:changed={!!onReviewChange}>
    <strong>{recurrence.template_title}</strong>
    <span
      >{formatRRule(recurrence.rrule)} · {formatNextOccurrence(
        recurrence.next_occurrence_key,
      )}</span
    >
    {#if template}<span>{template}</span>{/if}
    {#if recurrence.last_materialized_uid}<span
        >Latest task <code>{recurrence.last_materialized_uid}</code></span
      >{/if}
  </div>
  {#if onReviewChange}<div>
      <Button size="sm" label="Review updated rule" onclick={onReviewChange} />
    </div>{/if}
</ConfirmDialog>

<style>
  .rule {
    display: grid;
    gap: 2px;
  }
  .rule.changed {
    border-left: 2px solid var(--accent-blue);
    border-start-start-radius: 0;
    border-end-start-radius: 0;
    padding-left: 8px;
  }
  .rule span {
    color: var(--text-muted);
    font-size: var(--font-size-sm);
    overflow-wrap: anywhere;
  }
</style>
