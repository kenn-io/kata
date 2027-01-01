<script lang="ts">
  import type { Snippet } from 'svelte'
  import ChevronDownIcon from '@lucide/svelte/icons/chevron-down'
  import { Chip, Popover } from '@kenn-io/kit-ui'

  // A sync chip in a project header and the panel it opens.
  interface Props {
    tone: 'danger' | 'warning' | 'neutral'
    label: string
    icon?: Snippet | undefined
    title: string
    busy?: boolean
    children: Snippet
  }
  let { tone, label, icon, title, busy, children }: Props = $props()
</script>

<!-- Directly in the header row, which the panel follows when text beside the chip changes. -->
<Popover
  ariaLabel={title}
  padding="none"
  maxWidth="min(560px, calc(100vw - var(--space-6)))"
  class="sync-panel"
>
  {#snippet trigger({ open, toggle })}
    <div class="sync-chip" aria-busy={busy}>
      <Chip interactive uppercase={false} {tone} expanded={open} onclick={toggle}>
        {#if icon}<span class="chip-icon">{@render icon()}</span>{/if}{label}
        {#snippet trailing()}<ChevronDownIcon size={14} aria-hidden="true" />{/snippet}
      </Chip>
    </div>
  {/snippet}
  {@render children()}
</Popover>

<style>
  .sync-chip {
    display: inline-flex;
    min-width: 0;
  }
  .chip-icon {
    margin-inline-end: var(--space-2);
  }
  :global(.kit-popover.kit-popover-card.sync-panel) {
    display: flex;
    flex-direction: column;
    gap: var(--space-5);
    /* As wide as its longest line, from 360px up to 560px; a command longer
       than that wraps inside its own box. */
    min-width: min(360px, calc(100vw - var(--space-6)));
    padding: var(--space-6);
    color: var(--text-secondary);
  }
  :global(.sync-panel .sync-panel-title) {
    display: inline-flex;
    align-items: center;
    gap: var(--space-3);
    color: var(--text-primary);
    font-weight: var(--font-weight-semibold);
  }
  /* The same square mark the sidebar shows beside the project. */
  :global(.sync-panel .project-mark) {
    flex: 0 0 10px;
    width: 10px;
    height: 10px;
    border-radius: 3px;
  }
  :global(.sync-panel .sync-facts) {
    display: grid;
    grid-template-columns: max-content minmax(0, 1fr);
    gap: var(--space-2) var(--space-6);
    margin: 0;
    padding-top: var(--space-5);
    border-top: 1px solid var(--border-default);
  }
  :global(.sync-panel .sync-facts dd) {
    margin: 0;
    min-width: 0;
    color: var(--text-primary);
  }
</style>
