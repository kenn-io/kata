<script lang="ts">
  import CircleAlertIcon from '@lucide/svelte/icons/circle-alert'
  import TriangleAlertIcon from '@lucide/svelte/icons/triangle-alert'
  import {
    Button,
    Disclosure,
    Notice,
    SearchByMeaningRow,
    SettingsSection,
    type SearchByMeaningState,
  } from '@kenn-io/kit-ui'
  import { untrack } from 'svelte'

  import { orvalFetch } from '../lib/api/client'
  import {
    getLocalEmbeddings,
    getRestartLocalEmbeddingsUrl,
    getTurnOffLocalEmbeddingsUrl,
    getTurnOnLocalEmbeddingsUrl,
    type LocalEmbeddingsStatus,
    type turnOffLocalEmbeddingsResponse,
    type turnOnLocalEmbeddingsResponse,
  } from '../lib/api/generated'
  import SlashWrap from './SlashWrap.svelte'

  interface Props {
    canAdministerDaemon: boolean
    /**
     * Whether this session may write. Turn off needs it; Turn on and restart
     * also admit an access administrator, such as the bootstrap session.
     */
    writable: boolean
    /**
     * Sends Turn on and Turn off to the daemon serving this page, bypassing the
     * daemon switcher's proxy, which refuses them, with the same sign-in path as reads.
     */
    postFetch: typeof fetch
    /** Host the built-in server downloads to, when the daemon isn't on this computer. */
    remoteHost?: string | undefined
  }

  let { canAdministerDaemon, writable, postFetch, remoteHost = undefined }: Props = $props()

  const pollMs = 2000
  const restartWaitMs = 120_000
  // Ollama shows its status only; switching to the built-in server comes later.
  // The section already says Search by meaning, so the row names its status.
  const labels = { name: 'Status', keepsIndex: '', indexing: 'Preparing {done} of {total} {items}' }
  // Count-free indexing and a saved setting waiting on a restart use the
  // row's one state with no progress bar, so they say only that it's turning on.
  const turningOn: SearchByMeaningState = { kind: 'downloaded' }
  const turningOnLabels = {
    name: 'Status',
    off: 'Turning on',
    downloaded: 'Keyword search works meanwhile',
  }
  const requestFailure = "Couldn't turn on search by meaning. Try again."
  const turnOffFailure = "Couldn't turn off search by meaning. Try again."

  let status = $state<LocalEmbeddingsStatus>()
  let loading = $state(true)
  let posting = $state(false)
  let restartRequestPending = false
  let restartDeadline = $state(0)
  let restartPending = $derived(restartDeadline > 0)
  // Set when a Turn on request fails; a read showing a job clears it.
  let requestError = $state<string>()
  // Aborted when the page goes away.
  let page: AbortController | undefined
  // Fences reads across setup requests and settled restart responses.
  let posts = 0
  let reads = 0
  // The newest read whose response was adopted; older responses are dropped.
  let adopted = 0
  let timer: ReturnType<typeof setTimeout> | undefined

  let job = $derived(status?.job)
  let setupDetails = $derived(
    canAdministerDaemon &&
      !requestError &&
      !restartPending &&
      (job?.state === 'failed' || job?.state === 'restart')
      ? job.error
      : undefined,
  )
  let restarting = $derived(job?.state === 'restart')
  let turningOff = $derived(job?.turning_off === true)
  let base = $derived(status ? rowState(status) : undefined)
  let countFree = $derived(base?.kind === 'indexing' && !base.total)
  let turning = $derived(restarting || countFree)
  let row = $derived(turning ? turningOn : base)
  let count = $derived(row?.kind === 'indexing' ? row.total : 0)
  let server = $derived(
    // The daemon reports an endpoint only for its active server, which stays
    // in use while it rebuilds existing tasks.
    !restarting && status?.endpoint
      ? [status.endpoint, status.model, status.dimensions ? `${status.dimensions} dimensions` : '']
          .filter(Boolean)
          .join(' · ')
      : '',
  )
  let restartLabels = $derived({
    name: 'Status',
    off:
      restartPending || status?.restart_in_progress
        ? 'Restarting…'
        : turningOff
          ? 'Turning off'
          : 'Turning on',
    turnOn: 'Restart Kata…',
    downloaded:
      status?.restart_in_progress || restartPending
        ? ''
        : status?.can_restart && canAdministerDaemon
          ? remoteHost
            ? `Restart Kata on ${remoteHost} to finish.`
            : 'Restart Kata to finish.'
          : remoteHost
            ? `Restart the server on ${remoteHost} to finish.`
            : 'Restart the server to finish.',
  })
  let failure = $derived(
    requestError ??
      (!restartPending && (job?.state === 'failed' || job?.state === 'restart')
        ? job.error
        : undefined),
  )
  // Indexing keeps polling while failed, so the note clears once a pass succeeds.
  let indexingFailed = $derived(status?.indexing?.failed === true)

  // Turn off sits beside the status while search by meaning is active and idle.
  // The daemon that answers the read says whether it applies, so one that
  // predates the field never shows it.
  let canTurnOff = $derived(
    canAdministerDaemon && writable && status?.can_turn_off === true && !restartPending,
  )

  // The borrowed state offers an action only when restart is available.
  let readonly = $derived(
    restarting
      ? !(status?.can_restart && canAdministerDaemon && !restartPending)
      : turning || !(status?.can_change && canAdministerDaemon),
  )

  $effect(() => {
    const abort = new AbortController()
    page = abort
    const visibility = () => {
      if (document.visibilityState === 'visible') void refresh()
    }
    document.addEventListener('visibilitychange', visibility)
    window.addEventListener('focus', visibility)
    // Reads state such as `posting`, which mustn't restart the page.
    untrack(() => void refresh())
    return () => {
      abort.abort()
      document.removeEventListener('visibilitychange', visibility)
      window.removeEventListener('focus', visibility)
      clearTimeout(timer)
    }
  })

  function rowState(current: LocalEmbeddingsStatus): SearchByMeaningState {
    const job = current.job
    if (job?.state === 'downloading')
      return { kind: 'downloading', doneBytes: job.downloaded, totalBytes: job.total }
    if (current.indexing)
      return {
        kind: 'indexing',
        done: current.indexing.done,
        total: current.indexing.total,
        ...(current.indexing.eta_seconds == null
          ? {}
          : { etaMs: current.indexing.eta_seconds * 1000 }),
      }
    switch (current.provider) {
      case 'none':
        if (current.can_turn_off) return { kind: 'on' }
        return current.ollama_available || current.download_bytes === 0
          ? { kind: 'downloaded' }
          : {
              kind: 'off',
              downloadBytes: current.download_bytes,
              ...(remoteHost ? { host: remoteHost } : {}),
            }
      case 'ollama':
        return { kind: 'ollama' }
      default:
        return { kind: 'on' }
    }
  }

  // Polling runs only while something is under way.
  function active(current: LocalEmbeddingsStatus | undefined): boolean {
    const state = current?.job?.state
    return state === 'downloading' || state === 'restart' || !!current?.indexing
  }

  // Adopts every successful read and keeps the last one through failed reads.
  async function refresh(): Promise<void> {
    clearTimeout(timer)
    if (!page || page.signal.aborted || posting) return
    const signal = page.signal
    const readSignal = AbortSignal.any([signal, AbortSignal.timeout(pollMs * 5)])
    const read = ++reads
    const post = posts
    let next: LocalEmbeddingsStatus | undefined
    try {
      const response = await getLocalEmbeddings({ signal: readSignal })
      if (!readSignal.aborted && response.status === 200) next = response.data
    } catch {
      // Keep polling while setup is under way.
    }
    if (signal.aborted || post !== posts || read < adopted) return
    if (next) {
      adopted = read
      if (
        next.restart_in_progress ||
        next.job?.error !== status?.job?.error ||
        next.job?.state !== status?.job?.state ||
        next.provider !== status?.provider ||
        next.indexing
      )
        requestError = undefined
      if (next.restart_in_progress) restartDeadline = Date.now() + restartWaitMs
      if (
        restartPending &&
        (next.job?.state !== 'restart' ||
          ((next.job?.error || next.can_restart) &&
            (!restartRequestPending || status?.restart_in_progress)))
      ) {
        restartDeadline = 0
        posts++
        if (next.can_restart && !next.job?.error)
          requestError = "Couldn't confirm restart. Try again."
      }
      status = next
    }
    if (restartPending && !next?.can_restart && Date.now() >= restartDeadline) {
      requestError = remoteHost
        ? `Couldn't reach ${remoteHost}. Kata keeps trying. If its address changed, ask your administrator for the new address and open Kata there.`
        : "Couldn't reconnect. Open Kata again."
    }
    loading = false
    poll()
  }

  function poll(): void {
    clearTimeout(timer)
    if (page?.signal.aborted || posting || (!restartPending && !active(status))) return
    timer = setTimeout(() => void refresh(), pollMs)
  }

  async function restartDaemon(): Promise<void> {
    if (posting || restartPending || !page) return
    if (
      !confirm(
        "Restart Kata? It reconnects in a moment. If anyone else is connected, they disconnect briefly. If you sign in with a token, you'll need to enter it again.",
      )
    )
      return
    const signal = page.signal
    restartDeadline = Date.now() + restartWaitMs
    requestError = undefined
    const post = ++posts
    restartRequestPending = true
    poll()
    try {
      const response = await postFetch(getRestartLocalEmbeddingsUrl(), {
        method: 'POST',
        signal: AbortSignal.any([signal, AbortSignal.timeout(pollMs * 5)]),
      })
      if (post === posts && !response.ok) {
        restartDeadline = 0
        requestError = "Couldn't restart Kata. Try again."
      }
    } catch {
      // A lost response can mean the daemon is restarting.
    } finally {
      if (post === posts) {
        restartRequestPending = false
        posts++
        if (!signal.aborted) poll()
      }
    }
  }

  function turnOn(): Promise<void> {
    return changeSearch(getTurnOnLocalEmbeddingsUrl(), 'POST', requestFailure)
  }

  function turnOff(): Promise<void> {
    return changeSearch(getTurnOffLocalEmbeddingsUrl(), 'DELETE', turnOffFailure)
  }

  async function changeSearch(
    url: string,
    method: 'POST' | 'DELETE',
    failure: string,
  ): Promise<void> {
    if (posting || !page) return
    const signal = page.signal
    posting = true
    posts++
    clearTimeout(timer)
    let accepted: LocalEmbeddingsStatus | undefined
    try {
      const response = await orvalFetch<
        turnOnLocalEmbeddingsResponse | turnOffLocalEmbeddingsResponse
      >(url, { method, signal }, postFetch)
      if (response.status === 202) accepted = response.data
    } catch {
      // Refused or lost; one read shows what happened.
    }
    posting = false
    if (signal.aborted) return
    if (accepted) {
      status = accepted
      requestError = undefined
      poll()
    } else {
      requestError = failure
      void refresh()
    }
  }
</script>

{#snippet errorIcon()}<CircleAlertIcon />{/snippet}

{#snippet warningIcon()}<TriangleAlertIcon />{/snippet}

<div class="search-settings">
  <SettingsSection title="Search by meaning">
    {#if row}
      <div class="search-row" class:turning-on={turning}>
        <!-- Disables Turn on and Turn off while a request is in flight. -->
        <fieldset class="row-actions" class:has-turn-off={canTurnOff} disabled={posting}>
          <SearchByMeaningRow
            state={row}
            itemNoun={count === 1 ? 'task' : 'tasks'}
            labels={restarting ? restartLabels : countFree ? turningOnLabels : labels}
            {readonly}
            onturnon={restarting ? restartDaemon : turnOn}
            onusebuiltin={() => {}}
          />
          {#if canTurnOff}
            <div class="turn-off">
              <Button size="sm" tone="neutral" surface="outline" onclick={turnOff}>Turn off</Button>
            </div>
          {/if}
        </fieldset>
        {#if server}
          <p class="settings-note server-detail">{server}</p>
        {/if}
        {#if failure}
          <Notice
            variant="inline"
            live
            tone="error"
            icon={errorIcon}
            message={setupDetails
              ? restarting
                ? "Couldn't restart Kata. Try again."
                : "Couldn't turn on search by meaning."
              : failure}
          />
          {#if setupDetails}
            <Disclosure variant="plain" title="Details" class="search-details">
              <p class="settings-note"><SlashWrap text={setupDetails} /></p>
            </Disclosure>
          {/if}
        {/if}
        {#if indexingFailed}
          <Notice variant="inline" live tone="warning" icon={warningIcon}>
            Couldn't prepare some tasks. Kata keeps trying.
          </Notice>
          {#if status?.indexing?.cause}
            <Disclosure variant="plain" title="Details" class="search-details">
              <p class="settings-note">{status.indexing.cause}</p>
            </Disclosure>
          {/if}
        {/if}
      </div>
    {:else if loading}
      <p class="settings-note" role="status">Loading…</p>
    {:else}
      <Notice
        variant="inline"
        live
        tone="error"
        icon={errorIcon}
        message="Couldn't load search by meaning."
      />
    {/if}
  </SettingsSection>
</div>

<style>
  .search-settings {
    min-width: 0;
  }

  /* Matches the row's own line gap, so a failure reads as part of the row. */
  .search-row {
    display: grid;
    gap: var(--space-4);
  }

  .search-row :global(.search-details) {
    margin-inline-start: 6px;
  }

  .search-row :global(.search-details p) {
    overflow-wrap: anywhere;
  }

  /* The title's line sets the first row's height in every state, so the
     title holds still and sits the same distance above what follows it. */
  .search-row :global(.kit-search-by-meaning) {
    min-height: 0;
    row-gap: var(--space-4);
  }

  /* Count-free indexing and a pending restart borrow the Off chip, so they
     take the info tone indexing's own Turning on chip wears. */
  .turning-on :global(.kit-chip--tone-muted) {
    background: color-mix(in srgb, var(--accent-blue) 15%, transparent);
    color: color-mix(in srgb, var(--accent-blue) 65%, var(--text-primary));
  }

  @media (min-width: 641px) {
    /* The button centers on the title's line without growing it. */
    .search-row :global(.kit-search-by-meaning__action) {
      display: flex;
      align-items: center;
      height: 0;
    }
  }

  .row-actions {
    min-width: 0;
    margin: 0;
    padding: 0;
    border: 0;
  }

  /* Turn off sits where Turn on does, at the right edge of the title's line. */
  .has-turn-off {
    display: grid;
    grid-template-columns: minmax(0, 1fr) max-content;
    column-gap: var(--space-5);
    align-items: start;
  }

  /* Centers on the title's line, which the row keeps at the line height. */
  .turn-off {
    display: flex;
    align-items: center;
    height: 1lh;
    font-size: var(--font-size-md);
  }

  @media (min-width: 641px) {
    /* The button is taller than the title's line, so the row keeps the part
       that overhangs below it, and a failure sits the usual distance under it. */
    .turn-off {
      margin-block-end: max(0px, calc((var(--control-height-sm) - 1lh) / 2));
    }
  }

  @media (max-width: 640px) {
    .has-turn-off {
      grid-template-columns: minmax(0, 1fr);
      row-gap: var(--space-3);
    }
  }

  .settings-note {
    margin: 0;
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
    line-height: 1.45;
  }

  /* Matches the row's own detail lines, such as "Already on this computer". */
  .server-detail {
    color: var(--text-muted);
  }

  /* An error sits apart from the details above it, but no farther below a
     bare title than any other detail. */
  .row-actions:has(
      :global(.kit-search-by-meaning__warning),
      :global(.kit-search-by-meaning__progress),
      :global(.kit-search-by-meaning__line)
    )
    + :global(.kit-notice) {
    margin-top: var(--space-2);
  }
</style>
