<script lang="ts">
  import ListChevronsDownUpIcon from '@lucide/svelte/icons/list-chevrons-down-up'
  import ListChevronsUpDownIcon from '@lucide/svelte/icons/list-chevrons-up-down'

  let {
    expanded,
    disabled = false,
    onclick,
  }: {
    expanded: boolean
    disabled?: boolean
    onclick: () => void
  } = $props()
  const label = $derived(expanded ? 'Collapse all' : 'Expand all')
</script>

<div class="tree-actions" aria-label="Task tree controls">
  <button
    class="tree-action"
    type="button"
    aria-label={`${label} tasks`}
    title={`${label} tasks`}
    {disabled}
    {onclick}
  >
    {#if expanded}
      <ListChevronsDownUpIcon size={13} strokeWidth={2} />
    {:else}
      <ListChevronsUpDownIcon size={13} strokeWidth={2} />
    {/if}
    <span class="action-label">{label}</span>
  </button>
</div>

<style>
  .tree-actions {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-shrink: 0;
  }

  .tree-action {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: var(--space-2);
    height: 24px;
    padding: 0 8px;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-surface);
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    font-weight: var(--font-weight-medium);
    white-space: nowrap;
    cursor: pointer;
  }

  .tree-action:hover:not(:disabled),
  .tree-action:focus-visible {
    border-color: var(--text-muted);
    color: var(--text-primary);
  }

  .tree-action:disabled {
    cursor: default;
    opacity: var(--opacity-disabled);
  }

  @container list (max-width: 420px) {
    .action-label {
      display: none;
    }
  }
</style>
