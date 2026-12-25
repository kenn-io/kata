<script lang="ts">
  import { Button } from '@kenn-io/kit-ui'
  import CheckIcon from '@lucide/svelte/icons/check'
  import RotateCcwIcon from '@lucide/svelte/icons/rotate-ccw'
  import { untrack } from 'svelte'
  import type { UIIssueReference } from '../lib/api/generated'
  import type { TaskDrafts } from '../lib/kata/taskDrafts'
  import type { KataTaskCloseRequest, KataTaskCloseResult, KataTaskDetail } from '../lib/kata/types'
  import CompleteIssueDialog from './CompleteIssueDialog.svelte'

  interface Props {
    issue: KataTaskDetail
    /** Keeps the unsent completion form, also through a restart or sign-in renewal. */
    drafts?: TaskDrafts | undefined
    searchReferences?:
      | ((query: string, projectUID?: string) => Promise<UIIssueReference[]>)
      | undefined
    disabled?: boolean | undefined
    evidenceOptional?: boolean | undefined
    /** The latest failed mutation's message; the form shows it for its own close. */
    error?: string | undefined
    onCloseIssue: (
      request: KataTaskCloseRequest,
    ) => KataTaskCloseResult | Promise<KataTaskCloseResult>
    onReopenIssue: () => void | Promise<void>
  }

  let {
    issue,
    drafts = undefined,
    searchReferences = undefined,
    disabled = false,
    evidenceOptional = false,
    error = undefined,
    onCloseIssue,
    onReopenIssue,
  }: Props = $props()

  // The parent rebuilds this per task, so a kept form is looked up once. It
  // reopens by itself unless the user closed it.
  const kept = untrack(() => drafts?.form('note', issue.issue.uid))
  let completeOpen = $state(kept !== undefined && !kept.dismissed)
  let pending = $state(false)
  // How this opening's close ended, so an earlier error never shows.
  let result = $state<KataTaskCloseResult | undefined>()
  // Someone else's close, not the one this form is sending.
  const alreadyClosed = $derived(
    completeOpen && !pending && (result === 'already-closed' || issue.issue.status === 'closed'),
  )
  const blockedPreview = $derived(
    issue.links.filter(
      (link) =>
        link.type === 'blocks' && link.from.uid === issue.issue.uid && link.to.status === 'open',
    ).length,
  )

  function openCompleteDialog(): void {
    if (disabled || pending) return
    result = undefined
    completeOpen = true
  }

  async function completeIssue(request: KataTaskCloseRequest): Promise<boolean> {
    pending = true
    try {
      result = await onCloseIssue(request)
      if (result === true) completeOpen = false
      return result === true
    } finally {
      pending = false
    }
  }

  async function reopenIssue(): Promise<void> {
    if (pending) return
    pending = true
    try {
      await onReopenIssue()
    } finally {
      pending = false
    }
  }

  export function activate(): void {
    if (disabled) return
    if (issue.issue.status === 'closed') void reopenIssue()
    else openCompleteDialog()
  }
</script>

{#if issue.issue.status === 'closed'}
  <Button
    class="detail-action"
    size="sm"
    label="Reopen"
    disabled={pending || disabled}
    onclick={() => void reopenIssue()}
  >
    <RotateCcwIcon size={13} strokeWidth={1.9} />
  </Button>
{:else}
  <Button
    class="detail-action"
    size="sm"
    tone="info"
    surface="solid"
    label="Complete…"
    disabled={pending || disabled}
    onclick={openCompleteDialog}
  >
    <CheckIcon size={13} strokeWidth={1.9} />
  </Button>
{/if}

<CompleteIssueDialog
  open={completeOpen}
  {drafts}
  taskUid={issue.issue.uid}
  title={issue.issue.title}
  qualifiedId={issue.issue.qualified_id}
  projectUid={issue.issue.project_uid}
  {searchReferences}
  {blockedPreview}
  {evidenceOptional}
  error={result === false ? error : undefined}
  {alreadyClosed}
  onComplete={completeIssue}
  onCancel={() => {
    completeOpen = false
  }}
/>

<style>
  :global(.detail-action) {
    min-width: 98px;
  }

  :global(.detail-action svg) {
    flex: 0 0 auto;
  }
</style>
