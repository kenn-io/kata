<script lang="ts">
  import { Typeahead, type TypeaheadOption } from '@kenn-io/kit-ui'
  import { untrack } from 'svelte'
  import type { UIIssueReference } from '../lib/api/generated'

  interface Props {
    /** The task being closed, which cannot be its own target. */
    qualifiedId: string
    /** That task's project, searched first. */
    projectUid: string
    value: string
    searchReferences: (query: string, projectUID?: string) => Promise<UIIssueReference[]>
    disabled?: boolean | undefined
  }

  let {
    qualifiedId,
    projectUid,
    value = $bindable(),
    searchReferences,
    disabled = false,
  }: Props = $props()

  let options = $state<TypeaheadOption[]>([])
  let loading = $state(false)
  let error = $state('')
  let query = ''
  let searchGeneration = 0

  // A kept target arrives as a bare ID, so search for it to show its title.
  $effect(() => {
    const kept = value
    untrack(() => {
      if (kept && !options.some((task) => task.name === kept)) void search(kept)
    })
  })

  async function search(next: string): Promise<void> {
    const generation = ++searchGeneration
    query = next
    loading = true
    error = ''
    try {
      const results = await searchReferences(next, projectUid)
      if (generation !== searchGeneration) return
      options = results
        .filter((task) => task.qualified_id !== qualifiedId)
        .map((task) => ({
          name: task.qualified_id,
          label: task.title,
          meta: task.status === 'closed' ? `${task.qualified_id} · closed` : task.qualified_id,
          displayLabel: `${task.qualified_id} ${task.title}`,
        }))
    } catch {
      if (generation !== searchGeneration) return
      error = 'Could not search tasks.'
      options = [{ name: 'retry', label: 'Retry' }]
    }
    loading = false
  }

  function select(name: string): boolean {
    if (name === 'retry') {
      void search(query)
      return false
    }
    value = name
    return true
  }
</script>

<div class="target-issue-picker">
  <Typeahead
    {options}
    {value}
    {loading}
    {error}
    {disabled}
    remote
    placeholder="Target issue"
    fallbackLabel={value || 'Search tasks or paste an ID'}
    emptyLabel="No matching tasks"
    onquery={(next) => void search(next)}
    onselect={select}
  />
</div>

<style>
  /* Full width, and as tall as the other fields. */
  .target-issue-picker {
    min-width: 0;
    --typeahead-max-width: none;
    --typeahead-control-height: 34px;
  }
</style>
