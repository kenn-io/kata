<script lang="ts">
  import CircleAlertIcon from '@lucide/svelte/icons/circle-alert'
  import {
    Button,
    ConfirmDialog,
    CopyCommand,
    Disclosure,
    Notice,
    SettingsSection,
  } from '@kenn-io/kit-ui'

  import { orvalFetch } from '../lib/api/client'
  import {
    getGetDaemonSettingsUrl,
    getSaveDaemonSettingsUrl,
    type DaemonDocbankSettings,
    type getDaemonSettingsResponse,
    type saveDaemonSettingsResponse,
  } from '../lib/api/generated'
  import SlashWrap from './SlashWrap.svelte'

  interface Props {
    /** Task renders only the next step for a failed attachment; Settings renders its own section. */
    part: 'task' | 'settings'
    /**
     * Reads and saves on the daemon serving this page, bypassing the daemon
     * switcher's proxy, which refuses both.
     */
    postFetch: typeof fetch
    /** False while the page's daemon authority is away; Connect waits. */
    authorized?: boolean
    /** Runs once Kata comes back connected. */
    onSaved?: () => void
  }

  let { part, postFetch, authorized = true, onSaved }: Props = $props()

  const command = 'kata docbank setup'
  // The section docs/guide/attachments.md gives for a manual setup.
  const config = '[docbank]\nlocal = true'
  const access = (vault: string) =>
    `Every issue reader and metadata writer served by this daemon can read any file in the Docbank vault at ${vault}.`
  const pollMs = 2000
  const requestTimeoutMs = 10_000
  const restartWaitMs = 120_000

  let docbank = $state<DaemonDocbankSettings>()
  let loadFailed = $state(false)
  let restartDeadline = $state(0)
  let lost = $state(false)
  let page: AbortController | undefined
  let timer: ReturnType<typeof setTimeout> | undefined

  let connecting = $derived(restartDeadline > 0 || docbank?.connecting === true)
  let found = $derived(!!docbank && !docbank.connected && !!docbank.vault)
  let canConnect = $derived(found && docbank?.can_connect === true)
  let failure = $derived(!connecting && !lost ? docbank?.error : undefined)

  $effect(() => {
    const abort = new AbortController()
    page = abort
    void load()
    return () => {
      abort.abort()
      clearTimeout(timer)
    }
  })

  async function read(): Promise<DaemonDocbankSettings | undefined> {
    if (!page) return undefined
    try {
      const response = await orvalFetch<getDaemonSettingsResponse>(
        getGetDaemonSettingsUrl(),
        { signal: AbortSignal.any([page.signal, AbortSignal.timeout(requestTimeoutMs)]) },
        postFetch,
      )
      if (response.status === 200) return response.data.docbank
    } catch {
      // A failed read leaves the last status.
    }
    return undefined
  }

  async function load(): Promise<void> {
    const next = await read()
    if (page?.signal.aborted) return
    docbank = next ?? docbank
    loadFailed = !docbank
    if (next?.connecting) wait()
    else if (part === 'task' && next?.connected) onSaved?.()
  }

  // Polls until Kata comes back connected, the setup fails, or the wait runs out.
  function wait(): void {
    clearTimeout(timer)
    if (!restartDeadline) restartDeadline = Date.now() + restartWaitMs
    timer = setTimeout(() => void poll(), pollMs)
  }

  async function poll(): Promise<void> {
    const next = await read()
    if (page?.signal.aborted) return
    if (next) docbank = next
    if (next?.connected) {
      restartDeadline = 0
      onSaved?.()
      return
    }
    if (next && !next.connecting && next.error) {
      restartDeadline = 0
      return
    }
    if (Date.now() >= restartDeadline) {
      restartDeadline = 0
      lost = true
      return
    }
    wait()
  }

  let asking = $state(false)

  async function connect(): Promise<void> {
    if (!page || connecting || !canConnect || !authorized || !docbank?.vault) return
    lost = false
    restartDeadline = Date.now() + restartWaitMs
    const { connected, can_connect, connecting: running, vault } = docbank
    const before: DaemonDocbankSettings = { connected, can_connect, connecting: running, vault }
    docbank = before
    try {
      const response = await orvalFetch<saveDaemonSettingsResponse>(
        getSaveDaemonSettingsUrl(),
        {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ connect_docbank: true }),
          signal: AbortSignal.any([page.signal, AbortSignal.timeout(requestTimeoutMs)]),
        },
        postFetch,
      )
      if (page.signal.aborted) return
      if (response.status === 200) docbank = response.data.docbank
      else {
        const body = response.data as { error?: { message?: string } } | undefined
        docbank = { ...before, error: body?.error?.message || "Couldn't start setup." }
        restartDeadline = 0
        return
      }
    } catch {
      // A lost response can mean Kata is restarting.
    }
    if (docbank?.connected) {
      restartDeadline = 0
      onSaved?.()
    } else if (docbank && !docbank.connecting && docbank.error) restartDeadline = 0
    else wait()
  }
</script>

{#snippet errorIcon()}<CircleAlertIcon />{/snippet}

{#snippet manual()}
  <div class="docbank-manual">
    <p class="settings-note">
      Docbank is on the machine running Kata, but Kata can't restart itself to connect it, so
      <code>{command}</code> won't work here. Add this to Kata's config.toml, then stop and start Kata
      the way you first started it, such as with its service manager:
    </p>
    <CopyCommand label="config" command={config} wrap={false} />
    <p class="settings-note">{access(docbank?.vault ?? '')}</p>
  </div>
{/snippet}

{#snippet status()}
  {#if lost}
    <Notice
      variant="inline"
      live
      tone="error"
      icon={errorIcon}
      message="Couldn't reconnect. Open Kata again."
    />
  {:else if failure}
    <Notice
      variant="inline"
      live
      tone="error"
      icon={errorIcon}
      message="Couldn't connect Docbank."
    />
    <Disclosure variant="plain" title="Details" class="docbank-details">
      <p class="settings-note"><SlashWrap text={failure} /></p>
    </Disclosure>
  {/if}
{/snippet}

{#if part === 'task'}
  {#if docbank?.connected}
    <span class="note" role="status">Docbank is connected.</span>
  {:else}
    {@render status()}
    {#if canConnect || connecting}
      <Button
        size="sm"
        label="Connect Docbank"
        disabled={connecting || !authorized}
        onclick={() => (asking = true)}
      />
      {#if connecting}<span class="note" role="status">Restarting Kata…</span>{/if}
    {:else if found}
      {@render manual()}
    {/if}
  {/if}
{:else}
  <SettingsSection title="Docbank">
    <div class="docbank-settings">
      {#if docbank}
        {#if docbank.connected}
          <p class="settings-note" role="status">Docbank is connected.</p>
        {:else}
          {@render status()}
          {#if canConnect || connecting}
            <p class="settings-note">
              Store task attachments in the Docbank on the machine running Kata.
            </p>
            <div class="settings-actions">
              <Button
                tone="info"
                surface="solid"
                label="Connect Docbank"
                disabled={connecting || !authorized}
                onclick={() => (asking = true)}
              />
              {#if connecting}<span class="settings-note" role="status">Restarting Kata…</span>{/if}
            </div>
          {:else if found}
            {@render manual()}
          {:else}
            <p class="settings-note">
              Docbank isn't on the machine running Kata. Install it, or set it up with:
            </p>
            <CopyCommand label="setup command" {command} />
          {/if}
        {/if}
      {:else if loadFailed}
        <Notice
          variant="inline"
          live
          tone="error"
          icon={errorIcon}
          message="Couldn't load Docbank."
        />
        <Button
          label="Try again"
          onclick={() => {
            loadFailed = false
            void load()
          }}
        />
      {:else}
        <p class="settings-note" role="status">Loading…</p>
      {/if}
    </div>
  </SettingsSection>
{/if}

{#if docbank?.vault}
  <ConfirmDialog
    open={asking}
    title="Connect Docbank and restart Kata?"
    message={`${access(docbank.vault)} Everyone using Kata disconnects briefly. If you sign in with a token, you'll enter it again.`}
    tone="info"
    confirmLabel="Connect and restart"
    onconfirm={() => {
      asking = false
      void connect()
    }}
    oncancel={() => (asking = false)}
  />
{/if}

<style>
  .docbank-settings,
  .docbank-manual {
    display: grid;
    gap: var(--space-4);
    justify-items: start;
    min-width: 0;
  }

  :global(.docbank-details) {
    margin-inline-start: 6px;
  }

  :global(.docbank-details p) {
    overflow-wrap: anywhere;
  }

  .settings-actions {
    display: flex;
    align-items: center;
    gap: var(--space-4);
  }

  .settings-note {
    margin-block: 0;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    line-height: 1.45;
  }

  .note {
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }
</style>
