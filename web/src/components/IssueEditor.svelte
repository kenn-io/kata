<script lang="ts">
  import { tick, untrack } from 'svelte'
  import {
    Avatar,
    Button,
    CopyValue,
    escapeLayer,
    isComposingKey,
    Markdown,
    Notice,
    overlayScrollbars,
  } from '@kenn-io/kit-ui'
  import { CreationAttribution, IssueAttachments, projectIssueDetail } from '@kenn-io/kata-ui'
  import NetworkIcon from '@lucide/svelte/icons/network'
  import TriangleAlertIcon from '@lucide/svelte/icons/triangle-alert'
  import CircleAlertIcon from '@lucide/svelte/icons/circle-alert'
  import CircleCheckIcon from '@lucide/svelte/icons/circle-check'
  import CircleSlashIcon from '@lucide/svelte/icons/circle-slash'
  import PencilIcon from '@lucide/svelte/icons/pencil'
  import { formatRelativeTime as timeAgo } from '@kenn-io/kit-ui/utils/time'

  import { fetchAttachmentBlob } from '../lib/api/client'
  import { deadlineDate, closedReasonLabel } from '../lib/kata/view'
  import { attentionReasons } from '../lib/kata/attention'
  import { planMarkHandled } from '../lib/kata/board'
  import { formatDay, localDateString } from '../lib/kata/dates'
  import { describeResolution } from '../lib/history/format'
  import { closingAttachments } from '../lib/history/attachments'
  import { createKataLinkFilters } from '../lib/kata/linkFilters'
  import type { BodyDraft, TitleDraft } from '../lib/kata/taskDrafts'
  import type { KataRecurrence, KataTaskEvent } from '../lib/kata/types'
  import Checklist from './Checklist.svelte'
  import Comments from './Comments.svelte'
  import IssueHistory from './IssueHistory.svelte'
  import IssueLinks from './IssueLinks.svelte'
  import DetailSection from './DetailSection.svelte'
  import IssueStateDialog from './IssueStateDialog.svelte'
  import MoveIssueDialog from './MoveIssueDialog.svelte'
  import IssueProperties from './IssueProperties.svelte'
  import RecurrenceDialogs from './RecurrenceDialogs.svelte'
  import { formatRRule } from '../lib/recurrence/rrule'
  import type { IssueEditorProps, IssueNavigationTarget } from './issueEditorProps'

  let {
    issue,
    selfActor = undefined,
    attachmentsEnabled = false,
    daemonName = undefined,
    onUploadAttachment,
    docbankMissing,
    selectedCommentUID,
    pending = false,
    navigationActive = true,
    mutationError = undefined,
    events = [],
    today = localDateString(new Date()),
    issueCatalog = [],
    searchReferences = async () => [],
    linkFilters = createKataLinkFilters('all'),
    onLinkFiltersChange = () => {},
    projects,
    ownerOptions,
    selectedRecurrences = [],
    actionsDisabled = false,
    authorityBlocked = undefined,
    administrativeActionsAllowed = true,
    evidenceOptional = false,
    draftResetGeneration = 0,
    draftFenceGeneration = 0,
    drafts,
    movePending = false,
    onMoveIssue,
    onPatchMetadata,
    onAddComment = async () => false,
    onEditIssue,
    onAssignOwner,
    onClaimAssignment = async () => false,
    onUnassignOwner,
    onSetPriority,
    onAddLabel,
    onRemoveLabel,
    onCloseIssue,
    onReopenIssue,
    onSelectIssue = () => {},
    onCreateRecurrence = async () => {},
    onOpenGraph = undefined,
    graphOpen = false,
    onCloseGraph = undefined,
    statusRequest = null,
    onStatusRequestConsumed = undefined,
    attentionViewer = undefined,
    onMarkHandled = undefined,
  }: IssueEditorProps = $props()

  // What anyone is waiting on, shown in full: moving a board card out of
  // Needs attention clears these, and on touch screens or compact cards the
  // card cannot show them.
  const attentionSummary = $derived({
    ...issue.issue,
    labels: issue.labels.map((label) => label.label),
  })
  const attention = $derived(attentionReasons(attentionSummary, attentionViewer))
  function markHandled(): void {
    void onMarkHandled?.(
      attentionSummary,
      planMarkHandled(attentionSummary, { viewer: attentionViewer }),
    )
  }

  let editingTitle = $state(false)
  let editingBody = $state(false)
  let savingTitle = $state(false)
  let savingBody = $state(false)
  let titleDraft = $state('')
  let bodyDraft = $state('')
  let titleRevision = $state<number | undefined>()
  let bodyRevision = $state<number | undefined>()
  let titleConflict = $state(false)
  let bodyConflict = $state(false)
  let titleStart = $state('')
  let titleBodyStart = $state('')
  let bodyTitleStart = $state('')
  let bodyStart = $state('')
  let titleInput: HTMLInputElement | null = $state(null)
  let discardTitleButton: HTMLButtonElement | null = $state(null)
  let bodyTextarea: HTMLTextAreaElement | null = $state(null)
  let cancelingTitle = $state(false)
  // Unsaved text from an editor the user closed, until they open it again.
  let dismissedTitle = $state.raw<TitleDraft | undefined>()
  let dismissedBody = $state.raw<BodyDraft | undefined>()
  let lastIssueUID = $state<string | null>(null)
  let lastDraftResetGeneration = $state<number | null>(null)
  let lastDraftFenceGeneration = $state<number | null>(null)
  let pendingTitleResetUID = $state<string | null>(null)
  let pendingTitleResetGeneration = $state<number | null>(null)
  let pendingBodyResetUID = $state<string | null>(null)
  let pendingBodyResetGeneration = $state<number | null>(null)
  // The text a successful save sent, until the refreshed task arrives.
  let pendingBodyResetValue: string | undefined
  let bodyEpoch = 0
  let saveToken: object | undefined
  let disposed = false
  let moveDialog: { open: () => Promise<void> } | null = $state(null)
  let stateDialog = $state<{ activate: () => void } | null>(null)
  let consumedStatusGeneration = 0
  let recurrenceDialogs = $state<{
    openCreateRecurrence: () => void
    closeAll: () => void
  } | null>(null)

  const detailInert = $derived(authorityBlocked ?? actionsDisabled)
  const attachments = $derived(projectIssueDetail(issue).issue.attachments)
  $effect(() => {
    if (
      !statusRequest ||
      statusRequest.generation === consumedStatusGeneration ||
      pending ||
      detailInert ||
      actionsDisabled ||
      statusRequest.uid !== issue.issue.uid ||
      !stateDialog
    )
      return
    consumedStatusGeneration = statusRequest.generation
    stateDialog.activate()
    onStatusRequestConsumed?.()
  })
  const canCreateRecurrence = $derived(
    issue.issue.status === 'open' && issue.issue.recurrence_id === undefined,
  )
  const visibleRecurrences = $derived.by(() => {
    const attachedID = issue.issue.recurrence_id
    if (attachedID !== undefined) {
      const attached = selectedRecurrences.find((recurrence) => recurrence.id === attachedID)
      return attached ? [attached] : []
    }
    return []
  })

  // Only closing as done creates the next task, so closing the latest one for
  // any other reason leaves the series with a date that never arrives.
  function seriesStopped(recurrence: KataRecurrence): boolean {
    const { uid, status, closed_reason: reason } = issue.issue
    return (
      !!recurrence.next_occurrence_key &&
      recurrence.last_materialized_uid === uid &&
      status === 'closed' &&
      !!reason &&
      reason !== 'done'
    )
  }

  function bodySnapshot(uid: string): BodyDraft | undefined {
    if (!editingBody) return dismissedBody
    const posted = pendingBodyResetUID === uid && pendingBodyResetValue !== undefined
    const start = posted ? pendingBodyResetValue! : bodyStart
    if (bodyDraft === start) return undefined
    return {
      text: bodyDraft,
      start,
      titleStart: bodyTitleStart,
      revision: posted ? undefined : bodyRevision,
      conflict: bodyConflict,
    }
  }

  function titleSnapshot(uid: string): TitleDraft | undefined {
    if (!editingTitle) return dismissedTitle
    if (pendingTitleResetUID === uid || titleDraft === titleStart) return undefined
    return {
      text: titleDraft,
      start: titleStart,
      bodyStart: titleBodyStart,
      revision: titleRevision,
      conflict: titleConflict,
    }
  }

  // The field stays unfocused, so leaving it cannot save text the user has not returned to.
  function restoreTitle(draft: TitleDraft): void {
    const uid = issue.issue.uid
    titleDraft = draft.text
    titleStart = draft.start
    titleBodyStart = draft.bodyStart
    titleRevision = draft.revision
    titleConflict = draft.conflict
    editingTitle = true
    void tick().then(() => checkTitleConflict(uid))
  }

  function checkTitleConflict(uid: string): void {
    if (
      issue.issue.uid === uid &&
      (issue.issue.content_revision !== titleRevision ||
        issue.issue.title !== titleStart ||
        issue.issue.body !== titleBodyStart)
    ) {
      titleConflict = true
      titleRevision = issue.issue.content_revision
    }
  }

  function parkBody(uid: string): void {
    const draft = bodySnapshot(uid)
    if (draft) drafts.bodies.park(uid, draft, savingBody ? saveToken : undefined)
  }

  function restoreBody(draft: BodyDraft): void {
    const uid = issue.issue.uid
    bodyDraft = draft.text
    bodyStart = draft.start
    bodyTitleStart = draft.titleStart
    bodyRevision = draft.revision
    bodyConflict = draft.conflict
    if (draft.revision === undefined) {
      // The save that preceded this text succeeded; its revision is unknown.
      // Compare the task as it is now with the saved text, and warn when it differs.
      const issueNow = issue.issue
      if (issueNow.body !== draft.start || issueNow.title !== draft.titleStart) {
        bodyConflict = true
      }
      bodyRevision = issueNow.content_revision
    }
    editingBody = true
    void tick().then(() => checkBodyConflict(uid))
  }

  // A failed save may have been a conflict, and a returned draft may be old: compare the refreshed task with
  // what the edit began from.
  function checkBodyConflict(uid: string): void {
    if (
      issue.issue.uid === uid &&
      (issue.issue.content_revision !== bodyRevision ||
        issue.issue.title !== bodyTitleStart ||
        issue.issue.body !== bodyStart)
    ) {
      bodyConflict = true
      bodyRevision = issue.issue.content_revision
    }
  }

  function bodyFailed(uid: string): (draft: BodyDraft) => boolean {
    return (draft) => {
      if (disposed || issue.issue.uid !== uid || editingBody) return false
      restoreBody(draft)
      return true
    }
  }

  $effect(() => {
    const uid = issue.issue.uid
    if (uid === lastIssueUID) return
    untrack(() => {
      if (lastIssueUID !== null) parkBody(lastIssueUID)
      lastIssueUID = uid
      bodyEpoch += 1
      editingTitle = false
      titleConflict = false
      editingBody = false
      bodyConflict = false
      savingTitle = false
      savingBody = false
      cancelingTitle = false
      pendingTitleResetUID = null
      pendingTitleResetGeneration = null
      pendingBodyResetUID = null
      pendingBodyResetGeneration = null
      pendingBodyResetValue = undefined
      const draft = drafts.bodies.take(uid, bodyFailed(uid))
      dismissedBody = draft?.dismissed ? draft : undefined
      if (draft && !draft.dismissed) restoreBody(draft)
      const title = drafts.form('title', uid)
      // A title saved just before its reply was lost isn't an unsent edit.
      const unsent = title && title.text.trim() !== issue.issue.title ? title : undefined
      dismissedTitle = unsent?.dismissed ? unsent : undefined
      if (unsent && !unsent.dismissed) restoreTitle(unsent)
    })
  })

  $effect(
    () => () =>
      untrack(() => {
        disposed = true
        if (lastIssueUID !== null) parkBody(lastIssueUID)
      }),
  )

  // Mirror the open edit to storage. After the task-switch effect, so a stored
  // draft is restored before this sees an empty editor.
  $effect(() => {
    const uid = issue.issue.uid
    if (uid !== lastIssueUID) return
    const draft = bodySnapshot(uid)
    const title = titleSnapshot(uid)
    untrack(() => {
      drafts.sync('body', uid, draft)
      drafts.keepForm('title', uid, title)
    })
  })

  $effect(() => {
    const nextGeneration = draftFenceGeneration
    if (lastDraftFenceGeneration === null) {
      lastDraftFenceGeneration = nextGeneration
      return
    }
    if (nextGeneration === lastDraftFenceGeneration) return
    lastDraftFenceGeneration = nextGeneration
    recurrenceDialogs?.closeAll()
  })

  $effect(() => {
    const nextGeneration = draftResetGeneration
    if (lastDraftResetGeneration === null) {
      lastDraftResetGeneration = nextGeneration
      return
    }
    if (nextGeneration === lastDraftResetGeneration) return
    lastDraftResetGeneration = nextGeneration
    const uid = issue.issue.uid
    if (pendingTitleResetUID === uid && pendingTitleResetGeneration !== nextGeneration) {
      resetTitleDraft()
    }
    if (pendingBodyResetUID === uid && pendingBodyResetGeneration !== nextGeneration) {
      endSavedBodyEdit()
    }
  })

  function resetTitleDraft(): void {
    editingTitle = false
    cancelingTitle = false
    titleDraft = ''
    pendingTitleResetUID = null
    pendingTitleResetGeneration = null
  }

  // Text typed after the save stays, now measured from the saved task.
  function endSavedBodyEdit(): void {
    const posted = pendingBodyResetValue!
    const typed = editingBody ? bodyDraft : posted
    resetBodyDraft()
    if (typed === posted) return
    restoreBody({
      text: typed,
      start: posted,
      titleStart: bodyTitleStart,
      conflict: false,
    })
  }

  function resetBodyDraft(): void {
    editingBody = false
    bodyDraft = ''
    bodyConflict = false
    pendingBodyResetUID = null
    pendingBodyResetGeneration = null
    pendingBodyResetValue = undefined
  }

  const blocker = $derived(issue.issue.open_blocked_by?.[0])
  const blockerTitleFromCatalog = $derived(
    issueCatalog.find((task) => task.uid === blocker?.uid)?.title,
  )
  let fetchedBlockerTitle = $state<{ uid: string; title: string }>()
  $effect(() => {
    const uid = blocker?.uid
    const qualifiedID = blocker?.qualified_id
    if (!uid || !qualifiedID || blockerTitleFromCatalog) {
      if (fetchedBlockerTitle?.uid !== uid) fetchedBlockerTitle = undefined
      return
    }

    let active = true
    void searchReferences(qualifiedID)
      .then((references) => {
        if (!active) return
        const match = references.find((reference) => reference.uid === uid)
        if (match) fetchedBlockerTitle = { uid, title: match.title }
      })
      .catch(() => {})
    return () => {
      active = false
    }
  })
  const blockerTitle = $derived(
    blockerTitleFromCatalog ??
      (fetchedBlockerTitle && fetchedBlockerTitle.uid === blocker?.uid
        ? fetchedBlockerTitle.title
        : ''),
  )
  const due = $derived(deadlineDate(issue.issue))
  const lateDays = $derived(
    due
      ? Math.round((Date.parse(`${today}T00:00:00Z`) - Date.parse(`${due}T00:00:00Z`)) / 86400000)
      : 0,
  )
  const closeEvent = $derived(issue.effective_close_event)
  function actorName(actor: string): string {
    return actor === selfActor ? 'You' : actor
  }
  function closingProof(event: KataTaskEvent): string[] {
    const evidence = event.payload?.evidence
    if (!Array.isArray(evidence)) return []
    return evidence.flatMap((item: unknown) => {
      if (!item || typeof item !== 'object') return []
      const value = item as Record<string, unknown>
      const fields: Record<string, string> = {
        test: 'command',
        commit: 'sha',
        pr: 'url',
        external: 'account',
      }
      if (typeof value.type !== 'string') return []
      if (value.type === 'reviewed-paths' && Array.isArray(value.paths))
        return value.paths.filter((path): path is string => typeof path === 'string')
      const field = fields[value.type]
      return field && typeof value[field] === 'string' ? [value[field]] : []
    })
  }

  function startEditingTitle(): void {
    if (actionsDisabled) return
    cancelingTitle = false
    const kept = dismissedTitle
    dismissedTitle = undefined
    if (kept && kept.text.trim() !== issue.issue.title) {
      restoreTitle(kept)
      queueMicrotask(() => titleInput?.focus())
      return
    }
    titleDraft = issue.issue.title
    titleStart = issue.issue.title
    titleBodyStart = issue.issue.body
    titleRevision = issue.issue.content_revision
    titleConflict = false
    editingTitle = true
    queueMicrotask(() => {
      titleInput?.focus()
      titleInput?.select()
    })
  }

  async function commitTitle(): Promise<void> {
    if (actionsDisabled || savingTitle) return
    if (cancelingTitle) {
      cancelingTitle = false
      editingTitle = false
      return
    }
    const next = titleDraft.trim()
    if (!next || next === issue.issue.title) {
      editingTitle = false
      return
    }
    const mutationUID = issue.issue.uid
    const resetGeneration = draftResetGeneration
    const sent = titleDraft
    savingTitle = true
    try {
      const result = await onEditIssue(mutationUID, {
        title: next,
        ...(titleRevision === undefined ? {} : { expected_content_revision: titleRevision }),
      })
      if (result === true) {
        // This editor may be gone by now; a saved title must not return as unsent.
        drafts.saved('title', mutationUID, sent)
        if (issue.issue.uid !== mutationUID) return
        if (draftResetGeneration !== resetGeneration) {
          resetTitleDraft()
        } else {
          pendingTitleResetUID = mutationUID
          pendingTitleResetGeneration = resetGeneration
        }
      } else {
        await tick()
        checkTitleConflict(mutationUID)
      }
    } finally {
      savingTitle = false
    }
  }

  function handleTitleKeydown(event: KeyboardEvent): void {
    if (isComposingKey(event)) return
    if (event.key === 'Enter') {
      event.preventDefault()
      void commitTitle()
    } else if (event.key === 'Escape') {
      event.preventDefault()
      dismissTitle()
    }
  }

  function closeTitle(kept: TitleDraft | undefined): void {
    if (savingTitle || actionsDisabled) return
    dismissedTitle = kept
    cancelingTitle = true
    editingTitle = false
    titleConflict = false
  }

  function dismissTitle(): void {
    const draft = titleDraft.trim() ? titleSnapshot(issue.issue.uid) : undefined
    closeTitle(draft && { ...draft, dismissed: true })
  }

  function startEditingBody(): void {
    if (actionsDisabled) return
    drafts.bodies.discard(issue.issue.uid)
    const kept = dismissedBody
    dismissedBody = undefined
    if (kept && pendingBodyResetValue === undefined && kept.text !== issue.issue.body) {
      restoreBody(kept)
      queueMicrotask(() => bodyTextarea?.focus())
      return
    }
    bodyDraft = kept?.text ?? pendingBodyResetValue ?? issue.issue.body
    bodyStart = issue.issue.body
    bodyTitleStart = issue.issue.title
    bodyRevision = issue.issue.content_revision
    bodyConflict = false
    editingBody = true
    queueMicrotask(() => bodyTextarea?.focus())
  }

  async function commitBody(): Promise<void> {
    if (actionsDisabled || savingBody) return
    const next = bodyDraft
    if (next === issue.issue.body) {
      editingBody = false
      return
    }
    const mutationUID = issue.issue.uid
    const resetGeneration = draftResetGeneration
    const epoch = bodyEpoch
    const token = {}
    saveToken = token
    savingBody = true
    try {
      const result = await onEditIssue(mutationUID, {
        body: next,
        ...(bodyRevision === undefined ? {} : { expected_content_revision: bodyRevision }),
      })
      if (epoch !== bodyEpoch || disposed) {
        drafts.bodies.settle(mutationUID, token, result === true)
        return
      }
      if (result === true) {
        if (draftResetGeneration !== resetGeneration) {
          resetBodyDraft()
        } else {
          pendingBodyResetUID = mutationUID
          pendingBodyResetGeneration = resetGeneration
          pendingBodyResetValue = next
        }
      } else {
        await tick()
        if (epoch === bodyEpoch) checkBodyConflict(mutationUID)
      }
    } finally {
      if (epoch === bodyEpoch) savingBody = false
    }
  }

  function closeBody(kept: BodyDraft | undefined): void {
    if (savingBody || actionsDisabled) return
    dismissedBody = kept
    editingBody = false
    bodyConflict = false
  }

  function dismissBody(): void {
    const draft = bodySnapshot(issue.issue.uid)
    closeBody(draft && { ...draft, dismissed: true })
  }

  let detailFrame: HTMLDivElement | null = $state(null)

  function handleBodyKeydown(event: KeyboardEvent): void {
    if (isComposingKey(event)) return
    if (event.key === 'Escape') {
      event.preventDefault()
      dismissBody()
    } else if ((event.metaKey || event.ctrlKey) && event.key === 'Enter') {
      event.preventDefault()
      void commitBody()
    }
  }
</script>

<div class="kata-detail-frame" bind:this={detailFrame}>
  <section
    class="kata-detail"
    aria-label="Task detail"
    aria-busy={actionsDisabled || detailInert}
    inert={detailInert}
    {@attach overlayScrollbars({ axis: 'both', host: detailFrame })}
  >
    <fieldset class="mutation-controls">
      <header class="detail-top">
        <div class="detail-heading">
          <div class="detail-kicker">
            <CopyValue
              value={issue.issue.short_id}
              label="task ID"
              ariaLabel={`Copy task ID ${issue.issue.short_id}`}
            />
          </div>
          <div class="detail-actions">
            {#if onOpenGraph}
              <button
                type="button"
                class="graph-toggle"
                aria-label="Graph"
                aria-pressed={graphOpen}
                onclick={() => (graphOpen ? onCloseGraph?.() : onOpenGraph?.(issue.issue))}
                ><NetworkIcon size={14} strokeWidth={1.9} aria-hidden="true" />Graph</button
              >
            {/if}
            {#key issue.issue.uid}<IssueStateDialog
                bind:this={stateDialog}
                {issue}
                {drafts}
                {searchReferences}
                disabled={actionsDisabled || detailInert}
                {onCloseIssue}
                {onReopenIssue}
                {evidenceOptional}
                error={mutationError}
              />{/key}
          </div>
        </div>
        <h2 aria-label={issue.issue.title}>
          {#if editingTitle}
            <span class="title-editor">
              <input
                class="title-edit"
                aria-label="Edit title"
                bind:this={titleInput}
                bind:value={titleDraft}
                disabled={savingTitle || actionsDisabled}
                onkeydown={handleTitleKeydown}
                onblur={(event) => {
                  const discarding =
                    event.relatedTarget !== null && event.relatedTarget === discardTitleButton
                  if (!titleConflict && !discarding) void commitTitle()
                }}
                {@attach (input: HTMLInputElement) => escapeLayer(dismissTitle, input)}
              />
              {#if titleSnapshot(issue.issue.uid)}
                <button
                  type="button"
                  class="ghost-button"
                  bind:this={discardTitleButton}
                  disabled={savingTitle || actionsDisabled}
                  onmousedown={(event) => event.preventDefault()}
                  onclick={() => closeTitle(undefined)}>Discard</button
                >
              {/if}
            </span>
          {:else}
            <button
              type="button"
              class="title-button"
              aria-label="Edit title"
              disabled={actionsDisabled || detailInert}
              onclick={startEditingTitle}>{issue.issue.title}</button
            >
          {/if}
        </h2>
        {#if attention.length > 0}
          <Notice tone="warning" live={false} title="Needs attention" class="detail-attention">
            <div class="attention-row">
              <ul class="attention-list">
                {#each attention as reason (reason.key ?? reason.kind)}
                  <li>{reason.text}</li>
                {/each}
              </ul>
              {#if onMarkHandled && !authorityBlocked}
                <Button
                  size="sm"
                  label="Mark handled"
                  disabled={actionsDisabled}
                  focusableWhenDisabled
                  onclick={markHandled}
                />
              {/if}
            </div>
          </Notice>
        {/if}
        {#if titleConflict}
          <Notice tone="error" class="detail-conflict">
            {#snippet icon()}<CircleAlertIcon size={14} aria-hidden="true" />{/snippet}
            {issue.issue.title !== titleStart
              ? `Someone renamed this to "${issue.issue.title}" while you were editing.`
              : 'Someone changed this task while you were editing.'} Press Enter to save yours, or discard
            it to keep theirs.
          </Notice>
        {/if}
        {#if issue.issue.status === 'closed'}
          {@const reason = closeEvent?.payload?.reason ?? issue.issue.closed_reason ?? 'done'}
          <p class="state-line">
            <span class="state-icon" class:state-icon--done={reason === 'done'} aria-hidden="true"
              >{#if reason === 'done'}<CircleCheckIcon size={14} />{:else}<CircleSlashIcon
                  size={14}
                />{/if}</span
            >{closeEvent
              ? describeResolution(closeEvent)
              : (closedReasonLabel(issue.issue.closed_reason) ?? 'Closed')}{#if closeEvent}
              · {actorName(closeEvent.actor)}{/if}{#if issue.issue.closed_at}
              · {formatDay(issue.issue.closed_at)}{/if}
          </p>
          {#if typeof closeEvent?.payload?.message === 'string'}<p class="state-detail">
              {closeEvent.payload.message}
            </p>{/if}
          {#if closeEvent}{#each closingProof(closeEvent) as proof, index (index)}<p
                class="state-detail state-detail--code"
              >
                {proof}
              </p>{/each}{/if}
          {#if closeEvent}{#each closingAttachments(closeEvent, issue.issue.metadata) as attachment, index (index)}<p
                class="state-detail"
              >
                {#if attachment.href}<a href={attachment.href}>{attachment.label}</a
                  >{:else}{attachment.label}{/if}
              </p>{/each}{/if}
        {:else if blocker || (due && lateDays > 0)}
          <p class="state-line">
            {#if blocker}
              <span class="state-icon state-icon--warning" aria-hidden="true"
                ><TriangleAlertIcon size={14} /></span
              >Blocked by <code>{blocker.short_id}</code>
              {blockerTitle}{#if (issue.issue.open_blocked_by?.length ?? 0) > 1}, +{issue.issue
                  .open_blocked_by!.length - 1} more{/if}
            {/if}
            {#if due && lateDays > 0}
              {#if blocker}<span class="state-separator" aria-hidden="true">·</span>{/if}
              <span class="state-icon state-icon--danger" aria-hidden="true"
                ><CircleAlertIcon size={14} /></span
              >{`Due ${formatDay(due)}, ${lateDays} ${lateDays === 1 ? 'day' : 'days'} late`}
            {/if}
          </p>
        {/if}
        <p class="created-line">
          Created {formatDay(issue.issue.created_at)} by
          <span class="created-person"
            ><Avatar name={issue.issue.author} size={16} decorative />{actorName(
              issue.issue.author,
            )}</span
          >
          · Updated {timeAgo(issue.issue.updated_at)}
        </p>
        <CreationAttribution creation={projectIssueDetail(issue).issue.creation} />
      </header>
    </fieldset>

    <IssueProperties
      {issue}
      {ownerOptions}
      actionsDisabled={actionsDisabled || detailInert}
      {administrativeActionsAllowed}
      onMove={() => void moveDialog?.open()}
      onCreateRecurrence={() => recurrenceDialogs?.openCreateRecurrence()}
      canCreateRecurrence={administrativeActionsAllowed && canCreateRecurrence}
      repeats={administrativeActionsAllowed && visibleRecurrences.length ? repeats : undefined}
      {draftResetGeneration}
      {draftFenceGeneration}
      {onPatchMetadata}
      {onAssignOwner}
      {onClaimAssignment}
      {onUnassignOwner}
      {onSetPriority}
      {onAddLabel}
      {onRemoveLabel}
    />

    <fieldset class="mutation-controls">
      <DetailSection
        title="Description"
        empty={editingBody || issue.issue.body ? undefined : 'No description'}
      >
        {#snippet actions()}
          {#if !editingBody}
            <button
              type="button"
              class="text-button"
              aria-label="Edit description"
              disabled={actionsDisabled || detailInert}
              onclick={startEditingBody}
            >
              <PencilIcon size={13} strokeWidth={1.8} aria-hidden="true" />
              <span>Edit</span>
            </button>
          {/if}
        {/snippet}
        {#if editingBody}
          {#if bodyConflict}
            <Notice tone="error" class="detail-conflict">
              {#snippet icon()}<CircleAlertIcon size={14} aria-hidden="true" />{/snippet}
              Someone changed this task while you were editing. Save again to keep your description, or
              discard it to keep the current version.
            </Notice>
          {/if}
          <textarea
            class="body-edit"
            aria-label="Edit description"
            rows="8"
            bind:this={bodyTextarea}
            bind:value={bodyDraft}
            disabled={savingBody || actionsDisabled}
            onkeydown={handleBodyKeydown}
            {@attach (textarea: HTMLTextAreaElement) => escapeLayer(dismissBody, textarea)}
          ></textarea>
          <div class="body-edit-actions">
            <span>Cmd/Ctrl+Enter saves</span>
            <div>
              {#if bodySnapshot(issue.issue.uid)}
                <button
                  type="button"
                  class="ghost-button"
                  disabled={savingBody || actionsDisabled}
                  onclick={() => closeBody(undefined)}>Discard</button
                >
              {/if}
              <button
                type="button"
                class="ghost-button"
                disabled={savingBody || actionsDisabled}
                onclick={dismissBody}>Cancel</button
              >
              <button
                type="button"
                class="accent-button"
                disabled={savingBody || actionsDisabled}
                onclick={() => {
                  void commitBody()
                }}
              >
                {savingBody ? 'Saving…' : 'Save'}
              </button>
            </div>
          </div>
        {:else}
          <Markdown source={issue.issue.body} class="body-display" />
        {/if}
      </DetailSection>

      <Checklist
        {issue}
        disabled={actionsDisabled}
        {draftResetGeneration}
        {draftFenceGeneration}
        {onPatchMetadata}
      />
    </fieldset>

    {#key issue.issue.uid}
      <IssueLinks
        {issue}
        {issueCatalog}
        {searchReferences}
        {linkFilters}
        {onLinkFiltersChange}
        actionsDisabled={actionsDisabled || detailInert}
        {draftFenceGeneration}
        {onEditIssue}
        {onSelectIssue}
      />
      <div>
        <IssueAttachments
          {attachments}
          showEmpty
          baseURL={`/api/v1/projects/${issue.issue.project_id}/issues/${issue.issue.uid}/attachments`}
          issueRef={issue.issue.qualified_id}
          {daemonName}
          fetchAttachment={fetchAttachmentBlob}
          uploadAttachment={onUploadAttachment
            ? (file: File) => onUploadAttachment(issue.issue.uid, file)
            : undefined}
          {attachmentsEnabled}
          actionsDisabled={actionsDisabled || detailInert}
          {docbankMissing}
        />
      </div>
      <div>
        <Comments
          {selfActor}
          {selectedCommentUID}
          {navigationActive}
          {pending}
          {issue}
          {searchReferences}
          {actionsDisabled}
          {draftResetGeneration}
          {draftFenceGeneration}
          {drafts}
          {onAddComment}
          commentError={mutationError}
          onOpenComment={(
            uid: string,
            commentUID: string,
            returnComment: IssueNavigationTarget['returnComment'],
          ) => void onSelectIssue?.({ uid, commentUID, returnComment })}
        />
      </div>
      <IssueHistory {events} {selfActor} metadata={issue.issue.metadata} {pending} />
    {/key}
  </section>
</div>

{#snippet repeats()}
  {#each visibleRecurrences as recurrence (recurrence.uid)}
    <span class="rule">{recurrence.template_title} · {formatRRule(recurrence.rrule)}</span>
    {#if seriesStopped(recurrence)}
      <span class="stopped">Stopped. Reopen this task and mark it done to continue.</span>
    {/if}
  {/each}
{/snippet}

<MoveIssueDialog
  bind:this={moveDialog}
  {issue}
  {projects}
  {movePending}
  allowMove={administrativeActionsAllowed && !actionsDisabled && !detailInert}
  {onMoveIssue}
  error={mutationError}
/>

<RecurrenceDialogs
  bind:this={recurrenceDialogs}
  selectedIssue={issue}
  recurrences={selectedRecurrences}
  actor=""
  disabled={actionsDisabled || !administrativeActionsAllowed}
  {draftFenceGeneration}
  onCreate={onCreateRecurrence}
/>

<style>
  /* A 24px line centers the rule on the row label, like the other values. */
  .rule {
    line-height: 24px;
  }
  .stopped {
    flex-basis: 100%;
    color: var(--text-muted);
  }
  .kata-detail-frame {
    display: flex;
    flex: 1 1 auto;
    min-width: 0;
    min-height: 0;
    overflow: hidden;
  }
  /* Sections stack 24px apart; the header block keeps its own tighter
     rhythm. */
  .kata-detail {
    display: flex;
    flex-direction: column;
    gap: 24px;
    flex: 1 1 auto;
    min-width: 0;
    min-height: 0;
    overflow: auto;
    background: var(--bg-surface);
    padding: 0 16px 32px;
    container-type: inline-size;
    container-name: kata-detail;
  }
  .mutation-controls {
    display: contents;
  }
  .detail-top {
    display: grid;
    gap: 2px;
    min-width: 0;
  }
  .detail-top :global(.detail-conflict) {
    margin: 2px 0 6px;
  }
  .detail-top :global(.detail-attention) {
    margin: 4px 0 8px;
  }
  .attention-row {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: 8px;
  }
  .attention-list {
    margin: 0;
    padding-left: 1.1em;
    overflow-wrap: anywhere;
  }
  /* The 48px header band, level with the list's header beside it; the title
     starts 8px under it. */
  .detail-heading {
    box-sizing: border-box;
    display: flex;
    align-items: center;
    justify-content: space-between;
    min-height: 48px;
    padding-top: 8px;
    gap: 12px;
    margin-bottom: 6px;
  }
  .detail-kicker,
  .detail-actions {
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .detail-kicker {
    gap: 4px;
    min-width: 0;
  }
  /* A labelled secondary button, pressed while the graph shows. */
  .graph-toggle {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    height: 28px;
    padding: 0 12px;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-surface);
    color: var(--text-primary);
    font: inherit;
    font-size: var(--font-size-md);
    white-space: nowrap;
    cursor: pointer;
  }
  /* Header actions are 28px controls, Complete… included. */
  .detail-actions :global(.kit-button),
  .attention-row :global(.kit-button) {
    min-height: 28px;
    padding: 0 12px;
    font-size: var(--font-size-md);
    font-weight: var(--font-weight-normal);
  }
  .graph-toggle:hover,
  .graph-toggle[aria-pressed='true'] {
    background: var(--bg-surface-hover);
  }
  h2 {
    margin: 0 0 6px;
    font-size: var(--font-size-xl);
    font-weight: var(--font-weight-semibold);
    line-height: 1.25;
  }
  /* The title edits in place: the button and its input share one box that
     hangs its border and padding into the inset, so the text stays put and
     clicking shows only the border and caret. */
  .title-button,
  .title-edit {
    box-sizing: border-box;
    display: block;
    width: calc(100% + 18px);
    margin: -3px -9px;
    border: 1px solid transparent;
    border-radius: var(--radius-md);
    padding: 2px 8px;
    font: inherit;
    line-height: inherit;
  }
  .title-button {
    background: transparent;
    color: var(--text-primary);
    text-align: left;
    cursor: pointer;
  }
  .title-button:hover:not(:disabled) {
    background: var(--bg-surface-hover);
  }
  .title-editor {
    display: flex;
    align-items: center;
    gap: 16px;
  }
  .title-edit {
    flex: 1;
    min-width: 0;
    border-color: var(--border-default);
    background: var(--bg-primary);
    color: var(--text-primary);
  }
  .state-line,
  .state-detail,
  .created-line {
    margin: 0;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    line-height: 18px;
  }
  .state-detail {
    padding-left: 18px;
    overflow-wrap: anywhere;
  }
  .state-detail--code,
  .state-line code {
    font-family: var(--font-mono);
  }
  /* Each state carries its mark: blocked an amber warning, overdue a red
     alert, Done a green check, other resolutions a muted slashed circle. */
  .state-icon {
    display: inline-flex;
    margin-inline-end: 4px;
    vertical-align: -2px;
    color: var(--text-muted);
  }
  .state-icon--done {
    color: var(--accent-green);
  }
  .state-icon--warning {
    color: var(--accent-amber);
  }
  .state-icon--danger {
    color: var(--accent-red);
  }
  .state-separator {
    padding-inline: 6px;
    color: var(--text-muted);
  }
  .created-person {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    vertical-align: bottom;
  }
  .text-button {
    border: 0;
    border-radius: var(--radius-md);
    background: transparent;
    color: var(--text-secondary);
    display: inline-flex;
    align-items: center;
    gap: 4px;
    height: 24px;
    padding: 0 8px;
    font: inherit;
    font-size: var(--font-size-md);
    cursor: pointer;
  }
  .text-button:hover {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }
  /* A heading inside the description reads below the section's own. */
  .kata-detail :global(.body-display :is(h1, h2, h3, h4)) {
    margin: 0 0 8px;
    font-size: var(--font-size-lg);
    font-weight: var(--font-weight-semibold);
  }
  .kata-detail :global(.body-display) {
    font-size: var(--font-size-md);
  }
  .body-edit {
    box-sizing: border-box;
    display: block;
    width: calc(100% + 18px);
    margin: -7px -9px 0;
    resize: vertical;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-primary);
    color: var(--text-primary);
    font: inherit;
    font-size: var(--font-size-md);
    padding: 6px 8px;
  }
  /* Without this the field's upward pull covers the warning above it. */
  :global(.detail-conflict + .body-edit) {
    margin-top: 8px;
  }
  .body-edit-actions {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    margin-top: 8px;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }
  .body-edit-actions div {
    display: inline-flex;
    gap: 8px;
  }
  /* Cancel is quiet; Save finishes the edit, so it is the primary. */
  .ghost-button,
  .accent-button {
    height: 28px;
    border: 1px solid transparent;
    border-radius: var(--radius-md);
    background: transparent;
    color: var(--text-secondary);
    font: inherit;
    font-size: var(--font-size-md);
    padding: 0 12px;
    cursor: pointer;
  }
  .title-editor .ghost-button {
    font-weight: var(--font-weight-normal);
  }
  .ghost-button:hover:not(:disabled) {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }
  .accent-button {
    border-color: var(--accent-blue);
    background: var(--accent-blue);
    color: var(--bg-surface);
  }
  @container kata-detail (max-width: 480px) {
    .detail-heading {
      flex-wrap: wrap;
    }
  }
</style>
