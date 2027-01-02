<script lang="ts">
  import { Checkbox, Disclosure, InlineRename, isComposingKey, IconButton } from '@kenn-io/kit-ui'
  import DetailSection from './DetailSection.svelte'
  import PlusIcon from '@lucide/svelte/icons/plus'
  import PencilIcon from '@lucide/svelte/icons/pencil'
  import XIcon from '@lucide/svelte/icons/x'

  import type { KataTaskChecklistItem, KataTaskDetail } from '../lib/kata/types'
  import { createULID } from '../lib/ulid'

  interface Props {
    issue: KataTaskDetail
    disabled?: boolean
    draftResetGeneration?: number
    draftFenceGeneration?: number
    onPatchMetadata: (uid: string, patch: Record<string, unknown>) => boolean | Promise<boolean>
  }

  let {
    issue,
    disabled = false,
    draftResetGeneration = 0,
    draftFenceGeneration = 0,
    onPatchMetadata,
  }: Props = $props()

  let checklistPending = $state(false)
  let checklistDraft = $state('')
  let addingItem = $state(false)
  /** `list` is the whole saved checklist when the item shares its ID, and null otherwise. */
  let renaming = $state<{ id: string; key: string; text: string; list: string | null } | null>(null)
  let checklistInput: HTMLInputElement | null = $state(null)
  let trackedUID = $state<string | null>(null)
  let lastDraftResetGeneration = $state<number | null>(null)
  let lastDraftFenceGeneration = $state<number | null>(null)
  let pendingDraftResetUID = $state<string | null>(null)
  let pendingDraftResetGeneration = $state<number | null>(null)

  interface ChecklistRow {
    key: string
    index: number
    item: KataTaskChecklistItem
  }

  // Another Kata server can store a checklist with repeated IDs or other
  // values. Edits change one position in the saved list and keep the rest.
  const savedValue = $derived<unknown>(issue.issue.metadata.checklist)
  const saved = $derived<readonly unknown[]>(Array.isArray(savedValue) ? savedValue : [])
  // Adding an item would replace a saved value that is not a list.
  const unreadable = $derived(savedValue != null && !Array.isArray(savedValue))
  const rows = $derived.by((): ChecklistRow[] => {
    const keys = Object.create(null) as Record<string, true>
    return saved.flatMap((value, index) => {
      const item = value as KataTaskChecklistItem | null
      if (typeof item?.id !== 'string' || typeof item.text !== 'string') return []
      if (typeof item.done !== 'boolean') return []
      let key = item.id
      while (keys[key]) key += `:${index}`
      keys[key] = true
      return [{ key, index, item }]
    })
  })

  function hasUniqueID(id: string): boolean {
    return rows.filter(({ item }) => item.id === id).length === 1
  }

  // Items that share an ID can't be told apart once the list changes, so any
  // change ends the rename of one. Otherwise only a change to the item itself
  // does, or another item that takes its ID.
  function stillRenaming({ id, key, text, list }: NonNullable<typeof renaming>): boolean {
    if (list !== null) return JSON.stringify(saved) === list
    return hasUniqueID(id) && rows.some((row) => row.key === key && row.item.text === text)
  }

  const renamingKey = $derived(
    renaming && (checklistPending || stillRenaming(renaming)) ? renaming.key : null,
  )
  $effect(() => {
    if (renaming && renamingKey === null) renaming = null
  })
  const doneItems = $derived(rows.filter(({ item }) => item.done))
  const openItems = $derived(rows.filter(({ item }) => !item.done))

  $effect(() => {
    const uid = issue.issue.uid
    if (trackedUID === null) {
      trackedUID = uid
      return
    }
    if (uid === trackedUID) return
    trackedUID = uid
    checklistDraft = ''
    renaming = null
    checklistPending = false
    pendingDraftResetUID = null
    pendingDraftResetGeneration = null
  })

  $effect(() => {
    const nextGeneration = draftFenceGeneration
    if (lastDraftFenceGeneration === null) {
      lastDraftFenceGeneration = nextGeneration
      return
    }
    if (nextGeneration === lastDraftFenceGeneration) return
    lastDraftFenceGeneration = nextGeneration
    resetChecklistDraft()
  })

  $effect(() => {
    const nextGeneration = draftResetGeneration
    if (lastDraftResetGeneration === null) {
      lastDraftResetGeneration = nextGeneration
      return
    }
    if (nextGeneration === lastDraftResetGeneration) return
    lastDraftResetGeneration = nextGeneration
    if (
      pendingDraftResetUID === issue.issue.uid &&
      pendingDraftResetGeneration !== nextGeneration
    ) {
      resetChecklistDraft()
    }
  })

  /** Replaces the saved item behind a row, or removes it when change returns nothing. */
  function editedChecklist(
    key: string,
    change: (item: KataTaskChecklistItem) => KataTaskChecklistItem | undefined,
  ): readonly unknown[] {
    const row = rows.find((candidate) => candidate.key === key)
    if (!row) return saved
    const edited = change(row.item)
    return saved.toSpliced(row.index, 1, ...(edited ? [edited] : []))
  }

  function resetChecklistDraft(): void {
    checklistDraft = ''
    renaming = null
    pendingDraftResetUID = null
    pendingDraftResetGeneration = null
    queueMicrotask(() => checklistInput?.focus())
  }

  async function guarded(work: () => boolean | Promise<boolean>): Promise<boolean> {
    if (disabled || checklistPending) return false
    checklistPending = true
    try {
      return await work()
    } finally {
      checklistPending = false
    }
  }

  async function toggleChecklistItem(key: string, done: boolean): Promise<void> {
    const uid = issue.issue.uid
    await guarded(() =>
      onPatchMetadata(uid, {
        checklist: editedChecklist(key, (item) => ({ ...item, done })),
      }),
    )
  }

  async function removeChecklistItem(key: string): Promise<void> {
    const uid = issue.issue.uid
    await guarded(() => onPatchMetadata(uid, { checklist: editedChecklist(key, () => undefined) }))
  }

  // The issue view reports a failure, so the field gets no message.
  async function renameChecklistItem(key: string, text: string): Promise<false | void> {
    if (!text || renamingKey !== key) return false
    const uid = issue.issue.uid
    const changed = await guarded(() =>
      onPatchMetadata(uid, {
        checklist: editedChecklist(key, (item) => ({ ...item, text })),
      }),
    )
    if (!changed) return false
  }

  function renameButton(key: string): HTMLElement | null {
    return document.getElementById(`checklist-${key}`)?.querySelector('.row-rename') ?? null
  }

  async function addChecklistItem(): Promise<void> {
    const text = checklistDraft.trim()
    if (!text || unreadable) return
    const mutationUID = issue.issue.uid
    const resetGeneration = draftResetGeneration
    const changed = await guarded(() =>
      onPatchMetadata(mutationUID, {
        checklist: [...saved, { id: createULID(), text, done: false }],
      }),
    )
    if (!changed || issue.issue.uid !== mutationUID) return
    if (draftResetGeneration !== resetGeneration) {
      resetChecklistDraft()
    } else {
      pendingDraftResetUID = mutationUID
      pendingDraftResetGeneration = resetGeneration
    }
  }

  function handleChecklistKeydown(event: KeyboardEvent): void {
    if (event.key === 'Enter' && !isComposingKey(event)) {
      event.preventDefault()
      void addChecklistItem()
    }
  }
</script>

{#snippet checklistRow({ key, item }: ChecklistRow)}
  <div class="checklist-row" class:done={item.done} id={`checklist-${key}`}>
    {#if renamingKey === key}
      <InlineRename
        name={item.text}
        ariaLabel="Rename checklist item"
        {disabled}
        onsave={(text) => renameChecklistItem(key, text)}
        onclose={() => (renaming = null)}
        returnFocus={() => renameButton(key)}
      />
    {:else}
      <Checkbox
        class="checklist-item"
        checked={item.done}
        disabled={disabled || checklistPending}
        label={item.text}
        onchange={(done) => void toggleChecklistItem(key, done)}
      />
      <IconButton
        size="sm"
        class="row-remove row-rename"
        ariaLabel={`Rename ${item.text}`}
        disabled={disabled || checklistPending}
        onclick={() => {
          const list = hasUniqueID(item.id) ? null : JSON.stringify(saved)
          renaming = { id: item.id, key, text: item.text, list }
        }}><PencilIcon size={13} aria-hidden="true" /></IconButton
      >
    {/if}
    <IconButton
      size="sm"
      tone="danger"
      class="row-remove"
      ariaLabel={`Remove ${item.text}`}
      disabled={disabled || checklistPending}
      onclick={() => void removeChecklistItem(key)}
      ><XIcon size={13} strokeWidth={1.9} /></IconButton
    >
  </div>
{/snippet}
<DetailSection
  title="Checklist"
  count={rows.length > 0 ? `${doneItems.length} of ${rows.length} done` : undefined}
  hideBody={rows.length === 0 && !addingItem && !unreadable}
>
  {#snippet actions()}
    {#if rows.length === 0 && !addingItem && !unreadable}
      <button
        type="button"
        class="section-action"
        disabled={disabled || checklistPending}
        onclick={() => {
          addingItem = true
          queueMicrotask(() => checklistInput?.focus())
        }}>Add item</button
      >
    {/if}
  {/snippet}
  {#if openItems.length}<div class="checklist-items">
      {#each openItems as row (row.key)}{@render checklistRow(row)}{/each}
    </div>{/if}
  {#if unreadable}<p class="checklist-unreadable">
      This checklist can't be read.
    </p>{:else if addingItem}<div class="checklist-add">
      <PlusIcon size={14} aria-hidden="true" />
      <input
        bind:this={checklistInput}
        aria-label="New checklist item"
        placeholder="Add item"
        bind:value={checklistDraft}
        disabled={disabled || checklistPending}
        onkeydown={handleChecklistKeydown}
      />
      <button
        type="button"
        class="add-checklist-button"
        disabled={disabled || checklistPending || checklistDraft.trim() === ''}
        onclick={() => void addChecklistItem()}>Add</button
      >
    </div>{:else}
    <button
      type="button"
      class="checklist-add add-item"
      disabled={disabled || checklistPending}
      onclick={() => {
        addingItem = true
        queueMicrotask(() => checklistInput?.focus())
      }}><PlusIcon size={14} aria-hidden="true" />Add item</button
    >
  {/if}
  {#if doneItems.length}
    <Disclosure variant="plain" title={`${doneItems.length} done`}>
      <div class="checklist-items">
        {#each doneItems as row (row.key)}{@render checklistRow(row)}{/each}
      </div>
    </Disclosure>
  {/if}
</DetailSection>

<style>
  .checklist-unreadable {
    margin: 0;
    color: var(--text-muted);
  }

  .checklist-items {
    display: grid;
  }

  /* A record row: the box starts at the pane inset and the highlight runs
     to the pane's edges. */
  .checklist-row,
  .checklist-add {
    min-height: 32px;
    margin-inline: -16px;
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 2px 16px;
  }

  .checklist-row:hover,
  .checklist-add:hover:not(:disabled),
  .checklist-add:focus-within {
    background: var(--bg-surface-hover);
  }

  :global(.checklist-item) {
    flex: 1;
    min-width: 0;
  }

  :global(.checklist-item .kit-checkbox__label) {
    color: var(--text-primary);
  }

  .checklist-row.done :global(.checklist-item .kit-checkbox__label) {
    color: var(--text-muted);
    text-decoration: line-through;
  }

  /* Row actions stay hidden until the row is hovered or they receive
     keyboard focus; a screen that can't hover shows them always. */
  .checklist-row :global(.row-remove) {
    color: var(--text-secondary);
    opacity: 0;
  }

  .checklist-row:hover :global(.row-remove),
  .checklist-row :global(.row-remove:focus-visible) {
    opacity: 1;
  }

  @media (hover: none) {
    .checklist-row :global(.row-remove) {
      opacity: 1;
    }
  }

  .checklist-add {
    width: calc(100% + 32px);
    color: var(--text-secondary);
  }

  .add-item {
    border: 0;
    background: transparent;
    font: inherit;
    font-size: var(--font-size-sm);
    text-align: left;
    cursor: pointer;
  }

  .checklist-add :global(svg) {
    flex: none;
    color: var(--text-muted);
  }

  .checklist-add input {
    flex: 1;
    min-width: 0;
    height: 24px;
    border: 0;
    background: transparent;
    color: var(--text-primary);
    font: inherit;
    font-size: var(--font-size-sm);
    padding: 0;
  }

  .checklist-add input:focus {
    outline: none;
  }

  .add-checklist-button {
    min-height: 24px;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-primary);
    color: var(--text-secondary);
    font: inherit;
    font-size: var(--font-size-sm);
    padding: 0 8px;
    cursor: pointer;
  }

  .add-checklist-button:disabled {
    cursor: default;
    opacity: var(--opacity-disabled);
  }

  .add-checklist-button:not(:disabled):hover {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }
</style>
