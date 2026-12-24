<script lang="ts">
  import { untrack } from 'svelte'
  import CircleAlertIcon from '@lucide/svelte/icons/circle-alert'
  import TriangleAlertIcon from '@lucide/svelte/icons/triangle-alert'
  import { CopyCommand, SegmentedControl } from '@kenn-io/kit-ui'
  import { formatRelativeTime, formatTimestamp } from '@kenn-io/kit-ui/utils/time'
  import {
    getProjectFederationStatus,
    type FederationProjectStatus,
    type FederationSyncRetry,
    type FederationSyncRetryReason,
  } from '../lib/api/generated'
  import { markColor } from '../lib/marks'
  import SyncChip from './SyncChip.svelte'

  interface Props {
    projectID: number
    projectUID: string
    refreshGeneration?: number
  }
  let { projectID, projectUID, refreshGeneration = 0 }: Props = $props()
  let status = $state<FederationProjectStatus>()
  let loading = $state(true)
  let reading = $state(false)
  let error = $state(false)
  let refresh: ((manual?: boolean) => void) | undefined
  let identity = $derived(`${projectID}:${projectUID}`)
  let counts = $derived.by(() => {
    const result: Record<string, number> = {}
    for (const artifact of status?.embedding?.artifacts ?? []) {
      if (['generated', 'reused', 'incompatible', 'stored_unindexed'].includes(artifact.state))
        result[artifact.state] = (result[artifact.state] ?? 0) + 1
    }
    return result
  })

  let shell = $state<'bash' | 'powershell'>('bash')
  let open = $state(false)
  // The runner holds off contacting the hub; a disabled project has no runner.
  let held = $derived(status?.enabled ? status.sync_retry : undefined)
  let tone = $derived.by<'danger' | 'warning' | 'neutral'>(() => {
    if (error) return 'warning'
    if (status?.has_sync_error) return 'danger'
    if (status && status.pending_push_count > 0) return 'warning'
    if (held) return 'warning'
    return 'neutral'
  })
  let visible = $derived(error || status !== undefined)
  let chipLabel = $derived.by(() => {
    if (error || !status) return 'Sync status unavailable'
    if (status.has_sync_error) return 'Sync failed'
    if (!status.enabled) return 'Sync disabled'
    if (status.pending_push_count > 0) return `${status.pending_push_count} to sync`
    return held ? 'Sync delayed' : 'No changes to send'
  })

  // The panel opens on the state the chip names: a failure, with any changes
  // still waiting, comes first; what to run about it comes under it.
  let stateLine = $derived.by(() => {
    if (!status) return ''
    const pending = status.pending_push_count
    const state = status.has_sync_error
      ? 'Sync failed'
      : !status.enabled
        ? 'Sync disabled'
        : held
          ? 'Sync delayed'
          : ''
    if (state)
      return pending > 0
        ? `${state} · ${pending} ${pending === 1 ? 'change' : 'changes'} waiting`
        : state
    if (pending > 0) return `${pending} ${pending === 1 ? 'change' : 'changes'} waiting to sync`
    return 'No changes to send'
  })

  // Why the runner holds off and when it contacts the hub again.
  let retryLine = $derived.by(() => {
    if (!held) return ''
    const reasons: Record<FederationSyncRetryReason, string> = {
      refused: 'Hub refused the credential',
      unavailable: held.http_status === 0 ? 'No answer from hub' : 'Hub busy or unavailable',
      relay_cross_project_links: 'Relay hub refused cross-project links',
    }
    return `${reasons[held.reason]}, ${attemptText(held)}`
  })

  // A narrow screen wraps before the date, not inside it.
  function attemptTime(at: string) {
    return formatTimestamp(at).replaceAll(' ', '\u00a0')
  }

  // A recorded time stays until that attempt finishes, so it can already be past.
  // A project held only by its hub's cooldown has made no attempt of its own, and
  // that cooldown holds only its downloads.
  function attemptText({ next_attempt_at: at, failures }: FederationSyncRetry) {
    if (Date.parse(at) <= Date.now()) return 'retry due'
    const next = failures === 0 ? 'next download attempt' : 'next attempt'
    return `${next} ${attemptTime(at)}`
  }

  // Who this project syncs with, by the hub's host rather than a role.
  let hubLine = $derived.by(() => {
    if (!status) return ''
    if (status.role === 'hub') return 'Other servers sync with this one'
    if (!status.hub_url) return 'Syncs with a hub'
    try {
      return `Syncs with ${new URL(status.hub_url).host}`
    } catch {
      return 'Syncs with a hub'
    }
  })

  // Only the counts that aren't zero, in one line.
  let artifactSummary = $derived(
    [
      ['generated', 'generated'],
      ['reused', 'reused'],
      ['incompatible', 'incompatible'],
      ['stored_unindexed', 'without index'],
    ]
      .filter(([state]) => (counts[state!] ?? 0) > 0)
      .map(([state, label]) => `${counts[state!]} ${label}`)
      .join(' · '),
  )

  function resetView(): void {
    status = undefined
    loading = true
    error = false
    reading = false
  }

  $effect(() => {
    void identity
    const [id, uid] = untrack(() => [projectID, projectUID] as const)
    let current: AbortController | undefined
    let disposed = false
    // Coalesce refreshes during a read into one follow-up.
    let pending = false
    resetView()

    async function read(manual = false): Promise<void> {
      if (document.hidden) return
      if (current) {
        if (!manual) {
          pending = true
          return
        }
        current.abort()
        current = undefined
      }
      pending = false
      loading = manual || (loading && !error)
      reading = true
      const abort = new AbortController()
      current = abort
      const finish = () => {
        clearTimeout(timeout)
        if (current !== abort) return
        current = undefined
        if (disposed) return
        loading = false
        reading = false
        if (pending) {
          pending = false
          void read()
        }
      }
      const timeout = setTimeout(() => {
        status = undefined
        error = true
        abort.abort()
        finish()
      }, 120_000)
      abort.signal.addEventListener('abort', () => clearTimeout(timeout), { once: true })
      try {
        const result = await getProjectFederationStatus(
          { projectId: id },
          { compact: true, omit_errors: true },
          {
            signal: abort.signal,
            onResponse: (raw) => {
              if (raw.status >= 400 && raw.status < 500 && !abort.signal.aborted && !disposed) {
                status = undefined
                error = true
                loading = true
              }
            },
          },
        )
        if (abort.signal.aborted || disposed) return
        if (result.status !== 200) throw new Error()
        const found = result.data.statuses.find(
          (entry) => entry.project_id === id && entry.project_uid === uid,
        )
        if (result.data.statuses.length && !found) throw new Error()
        if (found && found.role !== 'hub' && found.role !== 'spoke' && found.role !== 'standalone')
          throw new Error()
        status = found?.role === 'hub' || found?.role === 'spoke' ? found : undefined
        if (!status) open = false
        error = false
      } catch {
        if (!abort.signal.aborted && !disposed) {
          status = undefined
          error = true
        }
      } finally {
        finish()
      }
    }
    refresh = (manual) => void read(manual)
    return () => {
      disposed = true
      current?.abort()
      refresh = undefined
    }
  })

  $effect(() => {
    void projectID
    void projectUID
    void refreshGeneration
    untrack(() => refresh?.())
  })
</script>

{#snippet toneIcon()}
  {#if tone === 'danger'}
    <CircleAlertIcon size={14} aria-hidden="true" />
  {:else}
    <TriangleAlertIcon size={14} aria-hidden="true" />
  {/if}
{/snippet}

{#if visible}
  <SyncChip
    {tone}
    label={chipLabel}
    title="Project sync"
    busy={reading}
    icon={tone === 'neutral' ? undefined : toneIcon}
    bind:open
  >
    <header class="sync-panel-header">
      <strong class="sync-panel-title"
        >{#if status?.project_name}<span
            class="project-mark"
            style:background={markColor(status.project_name)}
          ></span>{/if}Project sync</strong
      >
      <button type="button" class="sync-refresh" disabled={loading} onclick={() => refresh?.(true)}
        >Refresh</button
      >
    </header>
    {#if loading}
      <span role="status">Loading sync status…</span>
    {:else if error}
      <span role="status">Sync status unavailable. Refresh to try again.</span>
    {:else if status}
      <div class="sync-state">
        <strong role="status">{stateLine}</strong>
        {#if retryLine}<span class="sync-retry">{retryLine}</span>{/if}
        {#if status.enabled}
          <span>{hubLine}</span>
        {/if}
      </div>
      {#if status.has_sync_error}
        {@const bashCommand = `kata federation status --project '${status.project_name.replaceAll("'", "'\\''")}'`}
        {@const powershellName = status.project_name.replace(/['‘’‚‛]/g, '$&$&')}
        {@const legacyName = powershellName.replace(/(\\*)"/g, '$1$1\\"')}
        {@const powershellCommand =
          legacyName === powershellName
            ? `kata federation status --project '${powershellName}'`
            : `kata federation status --project $(if ($PSVersionTable.PSVersion -lt [version]'7.3' -or $PSNativeCommandArgumentPassing -eq 'Legacy') { '${legacyName}' } else { '${powershellName}' })`}
        <div class="sync-attention">
          <span>Connect the Kata CLI to this daemon with your own credential, then run:</span>
          <span class="sync-note"
            >For a remote daemon, select it with its --daemon profile or KATA_SERVER.</span
          >
          {#if bashCommand === powershellCommand}
            <CopyCommand command={bashCommand} />
          {:else}
            <SegmentedControl
              class="shell-switch"
              ariaLabel="Shell"
              options={[
                { value: 'bash', label: 'Bash/Zsh' },
                { value: 'powershell', label: 'PowerShell' },
              ]}
              value={shell}
              onchange={(value) => (shell = value as 'bash' | 'powershell')}
            />
            <CopyCommand
              width="fill"
              label={shell === 'bash' ? 'Bash/Zsh command' : 'PowerShell command'}
              command={shell === 'bash' ? bashCommand : powershellCommand}
            />
          {/if}
          <span class="sync-note"
            >Project readers need daemon API 0.49.0 or later; owners can use older daemons.</span
          >
        </div>
      {/if}
      {#if status.last_successful_sync_at || status.credential_status || status.embedding}
        <dl class="sync-facts">
          {#if status.last_successful_sync_at}
            <dt>Last sync</dt>
            <dd>
              <time
                datetime={status.last_successful_sync_at}
                title={new Date(status.last_successful_sync_at).toLocaleString()}
                >{formatRelativeTime(status.last_successful_sync_at)}</time
              >
            </dd>
          {/if}
          {#if status.credential_status}
            <dt>Credential</dt>
            <dd>{status.credential_status}</dd>
          {/if}
          {#if status.embedding}
            <dt>Embeddings</dt>
            <dd>{status.embedding.state}</dd>
            <dt>Producer</dt>
            <dd>
              {#if status.embedding.producer}
                <code>{status.embedding.producer.producer_instance_uid}</code>
              {:else}
                None selected
              {/if}
            </dd>
            {#if status.embedding.producer}
              <dt>Model</dt>
              <dd>
                {status.embedding.producer.recipe.model}, {status.embedding.producer.recipe
                  .dimensions} dimensions
              </dd>
            {/if}
            {#if artifactSummary}
              <dt>Stored</dt>
              <dd>{artifactSummary}</dd>
            {/if}
            <dt>Retained</dt>
            <dd>
              {status.embedding.artifacts.length} of {status.embedding.artifact_limit} embeddings{status
                .embedding.limited
                ? ', limited'
                : ''}
            </dd>
          {/if}
        </dl>
      {/if}
    {/if}
  </SyncChip>
{/if}

<style>
  .sync-panel-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-4);
    color: var(--text-primary);
  }
  /* A quiet text button whose label lines up with the panel's right edge. */
  .sync-refresh {
    margin: calc(-1 * var(--space-1)) calc(-1 * var(--space-3));
    padding: var(--space-1) var(--space-3);
    border-radius: var(--radius-sm);
    color: var(--text-secondary);
  }
  .sync-refresh:hover:not(:disabled) {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }
  .sync-refresh:disabled {
    cursor: default;
    color: var(--text-muted);
  }
  .sync-state {
    display: flex;
    flex-direction: column;
    gap: var(--space-2);
    color: var(--text-primary);
  }
  .sync-state strong {
    font-weight: var(--font-weight-medium);
  }
  .sync-retry {
    margin-bottom: var(--space-2);
    color: var(--text-secondary);
  }
  .sync-attention {
    display: flex;
    flex-direction: column;
    gap: var(--space-3);
    min-width: 0;
    color: var(--text-primary);
  }
  .sync-attention :global(.shell-switch) {
    align-self: flex-start;
  }
  .sync-note {
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
  }
  .sync-facts dt {
    color: var(--text-secondary);
  }
</style>
