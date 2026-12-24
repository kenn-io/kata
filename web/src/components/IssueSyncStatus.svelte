<script lang="ts">
  import { untrack } from 'svelte'
  import CircleAlertIcon from '@lucide/svelte/icons/circle-alert'
  import { formatRelativeTime } from '@kenn-io/kit-ui/utils/time'
  import { getIssueSyncStatus, type IssueSyncStatusOut } from '../lib/api/generated'
  import { markColor } from '../lib/marks'
  import SyncChip from './SyncChip.svelte'

  interface Props {
    projectID: number
    projectName: string
    refreshGeneration?: number
  }
  let { projectID, projectName, refreshGeneration = 0 }: Props = $props()

  let status = $state<IssueSyncStatusOut>()
  let open = $state(false)
  let failing = $derived(Boolean(status?.enabled && status.last_error))

  async function read(signal: AbortSignal): Promise<void> {
    try {
      const result = await getIssueSyncStatus(
        { projectId: projectID, provider: 'github' },
        { signal },
      )
      if (result.status !== 200 || signal.aborted) return
      status = result.data.status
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
</script>

{#snippet icon()}<CircleAlertIcon size={14} aria-hidden="true" />{/snippet}

{#if status && failing}
  <SyncChip tone="danger" label="GitHub sync failed" title="GitHub sync" {icon} bind:open>
    <strong class="sync-panel-title"
      ><span class="project-mark" style:background={markColor(projectName)}></span>GitHub sync</strong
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
  </SyncChip>
{/if}

<style>
  .sync-error {
    color: var(--text-primary);
    white-space: pre-wrap;
  }
</style>
