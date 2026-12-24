<script lang="ts">
  import { tick, type Snippet } from 'svelte'
  import ChevronDownIcon from '@lucide/svelte/icons/chevron-down'
  import {
    Chip,
    autoReposition,
    dismissable,
    floatingPopoverStyle,
    overlayScrollbars,
  } from '@kenn-io/kit-ui'

  // A sync chip in a project header and the panel it opens.
  interface Props {
    tone: 'danger' | 'warning' | 'neutral'
    label: string
    icon?: Snippet | undefined
    title: string
    open: boolean
    busy?: boolean
    children: Snippet
  }
  let { tone, label, icon, title, open = $bindable(), busy, children }: Props = $props()

  // The chip's host: placement measures it, and Escape focuses its button.
  let trigger = $state<HTMLDivElement>()
  let panel = $state<HTMLDivElement>()
  let panelStyle = $state('')

  $effect(() => {
    if (!open) return
    const cleanups = [
      dismissable({
        owners: () => [trigger, panel],
        dismiss: () => {
          open = false
        },
        escapeFocus: () => trigger?.querySelector('button'),
      }),
      autoReposition(() => [panel, trigger?.parentElement], position),
    ]
    return () => cleanups.forEach((cleanup) => cleanup())
  })

  function position(): void {
    if (!trigger || !panel) return
    panelStyle = floatingPopoverStyle({
      trigger: trigger.getBoundingClientRect(),
      viewportWidth: window.innerWidth,
      viewportHeight: window.innerHeight,
      popoverWidth: panel.offsetWidth,
      popoverHeight: panel.offsetHeight,
      align: 'start',
    })
  }

  async function toggle(): Promise<void> {
    open = !open
    if (!open) return
    await tick()
    position()
    if (open) panel?.focus()
  }
</script>

<div class="sync-chip" aria-busy={busy} bind:this={trigger}>
  <Chip interactive uppercase={false} {tone} expanded={open} onclick={() => void toggle()}>
    {#if icon}<span class="chip-icon">{@render icon()}</span>{/if}{label}
    {#snippet trailing()}<ChevronDownIcon size={14} aria-hidden="true" />{/snippet}
  </Chip>
  {#if open}
    <div
      bind:this={panel}
      class="sync-panel kit-popover-card"
      style={panelStyle}
      role="dialog"
      aria-label={title}
      tabindex="-1"
      {@attach overlayScrollbars({ axis: 'y' })}
    >
      {@render children()}
    </div>
  {/if}
</div>

<style>
  .sync-chip {
    display: inline-flex;
    min-width: 0;
  }
  .chip-icon {
    margin-inline-end: var(--space-2);
  }
  .sync-panel {
    position: fixed;
    z-index: var(--z-popover);
    display: flex;
    flex-direction: column;
    gap: var(--space-5);
    /* As wide as its longest line, from 360px up to 560px; a command longer
       than that wraps inside its own box. */
    width: max-content;
    min-width: min(360px, calc(100vw - var(--space-6)));
    max-width: min(560px, calc(100vw - var(--space-6)));
    max-height: calc(100vh - var(--space-6));
    overflow-y: auto;
    padding: var(--space-6);
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    overflow-wrap: anywhere;
  }
  .sync-panel :global(.sync-panel-title) {
    display: inline-flex;
    align-items: center;
    gap: var(--space-3);
    color: var(--text-primary);
    font-weight: var(--font-weight-semibold);
  }
  /* The same square mark the sidebar shows beside the project. */
  .sync-panel :global(.project-mark) {
    flex: 0 0 10px;
    width: 10px;
    height: 10px;
    border-radius: 3px;
  }
  .sync-panel :global(.sync-facts) {
    display: grid;
    grid-template-columns: max-content minmax(0, 1fr);
    gap: var(--space-2) var(--space-6);
    margin: 0;
    padding-top: var(--space-5);
    border-top: 1px solid var(--border-default);
  }
  .sync-panel :global(.sync-facts dd) {
    margin: 0;
    min-width: 0;
    color: var(--text-primary);
  }
</style>
