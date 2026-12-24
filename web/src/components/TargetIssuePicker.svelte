<script lang="ts">
  import { Typeahead, type TypeaheadOption } from '@kenn-io/kit-ui'
  import { tick } from 'svelte'
  import type { UIIssueReference } from '../lib/api/generated'

  interface Props {
    /** The task being closed, which cannot be its own target. */
    qualifiedId: string
    value: string
    searchReferences: (query: string, project?: string) => Promise<UIIssueReference[]>
    disabled?: boolean | undefined
  }

  let { qualifiedId, value = $bindable(), searchReferences, disabled = false }: Props = $props()

  let options = $state<TypeaheadOption[]>([])
  let loading = $state(false)
  let error = $state('')
  let query = ''
  let searchGeneration = 0
  let root = $state<HTMLDivElement>()

  async function search(next: string): Promise<void> {
    const generation = ++searchGeneration
    query = next
    loading = true
    error = ''
    // The list also reports an empty query as it closes, when nothing needs results.
    await tick()
    if (generation !== searchGeneration) return
    if (!root?.querySelector('input')) {
      loading = false
      return
    }
    try {
      const project = qualifiedId.slice(0, qualifiedId.lastIndexOf('#'))
      const results = await searchReferences(next, project)
      if (generation !== searchGeneration) return
      const wanted = next.trim().toLowerCase()
      const rank = (task: UIIssueReference) =>
        task.short_id.toLowerCase() !== wanted ? 2 : task.project_name === project ? 0 : 1
      options = results
        .filter((task) => task.qualified_id !== qualifiedId)
        .sort((a, b) => rank(a) - rank(b))
        .map((task) => {
          const id = task.project_name === project ? `#${task.short_id}` : task.qualified_id
          return {
            name: task.qualified_id,
            label: task.title,
            meta: task.status === 'closed' ? `${id} · closed` : id,
            displayLabel: `${task.qualified_id} ${task.title}`,
          }
        })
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

<div bind:this={root} class="target-issue-picker" class:empty={value === ''}>
  <Typeahead
    {options}
    {value}
    {loading}
    {error}
    {disabled}
    remote
    placeholder="Target issue"
    fallbackLabel="Search tasks or paste an ID"
    emptyLabel="No matching tasks"
    onquery={(next) => void search(next)}
    onselect={select}
  />
</div>

<style>
  .target-issue-picker {
    min-width: 0;
    --typeahead-max-width: none;
    --typeahead-control-height: 34px;
    --typeahead-control-font-size: var(--font-size-sm);
    --typeahead-control-padding: 0 10px;
  }

  /* The same field as the completion note. */
  .target-issue-picker :global(.kit-typeahead__trigger),
  .target-issue-picker :global(.kit-typeahead__input) {
    border: 1px solid var(--border-default);
    border-radius: 6px;
    background: var(--bg-primary);
    box-shadow: none;
  }

  .target-issue-picker :global(.kit-typeahead__trigger:focus-visible),
  .target-issue-picker :global(.kit-typeahead__input:focus) {
    outline: var(--focus-ring);
    outline-offset: 1px;
  }

  .target-issue-picker.empty :global(.kit-typeahead__trigger) {
    color: var(--text-muted);
  }
</style>
