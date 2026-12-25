<script lang="ts">
  // The completion form shared by the issue detail and the board. Closing
  // asserts the work is complete, so every close carries a reason, plus the
  // note and evidence that reason needs.
  import { Button, Card, isComposingKey, RadioGroup } from '@kenn-io/kit-ui'
  import { untrack } from 'svelte'
  import type { UIIssueReference } from '../lib/api/generated'
  import type { NoteDraft, TaskDrafts } from '../lib/kata/taskDrafts'
  import type { KataTaskCloseRequest } from '../lib/kata/types'
  import Modal from './Modal.svelte'
  import TargetIssuePicker from './TargetIssuePicker.svelte'

  interface Props {
    open: boolean
    /** Keeps the form for this task until its close is sent. */
    drafts?: TaskDrafts | undefined
    taskUid?: string | undefined
    title: string
    qualifiedId: string
    projectUid: string
    searchReferences?:
      | ((query: string, projectUID?: string) => Promise<UIIssueReference[]>)
      | undefined
    /** Open tasks this one blocks, which lose the blocker when it closes. */
    blockedPreview?: number | undefined
    /** Why the daemon refused the last attempt, shown in the form over the page. */
    error?: string | undefined
    /** Completing cannot succeed as things stand; the draft stays for reference. */
    disabled?: boolean | undefined
    /** Closed under the open form: the note would be saved nowhere, so keep it to copy. */
    alreadyClosed?: boolean | undefined
    /** Done needs no note or evidence, as in the owner's local session. */
    evidenceOptional?: boolean | undefined
    onComplete: (request: KataTaskCloseRequest) => boolean | Promise<boolean>
    onCancel: () => void
  }

  let {
    open,
    drafts = undefined,
    taskUid = '',
    title,
    qualifiedId,
    projectUid,
    searchReferences = async () => [],
    blockedPreview = 0,
    error = undefined,
    disabled = false,
    alreadyClosed = false,
    evidenceOptional = false,
    onComplete,
    onCancel,
  }: Props = $props()

  const missingID = $props.id()

  type CloseReason = 'done' | 'wontfix' | 'duplicate' | 'superseded'
  type DoneEvidence = 'test' | 'commit' | 'pr' | 'reviewed-paths' | 'external'

  const closeReasons: ReadonlyArray<{
    value: CloseReason
    label: string
    description: string
  }> = [
    { value: 'done', label: 'Done', description: 'Completed as intended.' },
    { value: 'wontfix', label: "Won't do", description: 'Decided not to pursue.' },
    { value: 'duplicate', label: 'Duplicate', description: 'Tracked elsewhere.' },
    { value: 'superseded', label: 'Superseded', description: 'Replaced by another task.' },
  ]
  const closeReasonOptions = closeReasons.map((reason) => ({
    value: reason.value,
    label: `${reason.label}. ${reason.description}`,
  }))

  const defaultWontDoMessage =
    'Removed from active work through the web issue detail because this task is no longer intended to be completed.'

  function chooseCloseReason(value: string | undefined): void {
    if (
      value === 'done' ||
      value === 'wontfix' ||
      value === 'duplicate' ||
      value === 'superseded'
    ) {
      completeReason = value
    }
  }

  let completeReason = $state<CloseReason>('done')
  let completeMessage = $state('')
  let evidenceType = $state<DoneEvidence>('test')
  let evidenceValue = $state('')
  let targetIssue = $state('')
  let pending = $state(false)
  let completeMessageInput = $state<HTMLTextAreaElement | null>(null)

  function openTasks(count: number): string {
    return `${count} open ${count === 1 ? 'task' : 'tasks'}`
  }

  // Each opening starts with the note focused, and a fresh form unless one was kept.
  let wasOpen = false
  $effect(() => {
    if (open && !wasOpen) {
      const kept = untrack(() => drafts?.form('note', taskUid))
      completeReason = (kept?.reason ?? 'done') as CloseReason
      completeMessage = kept?.text ?? ''
      evidenceType = (kept?.evidenceType ?? 'test') as DoneEvidence
      evidenceValue = kept?.evidenceValue ?? ''
      targetIssue = kept?.targetIssue ?? ''
      pending = false
      queueMicrotask(() => {
        completeMessageInput?.focus()
      })
    }
    wasOpen = open
  })

  function typedForm(): NoteDraft | undefined {
    if (!completeMessage && !evidenceValue && !targetIssue) return undefined
    return {
      text: completeMessage,
      reason: completeReason,
      evidenceType,
      evidenceValue,
      targetIssue,
    }
  }

  $effect(() => {
    if (!open) return
    const form = typedForm()
    untrack(() => drafts?.keepForm('note', taskUid, form))
  })

  function closeCompleteDialog(): void {
    if (pending) return
    const form = typedForm()
    drafts?.keepForm('note', taskUid, form && { ...form, dismissed: true })
    onCancel()
  }

  async function completeIssue(): Promise<void> {
    // Cmd/Ctrl+Enter reaches here without the button, so honour disabled too.
    if (pending || disabled || alreadyClosed || !canComplete()) return
    pending = true
    const uid = taskUid
    const sent = completeMessage
    try {
      // This form may be gone by now; a sent note must not return as unsent.
      if (await onComplete(closeRequest())) drafts?.saved('note', uid, sent)
    } finally {
      pending = false
    }
  }

  function messageMinimum(): number {
    if (completeReason === 'wontfix') return 60
    if (completeReason === 'duplicate' || completeReason === 'superseded') return 20
    return 40
  }

  const proofOptional = $derived(evidenceOptional && completeReason === 'done')

  function messageHint(): string {
    if (proofOptional) return 'optional'
    const minimum = `at least ${messageMinimum()} characters`
    return completeReason === 'wontfix' ? `optional; ${minimum} if written` : minimum
  }

  function missingReason(): string | undefined {
    if (proofOptional) return undefined
    const length = completeMessage.trim().length
    if (completeReason === 'done' && evidenceValue.trim().length === 0) {
      return 'Add the evidence value for the selected type.'
    }
    if ((completeReason === 'duplicate' || completeReason === 'superseded') && targetIssue === '') {
      return 'Add the target issue.'
    }
    if (completeReason === 'wontfix') {
      return length > 0 && length < messageMinimum()
        ? `Write at least ${messageMinimum()} characters, or leave the note empty.`
        : undefined
    }
    if (length < messageMinimum()) {
      return `Write at least ${messageMinimum()} characters in the note.`
    }
    return undefined
  }

  function canComplete(): boolean {
    return missingReason() === undefined
  }

  const missing = $derived(pending || disabled || alreadyClosed ? undefined : missingReason())
  const shownError = $derived(
    alreadyClosed
      ? "This task was already completed. Copy your note before closing this form, and post it as a comment only if the task doesn't already show it."
      : error,
  )

  function closeRequest(): KataTaskCloseRequest {
    const message = completeMessage.trim()
    if (completeReason === 'duplicate' || completeReason === 'superseded') {
      return {
        reason: completeReason,
        message,
        evidence: [
          {
            type: completeReason === 'duplicate' ? 'duplicate-of' : 'superseded-by',
            issue_ref: targetIssue,
          },
        ],
      }
    }
    if (completeReason === 'done') {
      const value = evidenceValue.trim()
      const evidence =
        evidenceType === 'commit'
          ? { type: 'commit', sha: value }
          : evidenceType === 'pr'
            ? { type: 'pr', url: value }
            : evidenceType === 'external'
              ? { type: 'external', account: value }
              : evidenceType === 'reviewed-paths'
                ? {
                    type: 'reviewed-paths',
                    paths: value
                      .split(/[\n,]/)
                      .map((path) => path.trim())
                      .filter(Boolean),
                  }
                : { type: 'test', command: value }
      // A blank value only gets here when evidence is optional.
      return { reason: completeReason, message, evidence: value ? [evidence] : [] }
    }
    return { reason: completeReason, message: message || defaultWontDoMessage, evidence: [] }
  }

  function handleCompleteKeydown(event: KeyboardEvent): void {
    // The target picker takes its own Enter, and an input method owns it
    // while composing.
    if (event.defaultPrevented || isComposingKey(event)) return
    if ((event.metaKey || event.ctrlKey) && event.key === 'Enter') {
      event.preventDefault()
      void completeIssue()
    }
  }
</script>

<Modal {open} title="Complete task" onClose={closeCompleteDialog} width={480}>
  <div class="complete-dialog" onkeydown={handleCompleteKeydown} role="presentation">
    <div class="complete-context">
      <p class="complete-task-title">{title}</p>
      <p class="complete-task-id">{qualifiedId}</p>
    </div>

    <RadioGroup
      legend="Reason"
      name="complete-reason"
      disabled={pending}
      value={completeReason}
      onchange={chooseCloseReason}
      options={closeReasonOptions}
    />

    {#if completeReason === 'done'}
      <div class="complete-evidence">
        <label>
          <span>Evidence type</span>
          <select bind:value={evidenceType} disabled={pending}>
            <option value="test">Test command</option>
            <option value="commit">Commit SHA</option>
            <option value="pr">Pull request URL</option>
            <option value="reviewed-paths">Reviewed paths</option>
            <option value="external">External account</option>
          </select>
        </label>
        <label>
          <span>Evidence value <small>({proofOptional ? 'optional' : 'required'})</small></span>
          <input
            aria-label="Evidence value"
            required={!proofOptional}
            bind:value={evidenceValue}
            placeholder={evidenceType === 'reviewed-paths'
              ? 'path/one, path/two'
              : evidenceType === 'external'
                ? 'where and how the work was completed'
                : ''}
            disabled={pending}
          />
        </label>
      </div>
    {/if}

    <!-- Hidden rather than removed, so the picker keeps the chosen task's title. -->
    <div
      class="complete-field"
      hidden={completeReason !== 'duplicate' && completeReason !== 'superseded'}
    >
      <span>Target issue</span>
      <TargetIssuePicker
        {qualifiedId}
        {projectUid}
        {searchReferences}
        bind:value={targetIssue}
        disabled={pending}
      />
    </div>

    <label class="complete-message">
      <span>Completion note <small>({messageHint()}, markdown)</small></span>
      <textarea
        bind:this={completeMessageInput}
        rows="4"
        placeholder="What was done? Any follow-ups? Cmd/Ctrl+Enter to confirm."
        bind:value={completeMessage}
        disabled={pending}
      ></textarea>
    </label>
    {#if shownError}
      <p class="complete-error" role="alert">{shownError}</p>
    {/if}
    <Card level="inset" padding="sm">
      <div>Comments and links stay.</div>
      {#if blockedPreview}<div>
          {openTasks(blockedPreview)}
          {blockedPreview === 1 ? 'loses' : 'lose'} this blocker.
        </div>{/if}
    </Card>
  </div>

  {#snippet footer()}
    {#if missing}
      <p class="complete-missing" id={missingID}>{missing}</p>
    {/if}
    <Button size="sm" label="Cancel" onclick={closeCompleteDialog} disabled={pending} />
    <Button
      size="sm"
      tone="info"
      surface="solid"
      label={pending ? 'Completing...' : 'Complete'}
      onclick={() => {
        void completeIssue()
      }}
      focusableWhenDisabled={missing !== undefined}
      ariaDescribedby={missing ? missingID : undefined}
      disabled={pending || disabled || alreadyClosed || !canComplete()}
    />
  {/snippet}
</Modal>

<style>
  .complete-error,
  .complete-missing {
    margin: 0;
    color: var(--accent-red);
    font-size: var(--font-size-xs);
    overflow-wrap: anywhere;
  }
  .complete-missing {
    flex: 1 1 16rem;
    margin-right: auto;
  }
  .complete-dialog {
    display: grid;
    gap: var(--space-5);
  }

  .complete-context {
    display: grid;
    gap: 2px;
  }

  .complete-task-title {
    margin: 0;
    color: var(--text-primary);
    font-size: var(--font-size-lg);
    font-weight: 650;
    line-height: 1.3;
  }

  .complete-task-id {
    margin: 0;
    color: var(--text-muted);
    font-family: var(--font-mono);
    font-size: var(--font-size-xs);
  }

  .complete-message > span,
  .complete-field > span,
  .complete-evidence label > span {
    margin-bottom: 6px;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-weight: var(--font-weight-medium);
  }

  .complete-message small,
  .complete-evidence small {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-weight: 500;
    text-transform: none;
  }

  .complete-message,
  .complete-field,
  .complete-evidence label {
    display: grid;
    gap: 2px;
  }

  .complete-field[hidden] {
    display: none;
  }

  .complete-message textarea {
    width: 100%;
    resize: vertical;
    border: 1px solid var(--border-default);
    border-radius: 6px;
    background: var(--bg-primary);
    color: var(--text-primary);
    font: inherit;
    font-size: var(--font-size-sm);
    line-height: 1.45;
    padding: 8px 10px;
  }

  .complete-evidence {
    display: grid;
    grid-template-columns: minmax(130px, 0.4fr) minmax(0, 1fr);
    gap: var(--space-5);
  }

  .complete-evidence select,
  .complete-evidence input {
    min-width: 0;
    height: 34px;
    border: 1px solid var(--border-default);
    border-radius: 6px;
    background: var(--bg-primary);
    color: var(--text-primary);
    font: inherit;
    font-size: var(--font-size-sm);
    padding: 0 9px;
  }

  .complete-message textarea:focus {
    outline: var(--focus-ring);
    outline-offset: 1px;
  }
</style>
