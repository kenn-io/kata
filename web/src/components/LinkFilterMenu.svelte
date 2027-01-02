<script lang="ts">
  import { Checkbox, Popover } from '@kenn-io/kit-ui'
  import FunnelIcon from '@lucide/svelte/icons/funnel'
  import {
    KATA_LINK_RELATIONS,
    type KataLinkFilters,
    type KataLinkRelation,
  } from '../lib/kata/linkFilters'

  interface Props {
    filters: KataLinkFilters
    onChange: (next: KataLinkFilters) => void
  }

  let { filters, onChange }: Props = $props()

  const relationLabels: Record<KataLinkRelation, string> = {
    parent: 'Parent',
    child: 'Child',
    blocks: 'Blocks',
    blocked_by: 'Blocked by',
    related: 'Related',
  }

  function changeStatus(status: 'open' | 'closed', checked: boolean): void {
    onChange({ ...filters, statuses: { ...filters.statuses, [status]: checked } })
  }

  function changeRelation(relation: KataLinkRelation, checked: boolean): void {
    onChange({ ...filters, relations: { ...filters.relations, [relation]: checked } })
  }
</script>

<Popover
  ariaLabel="Link filters"
  align="end"
  padding="none"
  width="220px"
  maxWidth="calc(100vw - 16px)"
>
  {#snippet trigger({ toggle })}
    <button type="button" class="link-filter-trigger" aria-label="Filter links" onclick={toggle}>
      <FunnelIcon size={12} strokeWidth={2} aria-hidden="true" />
      <span>Filters</span>
    </button>
  {/snippet}
  <div class="link-filter-panel">
    <fieldset>
      <legend>Task state</legend>
      <Checkbox
        label="Open"
        checked={filters.statuses.open}
        onchange={(checked) => changeStatus('open', checked)}
      />
      <Checkbox
        label="Closed"
        checked={filters.statuses.closed}
        onchange={(checked) => changeStatus('closed', checked)}
      />
    </fieldset>
    <fieldset>
      <legend>Relationship</legend>
      {#each KATA_LINK_RELATIONS as relation (relation)}
        <Checkbox
          label={relationLabels[relation]}
          checked={filters.relations[relation]}
          onchange={(checked) => changeRelation(relation, checked)}
        />
      {/each}
    </fieldset>
  </div>
</Popover>

<style>
  .link-filter-trigger {
    min-height: 26px;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-sm);
    background: var(--bg-surface);
    color: var(--text-muted);
    display: inline-flex;
    align-items: center;
    gap: var(--space-2);
    padding: 3px 8px;
    font: inherit;
    font-size: var(--font-size-xs);
    cursor: pointer;
  }

  .link-filter-trigger:hover,
  .link-filter-trigger:global([aria-expanded='true']) {
    border-color: var(--accent-blue);
    color: var(--text-primary);
  }

  .link-filter-trigger:focus-visible {
    outline: var(--focus-ring);
    outline-offset: 2px;
  }

  .link-filter-panel {
    padding: 10px;
    display: grid;
    gap: var(--space-4);
  }

  fieldset {
    min-width: 0;
    border: 0;
    margin: 0;
    padding: 0;
    display: grid;
    gap: var(--space-3);
  }

  legend {
    margin: 0 0 3px;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-weight: var(--font-weight-medium);
  }
</style>
