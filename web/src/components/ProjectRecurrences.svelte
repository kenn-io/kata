<script lang="ts">
  import { Chip, Popover } from '@kenn-io/kit-ui'
  import { listRecurrences } from '../lib/api/generated/default/default'
  import type {
    KataCreateRecurrenceInput,
    KataPatchRecurrenceInput,
    KataRecurrence,
  } from '../lib/kata/types'
  import { formatNextOccurrence, formatRRule } from '../lib/recurrence/rrule'
  import RecurrenceDialogs from './RecurrenceDialogs.svelte'

  interface Props {
    projectID: number
    actor: string
    disabled?: boolean
    draftFenceGeneration?: number
    refreshKey?: number | string
    onCreate: (projectID: number, input: KataCreateRecurrenceInput) => Promise<void>
    onPatch: (
      recurrence: KataRecurrence,
      input: KataPatchRecurrenceInput,
      etag: string,
    ) => Promise<void>
    onDelete: (recurrence: KataRecurrence) => Promise<void>
  }
  let {
    projectID,
    actor,
    disabled = false,
    draftFenceGeneration = 0,
    refreshKey = 0,
    onCreate,
    onPatch,
    onDelete,
  }: Props = $props()
  let recurrences = $state<KataRecurrence[]>([])
  let readError = $state(false)
  let dialogs:
    | {
        openEditRecurrence: (r: KataRecurrence) => void
        openDeleteRecurrence: (r: KataRecurrence) => void
      }
    | undefined = $state()
  let generation = 0

  async function refresh(id: number): Promise<void> {
    const current = ++generation
    try {
      const result = await listRecurrences({ projectId: id })
      if (result.status !== 200 || !Array.isArray(result.data.recurrences))
        throw new Error('Could not load repeating tasks')
      if (current === generation) {
        recurrences = result.data.recurrences as KataRecurrence[]
        readError = false
      }
    } catch {
      if (current === generation) readError = true
    }
  }
  $effect(() => {
    const id = projectID
    void refreshKey
    void refresh(id)
    return () => {
      generation++
    }
  })
  async function patch(
    recurrence: KataRecurrence,
    input: KataPatchRecurrenceInput,
    etag: string,
  ): Promise<void> {
    try {
      await onPatch(recurrence, input, etag)
    } catch (error) {
      await refresh(projectID)
      throw error
    }
  }
  async function stop(recurrence: KataRecurrence): Promise<void> {
    try {
      await onDelete(recurrence)
    } catch (error) {
      await refresh(projectID)
      throw error
    }
  }
</script>

{#if readError}
  <span role="alert"
    >Could not load repeating tasks. <button onclick={() => void refresh(projectID)}>Retry</button
    ></span
  >
{/if}
{#if recurrences.length}
  <Popover
    ariaLabel="Repeating tasks"
    padding="none"
    width="min(340px, calc(100vw - 24px))"
    maxWidth="none"
    onopenchange={(open) => {
      if (open) void refresh(projectID)
    }}
  >
    {#snippet trigger({ open, toggle })}
      <Chip interactive expanded={open} onclick={toggle}
        >↻ {recurrences.length} repeating {recurrences.length === 1 ? 'task' : 'tasks'}</Chip
      >
    {/snippet}
    <div class="list">
      {#each recurrences as recurrence (recurrence.uid)}
        <div class="row">
          <strong>{recurrence.template_title}</strong>
          <span
            >{formatRRule(recurrence.rrule)} · {formatNextOccurrence(
              recurrence.next_occurrence_key,
            )}</span
          >
          {#if recurrence.last_materialized_uid}<span
              >Latest task <code>{recurrence.last_materialized_uid}</code></span
            >{/if}
          {#if !disabled}<div>
              <button onclick={() => dialogs?.openEditRecurrence(recurrence)}>Edit</button>
              <button onclick={() => dialogs?.openDeleteRecurrence(recurrence)}
                >Stop repeating…</button
              >
            </div>{/if}
        </div>
      {/each}
    </div>
  </Popover>
{/if}
<RecurrenceDialogs
  bind:this={dialogs}
  selectedIssue={null}
  {recurrences}
  {actor}
  {disabled}
  {draftFenceGeneration}
  {onCreate}
  onPatch={patch}
  onDelete={stop}
/>

<style>
  .list {
    display: grid;
    gap: 12px;
    padding: 16px;
  }
  .row {
    display: grid;
    gap: 4px;
  }
  .row span {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  .row code {
    overflow-wrap: anywhere;
  }
  .row button {
    color: var(--accent-blue);
  }
</style>
