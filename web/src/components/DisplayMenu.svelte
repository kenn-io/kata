<script lang="ts">
  // The Display button and its popover, shared by the list and the board so
  // both layouts keep their view options in one place.
  import SlidersHorizontalIcon from '@lucide/svelte/icons/sliders-horizontal'
  import { Popover } from '@kenn-io/kit-ui'
  import type { Snippet } from 'svelte'

  interface Props {
    children: Snippet
  }

  let { children }: Props = $props()
</script>

<div class="display-menu">
  <Popover
    ariaLabel="Display"
    align="end"
    padding="none"
    maxWidth="calc(100vw - 16px)"
    class="display-menu__panel"
  >
    {#snippet trigger({ toggle })}
      <button type="button" aria-label="Display" title="Display" onclick={toggle}>
        <SlidersHorizontalIcon size={14} strokeWidth={2} aria-hidden="true" />
        <span class="action-label">Display</span>
      </button>
    {/snippet}
    {@render children()}
  </Popover>
</div>

<style>
  .display-menu {
    flex-shrink: 0;
  }

  .display-menu button {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: var(--space-2);
    height: 24px;
    padding: 0 9px;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-surface);
    color: var(--text-secondary);
    font: inherit;
    font-size: var(--font-size-sm);
    font-weight: var(--font-weight-medium);
    white-space: nowrap;
    cursor: pointer;
  }

  .display-menu button:hover,
  .display-menu button:focus-visible,
  .display-menu button:global([aria-expanded='true']) {
    border-color: var(--text-muted);
    color: var(--text-primary);
  }

  .display-menu :global(.display-menu__panel) {
    display: flex;
    flex-direction: column;
    gap: 16px;
    min-width: 240px;
    padding: var(--space-5);
  }

  .display-menu :global(.display-menu__section) {
    display: flex;
    flex-direction: column;
    gap: 8px;
  }

  .display-menu :global(.display-menu__title) {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-weight: var(--font-weight-medium);
  }

  @container list (max-width: 420px) {
    .action-label {
      display: none;
    }
  }
</style>
