<script lang="ts">
  import { Button } from '@kenn-io/kit-ui'
  import CheckIcon from '@lucide/svelte/icons/check'
  import RotateCcwIcon from '@lucide/svelte/icons/rotate-ccw'
  import type { UIIssueReference } from '../lib/api/generated'
  import type { TaskDrafts } from '../lib/kata/taskDrafts'
  import type { KataTaskCloseRequest, KataTaskDetail } from '../lib/kata/types'
  import CompleteIssueDialog from './CompleteIssueDialog.svelte'

  interface Props {
    issue: KataTaskDetail
    /** Keeps the completion form through a restart or sign-in renewal. */
    drafts?: TaskDrafts | undefined
    searchReferences?:
      | ((query: string, projectUID?: string) => Promise<UIIssueReference[]>)
      | undefined
    disabled?: boolean | undefined
    evidenceOptional?: boolean | undefined
    /** The latest failed mutation's message; the form shows it for its own close. */
    error?: string | undefined
    onCloseIssue: (request: KataTaskCloseRequest) => boolean | Promise<boolean>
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

  let completeOpen = $state(false)
  let pending = $state(false)
  // Set once this opening's close is refused, so an earlier error never shows.
  let refused = $state(false)
  let trackedUID = $state<string | null>(null)
  // Closed under the open form: the note would be saved nowhere, so keep it to copy.
  const alreadyClosed = $derived(completeOpen && !pending && issue.issue.status === 'closed')
  const blockedPreview = $derived(
    issue.links.filter(
      (link) =>
        link.type === 'blocks' && link.from.uid === issue.issue.uid && link.to.status === 'open',
    ).length,
  )

  $effect(() => {
    if (issue.issue.uid === trackedUID) return
    trackedUID = issue.issue.uid
    completeOpen = drafts?.form('note', trackedUID) !== undefined
    pending = false
    refused = false
  })

  function openCompleteDialog(): void {
    if (disabled || pending) return
    refused = false
    completeOpen = true
  }

  async function completeIssue(request: KataTaskCloseRequest): Promise<boolean> {
    pending = true
    try {
      const ok = await onCloseIssue(request)
      refused = !ok
      if (ok) completeOpen = false
      return ok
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
  error={alreadyClosed
    ? 'This task was already completed. To keep your note, copy it into a comment.'
    : refused
      ? error
      : undefined}
  disabled={alreadyClosed}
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
