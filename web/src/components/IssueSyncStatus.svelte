<script lang="ts">
  import { tick, untrack } from 'svelte'
  import ChevronDownIcon from '@lucide/svelte/icons/chevron-down'
  import CircleAlertIcon from '@lucide/svelte/icons/circle-alert'
  import {
    Chip,
    autoReposition,
    dismissable,
    floatingPopoverStyle,
    overlayScrollbars,
  } from '@kenn-io/kit-ui'
  import { formatRelativeTime } from '@kenn-io/kit-ui/utils/time'
  import { getIssueSyncStatus, type IssueSyncStatusOut } from '../lib/api/generated'
  import { markColor } from '../lib/marks'

  interface Props {
    projectID: number
    projectName: string
    refreshGeneration?: number
  }
  let { projectID, projectName, refreshGeneration = 0 }: Props = $props()

  const providerNames: Record<string, string> = {
    github: 'GitHub',
    gitlab: 'GitLab',
    linear: 'Linear',
    notion: 'Notion',
    plane: 'Plane',
    ticktick: 'TickTick',
    todoist: 'Todoist',
    twenty: 'Twenty',
  }

  let status = $state<IssueSyncStatusOut>()
  // The daemon answers per provider, so the first read asks about each of them.
  // Later reads ask about the one this project syncs with, or else GitHub.
  let probed = false
  let open = $state(false)
  let trigger = $state<HTMLDivElement>()
  let panel = $state<HTMLDivElement>()
  let panelStyle = $state('')
  let failing = $derived(Boolean(status?.enabled && status.last_error))
  let title = $derived(`${providerNames[status?.provider ?? ''] ?? status?.provider} sync`)

  async function read(signal: AbortSignal): Promise<void> {
    const asked = status ? [status.provider] : probed ? ['github'] : Object.keys(providerNames)
    try {
      const results = await Promise.all(
        asked.map(async (provider) => {
          const result = await getIssueSyncStatus({ projectId: projectID, provider }, { signal })
          if (result.status !== 200) throw new Error()
          return result.data.status
        }),
      )
      if (signal.aborted) return
      probed = true
      status = results.find((found) => found.state !== 'not_enabled')
      if (!failing) open = false
    } catch {
      // A read that fails says nothing about the sync; the next one asks again.
    }
  }

  $effect(() => {
    void refreshGeneration
    const abort = new AbortController()
    untrack(() => void read(abort.signal))
    return () => abort.abort()
  })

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

{#if status && failing}
  <div class="issue-sync" bind:this={trigger}>
    <Chip interactive uppercase={false} tone="danger" expanded={open} onclick={() => void toggle()}>
      <span class="chip-icon"><CircleAlertIcon size={14} aria-hidden="true" /></span>{title} failed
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
        <strong class="sync-panel-title"
          ><span class="project-mark" style:background={markColor(projectName)}
          ></span>{title}</strong
        >
        <span class="sync-error">{status.last_error}</span>
        <dl class="sync-facts">
          <dt>Last sync</dt>
          <dd>
            {#if status.last_success_at}
              <time
                datetime={status.last_success_at}
                title={new Date(status.last_success_at).toLocaleString()}
                >{formatRelativeTime(status.last_success_at)}</time
              >
            {:else}
              Never
            {/if}
          </dd>
        </dl>
      </div>
    {/if}
  </div>
{/if}

<style>
  .issue-sync {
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
  .sync-panel-title {
    display: inline-flex;
    align-items: center;
    gap: var(--space-3);
    color: var(--text-primary);
    font-weight: var(--font-weight-semibold);
  }
  .project-mark {
    flex: 0 0 10px;
    width: 10px;
    height: 10px;
    border-radius: 3px;
  }
  .sync-error {
    color: var(--text-primary);
    white-space: pre-wrap;
  }
  .sync-facts {
    display: grid;
    grid-template-columns: max-content minmax(0, 1fr);
    gap: var(--space-2) var(--space-6);
    margin: 0;
    padding-top: var(--space-5);
    border-top: 1px solid var(--border-default);
  }
  .sync-facts dd {
    margin: 0;
    min-width: 0;
    color: var(--text-primary);
  }
</style>
