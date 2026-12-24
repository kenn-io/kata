<script lang="ts">
  import { Typeahead, type TypeaheadOption } from '@kenn-io/kit-ui'
  import type { UIIssueReference } from '../lib/api/generated'

  interface Props {
    /** The task being closed, which cannot be its own target. */
    qualifiedId: string
    value: string
    searchReferences: (query: string) => Promise<UIIssueReference[]>
    disabled?: boolean | undefined
  }

  let { qualifiedId, value = $bindable(), searchReferences, disabled = false }: Props = $props()

  let options = $state<TypeaheadOption[]>([])
  let loading = $state(false)
  let error = $state('')
  let query = ''
  let searchGeneration = 0

  async function search(next: string): Promise<void> {
    const generation = ++searchGeneration
    query = next
    loading = true
    error = ''
    try {
      const results = await searchReferences(next)
      if (generation !== searchGeneration) return
      const wanted = next.trim().toLowerCase()
      const project = qualifiedId.slice(0, qualifiedId.lastIndexOf('#'))
      const rank = (task: UIIssueReference) =>
        task.short_id.toLowerCase() !== wanted ? 2 : task.project_name === project ? 0 : 1
      options = results
        .filter((task) => task.qualified_id !== qualifiedId)
        .sort((a, b) => rank(a) - rank(b))
        .map((task) => ({
          name: task.qualified_id,
          label: task.title,
          meta: task.qualified_id,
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
  }
</style>
